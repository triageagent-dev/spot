// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/go-logr/logr"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"

	"github.com/triageagent-dev/spot/k8s-spot/push"
)

var deviceURIs = []*url.URL{{Scheme: "triage", Opaque: "device/lap"}, {Scheme: "triage", Opaque: "tenant/ws-1"}}

// A core-signed certificate is due past half its life.
func TestRenewDue(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &x509.Certificate{Subject: pkix.Name{CommonName: "device:lap"}, URIs: deviceURIs, NotBefore: from, NotAfter: from.Add(24 * time.Hour)}
	if renewDue(c, from.Add(11*time.Hour)) {
		t.Error("due at hour 11 of 24")
	}
	if !renewDue(c, from.Add(13*time.Hour)) {
		t.Error("not due at hour 13 of 24")
	}
	if !renewDue(c, from.Add(72*time.Hour)) {
		t.Error("not due after its end")
	}
}

// pairFiles writes a self-signed certificate and its key and returns the
// paths and the pair's PEM.
func pairFiles(t *testing.T, dir string, notBefore, notAfter time.Time) (certFile, keyFile string, certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "device:lap"}, URIs: deviceURIs, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return
}

// reportServer is a receiver that takes metrics and logs.
type reportServer struct {
	collectormetrics.UnimplementedMetricsServiceServer
}

