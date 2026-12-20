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

// senderKey is where a checked request carries the name of the laptop that
// signed it.
type senderKey struct{}

// signedBy is the laptop a request was signed by: empty for a request that did
// not pass the check, which no handler is ever given.
func signedBy(ctx context.Context) string {
	name, _ := ctx.Value(senderKey{}).(string)
	return name
}

// Handler serves what laptops send and hands every other request to next.
//
// The signature is checked in one place for each protocol, before any
// handler: signedCall for every gRPC method the server has or is later
// given, signedPost for every plain POST in the table below. A handler takes
// the laptop's name from that check and has no other way to be reached, so a
// new one cannot be added open.
func (s *Server) Handler(next http.Handler) http.Handler {
	unsigned := status.Error(codes.Unauthenticated, "a laptop reports with its certificate and a signature of the report")
	s.grpc = grpc.NewServer(grpc.MaxRecvMsgSize(maxReport),
		grpc.UnaryInterceptor(s.signedCall),
		// A signature is of one whole request: a stream has none and is refused,
		// and so is a call of a method the server does not have.
		grpc.StreamInterceptor(func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error { return unsigned }),
		grpc.UnknownServiceHandler(func(any, grpc.ServerStream) error { return unsigned }))
	collectormetrics.RegisterMetricsServiceServer(s.grpc, s)
	collectorlogs.RegisterLogsServiceServer(s.grpc, logs{})
	posts := map[string]func(name string, raw []byte) error{
		"/v1/metrics": s.takeRaw,
		// A laptop's own warnings are not kept: the state of its parts already says what they say.
		"/v1/logs": func(string, []byte) error { return nil },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			s.grpc.ServeHTTP(w, r)
			return
		}
		if take, ok := posts[r.URL.Path]; ok && r.Method == http.MethodPost {
			s.signedPost(w, r, take)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// signedCall stands before every gRPC method: the request's certificate and
// signature hold, or the method is not called.
func (s *Server) signedCall(ctx context.Context, req any, _ *grpc.UnaryServerInfo, call grpc.UnaryHandler) (any, error) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	msg, ok := req.(proto.Message)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "the request does not read")
	}
	// Over gRPC the signature is of the request in its deterministic form.
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "the request does not read")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	name, err := s.sender(md.Get(ProofCertHeader), md.Get(ProofHeader), body)
	if err != nil {
		s.refuse(err)
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	return call(context.WithValue(ctx, senderKey{}, name), req)
}

// signedPost stands before every plain POST a laptop may send: the body's
// certificate and signature hold, or take is not called.
func (s *Server) signedPost(w http.ResponseWriter, r *http.Request, take func(name string, raw []byte) error) {
	if s.OnRequest != nil {
		s.OnRequest()
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxReport+1))
	if err != nil || len(raw) > maxReport {
		http.Error(w, "the request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	name, err := s.sender(r.Header.Values(ProofCertHeader), r.Header.Values(ProofHeader), raw)
	if err != nil {
		s.refuse(err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if err := take(name, raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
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

// Export is the gRPC call of a laptop's report, reached through signedCall.
func (s *Server) Export(ctx context.Context, req *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	name := signedBy(ctx)
	if name == "" {
		return nil, status.Error(codes.Unauthenticated, "the report was not checked")
	}
	s.take(name, req.GetResourceMetrics())
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

// takeRaw is a laptop's report sent as a plain POST, reached through signedPost.
func (s *Server) takeRaw(name string, raw []byte) error {
	var req collectormetrics.ExportMetricsServiceRequest
	if err := proto.Unmarshal(raw, &req); err != nil {
		return errors.New("the report is not an OTLP export")
	}
	s.take(name, req.GetResourceMetrics())
	return nil
}

// logs answers a laptop's own warnings, reached through signedCall. The state
// of its parts already says what they say, so they are taken and not kept.
type logs struct {
	collectorlogs.UnimplementedLogsServiceServer
}

func (logs) Export(ctx context.Context, _ *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	if signedBy(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "the warnings were not checked")
	}
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}
