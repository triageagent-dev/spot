package fleet

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // a laptop may compress its report
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// maxReport bounds one laptop's request.
const maxReport = 1 << 20

// Server takes the reports of laptops: OTLP over gRPC (what the spot kit
// sends) and OTLP over HTTP, on the port the core's requests come to. The
// load balancer in front ended the laptop's connection and checked its
// certificate; it hands the certificate on in a header, and the server
// verifies it again against the laptops' certificate authority and reads
// the workspace it was issued for.
type Server struct {
	Gate *Gate
	// Workspace is the one workspace this spot serves.
	Workspace string
	// Header carries the laptop's leaf certificate (RFC 9440).
	Header string
	// Roots is the laptops' certificate authority.
	Roots *x509.CertPool
	Log   *slog.Logger
	// OnRequest is called at every report, before it is read.
	OnRequest func()

	collectormetrics.UnimplementedMetricsServiceServer

	Refused atomic.Int64
	grpc    *grpc.Server
}

// ParseRoots reads the laptops' certificate authority from the base64 of
// its PEM, as a spot's argument carries it.
func ParseRoots(b64 string) (*x509.CertPool, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("the laptops' certificate authority is not base64: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		return nil, errors.New("the laptops' certificate authority holds no certificate")
	}
	return pool, nil
}

// Handler serves a laptop's report and hands every other request to next.
func (s *Server) Handler(next http.Handler) http.Handler {
	s.grpc = grpc.NewServer(grpc.MaxRecvMsgSize(maxReport))
	collectormetrics.RegisterMetricsServiceServer(s.grpc, s)
	collectorlogs.RegisterLogsServiceServer(s.grpc, logs{s: s})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc"):
			s.grpc.ServeHTTP(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/metrics":
			s.serveHTTP(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/logs":
			if err := s.sender(r.Header.Values(s.Header)); err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// sender checks the certificate the load balancer handed on.
func (s *Server) sender(vals []string) error {
	if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
		return errors.New("a laptop reports with its certificate")
	}
	v := strings.TrimSpace(vals[0])
	if len(v) < 3 || v[0] != ':' || v[len(v)-1] != ':' || strings.ContainsAny(v, ", ") {
		return errors.New("the certificate header does not read")
	}
	der, err := base64.StdEncoding.DecodeString(v[1 : len(v)-1])
	if err != nil {
		return errors.New("the certificate header does not read")
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return errors.New("the certificate does not read")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: s.Roots, CurrentTime: time.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("certificate %q: %w", leaf.Subject.CommonName, err)
	}
	for _, u := range leaf.URIs {
		if u.Scheme == "spiffe" && strings.Trim(u.Path, "/") == "tenant/"+s.Workspace {
			return nil
		}
	}
	return fmt.Errorf("certificate %q is not of this workspace", leaf.Subject.CommonName)
}

func (s *Server) take(rms []*metricspb.ResourceMetrics) {
	for _, rm := range rms {
		if r, ok := ReportOf(rm); ok {
			s.Gate.Observe(r)
		}
	}
}

func (s *Server) refuse(err error) {
	if s.Refused.Add(1)%100 == 1 && s.Log != nil {
		s.Log.Warn("laptops: a report was refused", "why", err.Error(), "refused", s.Refused.Load())
	}
}

// Export is the gRPC call of a laptop's report.
func (s *Server) Export(ctx context.Context, req *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if err := s.sender(md.Get(s.Header)); err != nil {
		s.refuse(err)
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	s.take(req.GetResourceMetrics())
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	if err := s.sender(r.Header.Values(s.Header)); err != nil {
		s.refuse(err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxReport+1))
	if err != nil || len(raw) > maxReport {
		http.Error(w, "the report is too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req collectormetrics.ExportMetricsServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		http.Error(w, "the report is not an OTLP export", http.StatusBadRequest)
		return
	}
	s.take(req.GetResourceMetrics())
	w.Header().Set("Content-Type", "application/x-protobuf")
}

// logs answers a laptop's own warnings. The state of its parts already says
// what they say, so they are taken and not kept.
type logs struct {
	collectorlogs.UnimplementedLogsServiceServer
	s *Server
}

func (l logs) Export(ctx context.Context, _ *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if err := l.s.sender(md.Get(l.s.Header)); err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}
