package fleet

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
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
	if c := srv.certChecks.Load(); c != 1 {
		t.Fatalf("one report: certificate checked %d times, want once", c)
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
		_, err = srv.signed(context.Background(), id, []string{proof}, body)
		return err
	}
	// Distinct reports signed in one second are taken (a report and its
	// warnings are), up to the bound.
	for i := range maxSeenPerLaptop {
		if err := send(id, key, i); err != nil {
			t.Fatalf("report %d of one laptop: %v", i, err)
		}
	}
	// The last sweep is some seconds ago: a laptop at its own bound still does not
	// cause one, the table as a whole is not full.
	srv.mu.Lock()
	srv.swept = time.Now().Add(-2 * sweepEvery)
	swept := srv.swept
	srv.mu.Unlock()
	for i := range 10 {
		if err := send(id, key, maxSeenPerLaptop+i); !errors.Is(err, errBusy) {
			t.Fatalf("a laptop's report past its bound: %v, want a refusal to send again", err)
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

// A laptop past its bound is told to send again (ResourceExhausted over gRPC,
// 429 over HTTP), not that its certificate is refused.
func TestServer_APastTheBoundLaptopIsToldToSendAgain(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	srv := &Server{Gate: NewGate(GateOptions{}), Workspace: "ws-1", Roots: roots}
	srv.SetRevoked(nil)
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
	client := collectormetrics.NewMetricsServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	at := time.Now()
	report := func(n int) *collectormetrics.ExportMetricsServiceRequest {
		return &collectormetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("n", fmt.Sprint(n))}}}}}
	}
	for i := range maxSeenPerLaptop {
		req := report(i)
		body, _ := proto.MarshalOptions{Deterministic: true}.Marshal(req)
		cert, proof, _ := Prove(leaf, key, body, at)
		if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof), req); err != nil {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	req := report(1000)
	body, _ := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	cert, proof, _ := Prove(leaf, key, body, at)
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof), req); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("past the bound over gRPC: %v, want ResourceExhausted", err)
	}
	post := func(n int) int {
		raw, _ := proto.Marshal(report(n))
		cert, proof, _ := Prove(leaf, key, raw, at)
		r, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/v1/metrics", bytes.NewReader(raw))
		r.Header.Set(ProofCertHeader, cert)
		r.Header.Set(ProofHeader, proof)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(2000); code != http.StatusTooManyRequests {
		t.Fatalf("past the bound over HTTP: %d, want 429", code)
	}
}

// A spot that slept reads the list anew before it takes a report, so a laptop
// revoked meanwhile is refused at once; a list of this minute is not read again,
// and one that cannot be read keeps the last.
func TestServer_AnOldListIsReadBeforeAReportIsTaken(t *testing.T) {
	asked, gone := 0, []string{"lap-1"}
	var fails error
	srv := &Server{Gate: NewGate(GateOptions{})}
	srv.ListRevoked = func(context.Context) ([]string, error) { asked++; return gone, fails }
	srv.SetRevoked(nil)
	if err := srv.allowed(context.Background(), "lap-1"); !errors.Is(err, errRevoked) || asked != 1 {
		t.Fatalf("after a sleep: %v, asked %d times", err, asked)
	}
	if err := srv.allowed(context.Background(), "lap-2"); err != nil || asked != 1 {
		t.Fatalf("within the minute: %v, asked %d times", err, asked)
	}
	srv.readAt, srv.triedAt, gone, fails = time.Time{}, time.Time{}, nil, errors.New("no core")
	if err := srv.allowed(context.Background(), "lap-1"); !errors.Is(err, errRevoked) || asked != 2 {
		t.Fatalf("with no answer: %v, asked %d times", err, asked)
	}
	// Let in again half a minute after the list was read: it is not told the old one.
	srv.readAt = time.Now().Round(0).Add(-30 * time.Second)
	srv.triedAt, fails = srv.readAt, nil
	if err := srv.allowed(context.Background(), "lap-1"); err != nil || asked != 3 {
		t.Fatalf("let in again: %v, asked %d times", err, asked)
	}
}

// A laptop revoked after its certificate was checked, ahead of its body, is
// refused when its signature has been checked.
func TestServer_ARevocationAfterTheCertificateCheckStillHolds(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	srv := &Server{Gate: NewGate(GateOptions{}), Workspace: "ws-1", Roots: roots}
	srv.SetRevoked(nil)
	cert, proof, err := Prove(leaf, key, []byte("report"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	id, err := srv.identify(context.Background(), []string{cert}, []string{proof})
	if err != nil {
		t.Fatal(err)
	}
	srv.Gate.Observe(Report{Host: "lap-1", At: time.Now()})
	srv.Gate.Observe(Report{Host: "lap-2", At: time.Now()})
	srv.SetRevoked([]string{"lap-1"})
	if n := srv.Gate.Len(); n != 1 {
		t.Fatalf("%d laptops known after one of two was revoked", n)
	}
	if _, err := srv.signed(context.Background(), id, []string{proof}, []byte("report")); err == nil {
		t.Fatal("a laptop revoked after the certificate was checked was taken")
	}
}
