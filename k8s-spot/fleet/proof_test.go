// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/triageagent-dev/spot/k8s-spot/push"
)

// What is signed is fixed by the server: a golden vector of the bytes.
func TestProofBytesAreTheServers(t *testing.T) {
	got := string(proofBytes(1700000000, sha256.Sum256([]byte("abc"))))
	want := "triage-laptop-report-v1\n1700000000\nba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got != want {
		t.Fatalf("proofBytes = %q, want %q", got, want)
	}
}

// deviceCert makes a certificate as the core signs one for a device: an
// authority, the common name device:<name> and the workspace as
// triage:tenant/<id>, a P-256 key. It writes the pair to files.
func deviceCert(t *testing.T, name, workspace string) (roots *x509.CertPool, certFile, keyFile string, leafDER []byte, key *ecdsa.PrivateKey) {
	t.Helper()
	caPub, caKey, _ := ed25519.GenerateKey(rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "agents"}, NotBefore: time.Now().Add(-48 * time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caT, caT, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafT := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "device:" + name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs: []*url.URL{{Scheme: "triage", Opaque: "device/" + name}, {Scheme: "triage", Opaque: "tenant/" + workspace}}}
	leafDER, err = x509.CreateCertificate(rand.Reader, leafT, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(ca)
	kb, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
	return
}

// Prove's output passes the server's check, and only for the report it was
// made for.
func TestProveIsTakenByTheServersCheck(t *testing.T) {
	roots, _, _, leaf, key := deviceCert(t, "lap-1", "ws-1")
	body := []byte("a report")
	now := time.Now()
	cert, proof, err := Prove(leaf, key, body, now)
	if err != nil {
		t.Fatal(err)
	}
	if name, err := spotCheckProof([]string{cert}, []string{proof}, body, roots, "ws-1", now); err != nil || name != "lap-1" {
		t.Fatalf("name %q, err %v", name, err)
	}
	if _, err := spotCheckProof([]string{cert}, []string{proof}, []byte("another"), roots, "ws-1", now); err == nil {
		t.Fatal("a signature of one report was taken for another")
	}
	if _, err := spotCheckProof([]string{cert}, []string{proof}, body, roots, "ws-2", now); err == nil {
		t.Fatal("taken for another workspace")
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	cert, proof, _ = Prove(leaf, other, body, now) // signs; the server's check refuses it
	if _, err := spotCheckProof([]string{cert}, []string{proof}, body, roots, "ws-1", now); err == nil {
		t.Fatal("a signature of another key was taken")
	}
}

// A server that does what the spot's does: before a call it encodes the
// decoded request in its deterministic form and checks the signature of
// that against the certificate.
type signedServer struct {
	collectormetrics.UnimplementedMetricsServiceServer
	roots *x509.CertPool

	mu    sync.Mutex
	names map[string]int
	last  map[string]int64 // a laptop's name -> when it signed its newest request
}

func (s *signedServer) check(ctx context.Context, req any, _ *grpc.UnaryServerInfo, call grpc.UnaryHandler) (any, error) {
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req.(proto.Message))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "the request does not read")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	name, err := spotCheckProof(md.Get(ProofCertHeader), md.Get(ProofHeader), body, s.roots, "ws-1", time.Now())
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	if ws := md.Get(WorkspaceHeader); len(ws) != 1 || ws[0] != "ws-1" {
		return nil, status.Errorf(codes.NotFound, "the gateway finds no spot by %q", ws)
	}
	// The group is part of the gateway's configuration: it never changes for a name.
	if g := md.Get(GroupHeader); len(g) != 1 || g[0] != "f" {
		return nil, status.Errorf(codes.NotFound, "lap-1 is in group %q", g)
	}
	at := int64(0)
	for _, part := range strings.Split(md.Get(ProofHeader)[0], ",") {
		if v, ok := strings.CutPrefix(part, "t="); ok {
			at, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// As the spot: a request older than the laptop's newest is refused.
	if at < s.last[name] {
		return nil, status.Error(codes.Unauthenticated, "a newer report was sent already")
	}
	s.last[name] = at
	s.names[name]++
	return call(ctx, req)
}

func (s *signedServer) Export(context.Context, *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

type signedLogs struct {
	collectorlogs.UnimplementedLogsServiceServer
}

func (signedLogs) Export(context.Context, *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}

func startSignedServer(t *testing.T, roots *x509.CertPool) (string, *signedServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &signedServer{roots: roots, names: map[string]int{}, last: map[string]int64{}}
	srv := grpc.NewServer(grpc.UnaryInterceptor(s.check))
	collectormetrics.RegisterMetricsServiceServer(srv, s)
	collectorlogs.RegisterLogsServiceServer(srv, signedLogs{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), s
}

// Every request the exporter sends, a report and a finding, carries a
// certificate and a signature that the server's check takes, under the
// name in the certificate. Reports and findings sent at once all arrive.
func TestEveryExportIsSigned(t *testing.T) {
	roots, certFile, keyFile, _, _ := deviceCert(t, "lap-1", "ws-1")
	addr, srv := startSignedServer(t, roots)
	e, err := NewExporter(ExporterOptions{Endpoint: addr, Host: "lap-1", Insecure: true, CertFile: certFile, KeyFile: keyFile, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true, Note: "3 GB free"}
	if err := e.Report(context.Background()); err != nil {
		t.Fatalf("a report: %v", err)
	}
	if !e.Send(push.HostEvent{Kind: "Computer", Name: "lap-1", Reason: "VolumeLow", Message: "volume c has 3 GB free"}) {
		t.Fatal("a finding was not taken")
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(2)
		go func() { defer wg.Done(); _ = e.Report(context.Background()) }()
		go func() {
			defer wg.Done()
			e.Send(push.HostEvent{Kind: "Computer", Name: "lap-1", Reason: "r", Message: "m"})
		}()
	}
	wg.Wait()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.names["lap-1"] != 14 {
		t.Fatalf("the server took %d signed requests as lap-1, want 14", srv.names["lap-1"])
	}
}

type revokingServer struct {
	collectormetrics.UnimplementedMetricsServiceServer
	asked atomic.Int32
	gone  atomic.Bool
}

func (s *revokingServer) Export(context.Context, *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	s.asked.Add(1)
	if s.gone.Load() {
		return nil, status.Error(codes.PermissionDenied, "this laptop was revoked")
	}
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

// A revoked computer is told once, sends nothing for hours, and then asks
// again: it may have been let in.
func TestARevokedComputerStopsSending(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &revokingServer{}
	s.gone.Store(true)
	srv := grpc.NewServer()
	collectormetrics.RegisterMetricsServiceServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	_, certFile, keyFile, _, _ := deviceCert(t, "lap-1", "ws-1")
	e, err := NewExporter(ExporterOptions{Endpoint: lis.Addr().String(), Host: "lap-1", Insecure: true, CertFile: certFile, KeyFile: keyFile, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
	for range 3 {
		if err := e.Report(context.Background()); !errors.Is(err, errRevoked) {
			t.Fatalf("a revoked computer's report: %v", err)
		}
	}
	if n := s.asked.Load(); n != 1 {
		t.Fatalf("the spot was asked %d times", n)
	}
	if wait := time.Until(e.revoked.next); wait < refusedWait-time.Minute {
		t.Fatalf("it asks again in %s", wait)
	}
	s.gone.Store(false)
	e.revoked.set(time.Now().Add(-refusedWait), time.Second)
	if err := e.Report(context.Background()); err != nil || !e.revoked.ready(time.Now()) {
		t.Fatalf("let in again: %v", err)
	}
}

// With no certificate there is nothing to sign with, and nothing is added.
func TestNoCertificateNoProof(t *testing.T) {
	roots, _, _, _, _ := deviceCert(t, "lap-1", "ws-1")
	addr, srv := startSignedServer(t, roots)
	e, err := NewExporter(ExporterOptions{Endpoint: addr, Host: "lap-1", Insecure: true, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
	if err := e.Report(context.Background()); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("an unsigned report: %v", err)
	}
	if len(srv.names) != 0 {
		t.Fatalf("the server took %v", srv.names)
	}
}
