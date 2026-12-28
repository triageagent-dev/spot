// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/triageagent-dev/spot/k8s-spot/push"
)

// handingLogs is the shared spot: it takes good, refuses used, is an older one
// for old and away for away.
type handingLogs struct {
	collectorlogs.UnimplementedLogsServiceServer
}

func testPass(word string) string { return "tdp_" + word + strings.Repeat("x", 30) }

func (handingLogs) Export(ctx context.Context, r *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	sl := r.GetResourceLogs()[0].GetScopeLogs()[0]
	if sl.GetScope().GetName() != "triage.laptop.handover" {
		return nil, status.Error(codes.Internal, "another record")
	}
	switch sl.GetLogRecords()[0].GetBody().GetStringValue() {
	case testPass("good"):
		return &collectorlogs.ExportLogsServiceResponse{}, grpc.SetHeader(ctx, metadata.Pairs("x-laptop-handover", "taken"))
	case testPass("used"):
		return nil, status.Error(codes.FailedPrecondition, "the pass is not good")
	case testPass("old"):
		return &collectorlogs.ExportLogsServiceResponse{}, nil
	}
	return nil, status.Error(codes.Unavailable, "try again")
}

// The person at the computer gives a pass at the socket, the shared spot gets
// it signed, and a computer that was handed over reports at once.
func TestTheComputerIsHandedOverAtTheSocket(t *testing.T) {
	roots, certFile, keyFile, _, _ := deviceCert(t, "lap-1", "ws-1")
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	signed := &signedServer{roots: roots, names: map[string]int{}, last: map[string]int64{}}
	srv := grpc.NewServer(grpc.UnaryInterceptor(signed.check))
	collectormetrics.RegisterMetricsServiceServer(srv, signed)
	collectorlogs.RegisterLogsServiceServer(srv, handingLogs{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	dir, err := os.MkdirTemp("", "h") // a socket's path is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	if err := os.WriteFile(sock, nil, 0o600); err != nil { // left by an earlier run
		t.Fatal(err)
	}
	e, err := NewExporter(ExporterOptions{Endpoint: lis.Addr().String(), Host: "lap-1", Insecure: true, CertFile: certFile, KeyFile: keyFile, Socket: sock, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
	go func() { _ = e.Run(t.Context()) }()
	ask := func(pass string) string {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := AskHandover(ctx, sock, pass); err != nil {
			return err.Error()
		}
		return ""
	}
	for i := 0; ask(testPass("used")) != "the pass is not good"; i++ { // until the socket is there
		if i > 100 {
			t.Fatalf("a used pass: %q", ask(testPass("used")))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, up := e.Link(); !up {
		t.Fatal("a refused pass reads as a lost connection")
	}
	for pass, want := range map[string]string{testPass("old"): "does not hand it over yet", testPass("away"): "was not reached", "hello": "no pass", testPass("x\n"): "no pass"} {
		if got := ask(pass); !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", pass, got, want)
		}
	}
	if err := AskHandover(t.Context(), sock, testPass("away")); !errors.Is(err, ErrTryAgain) {
		t.Errorf("a spot that is away: %v, want one to try again", err)
	}
	if err := AskHandover(t.Context(), sock, testPass("old")); errors.Is(err, ErrTryAgain) {
		t.Errorf("a refusal is to be tried again: %v", err)
	}
	count := func() int { signed.mu.Lock(); defer signed.mu.Unlock(); return signed.names["lap-1"] }
	// Whoever connects and says nothing holds the socket for a short while only.
	idle, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idle.Close() }()
	before := count()
	if got := ask(testPass("good")); got != "" {
		t.Fatalf("a good pass: %q", got)
	}
	for i := 0; count() < before+2; i++ { // the pass, and the report after it
		if i > 200 {
			t.Fatalf("%d requests after the handover, want 2", count()-before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
