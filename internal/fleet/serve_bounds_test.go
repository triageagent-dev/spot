package fleet

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// listen serves srv's handler on a plain HTTP/2 port and returns a client of it.
func listen(t *testing.T, srv *Server) *grpc.ClientConn {
	t.Helper()
	hs := &http.Server{Handler: srv.Handler(http.NotFoundHandler()), Protocols: new(http.Protocols)}
	hs.Protocols.SetHTTP1(true)
	hs.Protocols.SetUnencryptedHTTP2(true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { _ = hs.Close() })
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A gRPC report has its certificate and the list of revoked laptops checked
// once, ahead of the body, and its signature after the body is decoded; one
// that is gzip-compressed is read only up to the bound.
func TestServer_ChecksACertificateOnceAndBoundsWhatItReads(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	srv := &Server{Gate: NewGate(GateOptions{}), Workspace: "ws-1", Roots: roots}
	srv.SetRevoked(nil)
	conn := listen(t, srv)
	client := collectormetrics.NewMetricsServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req := &collectormetrics.ExportMetricsServiceRequest{}
	body, _ := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	cert, proof, err := Prove(leaf, key, body, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof), req); err != nil {
		t.Fatalf("the laptop's report was refused: %v", err)
	}
	if c, l := srv.certChecks.Load(), srv.listChecks.Load(); c != 1 || l != 1 {
		t.Fatalf("one report: certificate checked %d times, revoked list %d times, want once each", c, l)
	}

	// A report that is small compressed and large decompressed is refused
	// without being read whole.
	huge := &collectormetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("host.name", strings.Repeat("a", 8*maxReport))}}}}}
	big, _ := proto.MarshalOptions{Deterministic: true}.Marshal(huge)
	cert, proof, _ = Prove(leaf, key, big, time.Now().Add(time.Second))
	_, err = client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof), huge, grpc.UseCompressor("gzip"))
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a report of %d bytes decompressed: %v, want ResourceExhausted", len(big), err)
	}
}

// One laptop's reports are bounded: it cannot fill the table other laptops are
// taken in, and a refused one costs no sweep of it.
func TestServer_OneLaptopsReportsAreBounded(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	_, _, other := laptopCert(t, "ws-1")
	srv := &Server{Gate: NewGate(GateOptions{}), Workspace: "ws-1", Roots: roots}
	srv.SetRevoked(nil)
	id := identity{pub: &key.PublicKey, name: "lap-1"}
	at := time.Now()
	send := func(id identity, key *ecdsa.PrivateKey, n int) error {
		body := []byte(fmt.Sprintf("report %s %d", id.name, n))
		_, proof, err := Prove(leaf, key, body, at)
		if err != nil {
			t.Fatal(err)
		}
		_, err = srv.signed(id, []string{proof}, body)
		return err
	}
	// Distinct reports signed in one second are taken (a report and its
	// warnings are), up to the bound.
	for i := range maxSeenPerLaptop {
		if err := send(id, key, i); err != nil {
			t.Fatalf("report %d of one laptop: %v", i, err)
		}
	}
	srv.mu.Lock()
	swept := srv.swept
	srv.mu.Unlock()
	for i := range 10 {
		if err := send(id, key, maxSeenPerLaptop+i); err == nil {
			t.Fatal("a laptop's report past its bound was taken")
		}
	}
	srv.mu.Lock()
	again, held, size := srv.swept, srv.held["lap-1"], len(srv.seen)
	srv.mu.Unlock()
	if !again.Equal(swept) || held != maxSeenPerLaptop || size != maxSeenPerLaptop {
		t.Fatalf("refusals swept the table or grew it: swept %v -> %v, held %d, seen %d", swept, again, held, size)
	}
	// Another laptop is not held back by it.
	if err := send(identity{pub: &other.PublicKey, name: "lap-2"}, other, 0); err != nil {
		t.Fatalf("another laptop was refused: %v", err)
	}
}