func (reportServer) Export(context.Context, *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

type logServer struct {
	collectorlogs.UnimplementedLogsServiceServer
}

func (logServer) Export(context.Context, *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}

func startReportServer(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	collectormetrics.RegisterMetricsServiceServer(srv, reportServer{})
	collectorlogs.RegisterLogsServiceServer(srv, logServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// A replacement of the certificate and key that stops between the two
// renames leaves a computer that can still read its pair.
func TestKeepCutShortStillLeavesAPair(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	certFile, keyFile, _, _ := pairFiles(t, dir, now.AddDate(0, 0, -300), now.AddDate(0, 0, 60))
	e := &Exporter{opts: ExporterOptions{CertFile: certFile, KeyFile: keyFile, Log: logr.Discard()}}
	other := t.TempDir()
	_, _, newCert, newKey := pairFiles(t, other, now.Add(-time.Hour), now.AddDate(1, 0, 0))

	renames := 0
	renameFile = func(from, to string) error {
		renames++
		if renames == 2 { // the key is replaced, the certificate is not
			return errors.New("cut short")
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { renameFile = os.Rename })
	if err := e.keep(string(newCert), string(newKey)); err == nil {
		t.Fatal("keep did not stop")
	}
	if !e.enrolled() {
		t.Fatal("after a replacement cut short the certificate and key do not belong together")
	}
	renameFile = os.Rename
	pair, err := loadPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := x509.ParseCertificate(pair.Certificate[0])
	if got.NotAfter.Before(now.AddDate(0, 6, 0)) {
		t.Errorf("the pair read is the old one, ending %v", got.NotAfter)
	}
	for _, f := range []string{certFile, keyFile} {
		if _, err := os.Stat(f + nextSuffix); err == nil {
			t.Errorf("%s was left behind", f+nextSuffix)
		}
	}
}

// A replacement that goes through leaves the new pair, for the owner only.
func TestKeepReplacesThePair(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	certFile, keyFile, _, _ := pairFiles(t, dir, now.AddDate(0, 0, -300), now.AddDate(0, 0, 60))
	e := &Exporter{opts: ExporterOptions{CertFile: certFile, KeyFile: keyFile, Log: logr.Discard()}}
	_, _, newCert, newKey := pairFiles(t, t.TempDir(), now.Add(-time.Hour), now.AddDate(1, 0, 0))
	if err := e.keep(string(newCert), string(newKey)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(certFile); string(b) != string(newCert) {
		t.Error("the certificate was not replaced")
	}
	if runtime.GOOS != "windows" {
		for _, f := range []string{certFile, keyFile} {
			if st, err := os.Stat(f); err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("%s: %v %v", f, st, err)
			}
		}
	}
}

// With no pair at all, a replacement that wrote both files and stopped
// before the first rename is finished by the next read.
func TestKeepFinishedWhenNothingWasRenamed(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	_, _, newCert, newKey := pairFiles(t, t.TempDir(), time.Now().Add(-time.Hour), time.Now().AddDate(1, 0, 0))
	_ = os.WriteFile(certFile+nextSuffix, newCert, 0o600)
	_ = os.WriteFile(keyFile+nextSuffix, newKey, 0o600)
	if _, err := loadPair(certFile, keyFile); err != nil {
		t.Fatal(err)
	}
}

// A certificate that is not in a device's form is not the core's to renew.
func TestRenewDue_ACertificateOfTheEarlierForm(t *testing.T) {
	now := time.Now()
	certFile, keyFile := oldFormPair(t, now.Add(-time.Hour), now.Add(time.Hour))
	pair, err := loadPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if renewDue(c, now.Add(2*time.Hour)) {
		t.Fatal("a certificate of the earlier form is due")
	}
}

func oldFormPair(t *testing.T, notBefore, notAfter time.Time) (certFile, keyFile string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "lap"},
		URIs: []*url.URL{{Scheme: "spiffe", Host: "triage-agent", Path: "/tenant/ws-1"}}, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return
}

// The token is of no use once the computer holds a working pair, so its file
// goes; while the pair has run out, it stays.
func TestTokenFileGoesWhenAPairIsHeld(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name     string
		notAfter time.Time
		kept     bool
	}{{"working", now.AddDate(1, 0, 0), false}, {"run out", now.Add(-time.Minute), true}} {
		t.Run(c.name, func(t *testing.T) {
			certFile, keyFile, _, _ := pairFiles(t, t.TempDir(), now.Add(-time.Hour), c.notAfter)
			token := filepath.Join(t.TempDir(), "fleet.token")
			_ = os.WriteFile(token, []byte("tok\n"), 0o600)
			e, err := NewExporter(ExporterOptions{Endpoint: startReportServer(t), Host: "lap", Insecure: true,
				CertFile: certFile, KeyFile: keyFile, TokenFile: token, Core: "127.0.0.1:1", Log: logr.Discard()})
			if err != nil {
				t.Fatal(err)
			}
			e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
			if err := e.Report(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(token); (err == nil) != c.kept {
				t.Fatalf("token file kept: %v, want %v", err == nil, c.kept)
			}
		})
	}
}

type stuckServer struct {
	collectormetrics.UnimplementedMetricsServiceServer
	entered chan struct{}
	release chan struct{}
}

func (s stuckServer) Export(context.Context, *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	s.entered <- struct{}{}
	<-s.release
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

// A report that waits behind another one gives up when its own time runs
// out: the last report of a computer that shuts down has seconds.
func TestAWaitingReportKeepsItsDeadline(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := stuckServer{entered: make(chan struct{}, 2), release: make(chan struct{})}
	srv := grpc.NewServer()
	collectormetrics.RegisterMetricsServiceServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	e, err := NewExporter(ExporterOptions{Endpoint: lis.Addr().String(), Host: "lap", Insecure: true, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	e.parts["Volume/c"] = push.AppEvent{Name: "c", Kind: "Volume", Ready: true}
	first := make(chan error, 1)
	go func() { first <- e.Report(context.Background()) }()
	<-s.entered
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- e.Report(ctx) }()
	select {
	case err := <-second:
		if err == nil {
			t.Error("the waiting report said it arrived")
		}
	case <-time.After(3 * time.Second):
		t.Error("the waiting report outlived its deadline")
	}
	close(s.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

// A new certificate beside the old key, with the new key still where it was
// written, is repaired: the two renames may reach the disk in either order.
func TestLoadPairRepairsANewCertificateBesideTheOldKey(t *testing.T) {
	now := time.Now()
	certFile, keyFile, _, _ := pairFiles(t, t.TempDir(), now.AddDate(0, 0, -300), now.AddDate(0, 0, 60))
	_, _, newCert, newKey := pairFiles(t, t.TempDir(), now.Add(-time.Hour), now.AddDate(1, 0, 0))
	_ = os.WriteFile(certFile, newCert, 0o600)
	_ = os.WriteFile(keyFile+nextSuffix, newKey, 0o600)
	if _, err := loadPair(certFile, keyFile); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(keyFile); string(b) != string(newKey) {
		t.Error("the new key was not put in place")
	}
}
