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
	"sync"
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
// laptop sends its certificate and a signature of the report made with its
// key (proof.go); the server verifies both, against the laptops' certificate
// authority and the workspace the certificate was issued for, and believes
// nothing something in front of it says about the sender.
type Server struct {
	Gate *Gate
	// Workspace is the one workspace this spot serves.
	Workspace string
	// Roots is the laptops' certificate authority.
	Roots *x509.CertPool
	Log   *slog.Logger
	// OnRequest is called at every report, before it is read.
	OnRequest func()

	collectormetrics.UnimplementedMetricsServiceServer

	Refused atomic.Int64
	grpc    *grpc.Server

	mu   sync.Mutex
	last map[string]int64 // a laptop's name -> when it signed its newest report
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
			// A laptop's own warnings are not kept: nothing is read.
			w.Header().Set("Content-Type", "application/x-protobuf")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// sender checks the certificate the load balancer handed on.
// sender is who a report is from, once its certificate and its signature
// held and it is not older than the laptop's last one.
func (s *Server) sender(certs, proofs []string, body []byte) (string, error) {
	who, err := checkProof(certs, proofs, body, s.Roots, s.Workspace, time.Now())
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[string]int64{}
	}
	if who.At < s.last[who.Name] {
		return "", fmt.Errorf("laptop %q sent a newer report already", who.Name)
	}
	s.last[who.Name] = who.At
	return who.Name, nil
}

// take hands the report on under the name its certificate gives the
// laptop: what the report calls itself is not believed.
func (s *Server) take(name string, rms []*metricspb.ResourceMetrics) {
	for _, rm := range rms {
		if r, ok := ReportOf(rm); ok {
			r.Host = name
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
	// Over gRPC the signature is of the request in its deterministic form.
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "the report does not read")
	}
	name, err := s.sender(md.Get(ProofCertHeader), md.Get(ProofHeader), body)
	if err != nil {
		s.refuse(err)
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	s.take(name, req.GetResourceMetrics())
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxReport+1))
	if err != nil || len(raw) > maxReport {
		http.Error(w, "the report is too large", http.StatusRequestEntityTooLarge)
		return
	}
	name, err := s.sender(r.Header.Values(ProofCertHeader), r.Header.Values(ProofHeader), raw)
	if err != nil {
		s.refuse(err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var req collectormetrics.ExportMetricsServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		http.Error(w, "the report is not an OTLP export", http.StatusBadRequest)
		return
	}
	s.take(name, req.GetResourceMetrics())
	w.Header().Set("Content-Type", "application/x-protobuf")
}

// logs answers a laptop's own warnings. The state of its parts already says
// what they say, so they are taken and not kept. They are signed like a report
// and refused like one: nothing reaches this server without a laptop's key.
type logs struct {
	collectorlogs.UnimplementedLogsServiceServer
	s *Server
}

func (l logs) Export(ctx context.Context, req *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "the warnings do not read")
	}
	if _, err := l.s.sender(md.Get(ProofCertHeader), md.Get(ProofHeader), body); err != nil {
		l.s.refuse(err)
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}
