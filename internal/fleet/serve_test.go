package fleet

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"google.golang.org/protobuf/proto"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func kv(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// laptopCert makes a certificate authority and a laptop's certificate for
// workspace, and returns the pool, the certificate and the laptop's key.
func laptopCert(t *testing.T, workspace string) (*x509.CertPool, []byte, *ecdsa.PrivateKey) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caT := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "laptops"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caT, caT, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafT := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "device:lap-1"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs: []*url.URL{{Scheme: "triage", Opaque: "tenant/" + workspace}}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafT, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool, leafDER, key
}

// A laptop's report is a gRPC call that arrives over HTTP/2 without TLS on
// the port the core's requests come to. It is taken when the certificate the
// load balancer handed on is of this workspace, and refused otherwise.
func TestServer_TakesALaptopsReportOverGRPC(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	_, foreignLeaf, foreignKey := laptopCert(t, "ws-1") // another authority
	var told []State
	gate := NewGate(GateOptions{Send: func(p *Payload) bool { told = append(told, p.Changed...); return true }})
	srv := &Server{Gate: gate, Workspace: "ws-1", Roots: roots}
	srv.SetRevoked(nil)
	other := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	hs := &http.Server{Handler: srv.Handler(other), Protocols: new(http.Protocols)}
	hs.Protocols.SetHTTP1(true)
	hs.Protocols.SetUnencryptedHTTP2(true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = hs.Serve(ln) }()
	defer func() { _ = hs.Close() }()

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	req := &collectormetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("host.name", "another-laptops-name"), kv("k8s.namespace.name", "lap-1")}},
		ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{Name: MetricPart, Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{
			DataPoints: []*metricspb.NumberDataPoint{{Attributes: []*commonpb.KeyValue{kv("part", "disk0"), kv("kind", "volume"), kv("report", "1766000000")},
				Value: &metricspb.NumberDataPoint_AsInt{AsInt: 1}}}}}}}}},
	}}}
	client := collectormetrics.NewMetricsServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	with := func(leaf []byte, key *ecdsa.PrivateKey, body []byte, at time.Time) context.Context {
		cert, proof, err := Prove(leaf, key, body, at)
		if err != nil {
			t.Fatal(err)
		}
		return metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof)
	}
	now := time.Now()
	if _, err := client.Export(ctx, req); err == nil {
		t.Fatal("a report with no certificate was taken")
	}
	// The certificate is public: showing it, in any header, proves nothing.
	cert, _, _ := Prove(leaf, key, body, now)
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, "x-client-cert-leaf", cert), req); err == nil {
		t.Fatal("a report with the laptop's certificate and no signature was taken")
	}
	if _, err := client.Export(with(leaf, foreignKey, body, now), req); err == nil {
		t.Fatal("a report signed with another key was taken")
	}
	if _, err := client.Export(with(foreignLeaf, foreignKey, body, now), req); err == nil {
		t.Fatal("a report with another authority's certificate was taken")
	}
	if _, err := client.Export(with(leaf, key, []byte("another report"), now), req); err == nil {
		t.Fatal("a signature of another report was taken")
	}
	if _, err := client.Export(with(leaf, key, body, now.Add(-time.Hour)), req); err == nil {
		t.Fatal("a report signed an hour ago was taken")
	}
	if _, err := client.Export(with(leaf, key, body, now), req); err != nil {
		t.Fatalf("the laptop's report was refused: %v", err)
	}
	// The same request again is a repeat, whoever sends it.
	if _, err := client.Export(with(leaf, key, body, now), req); err == nil {
		t.Fatal("the same report was taken twice")
	}
	if _, err := client.Export(with(leaf, key, body, now.Add(-time.Minute)), req); err == nil {
		t.Fatal("a report older than the laptop's last one was taken")
	}
	gate.flushChanged()
	// The laptop is named by its certificate, whatever its report says.
	if len(told) != 1 || told[0].Host != "lap-1" || len(told[0].Parts) != 1 {
		t.Fatalf("the core was told %+v, want lap-1 whole", told)
	}
	// What is not a report goes on to the spot's own handler.
	resp, err := http.Get("http://" + ln.Addr().String() + "/readyz")
	if err != nil || resp.StatusCode != http.StatusTeapot {
		t.Fatalf("another request did not reach the spot's handler: %v %v", resp, err)
	}
}

// The routing key is of the name: the same name gives the same key, and it
// is what a laptop's own kit sends.
func TestRouteKey_IsOfTheName(t *testing.T) {
	if RouteKey("load-00021") != RouteKey("load-00021") || RouteKey("load-00021") == RouteKey("load-00022") || len(RouteKey("x")) != 8 {
		t.Fatalf("keys = %q %q", RouteKey("load-00021"), RouteKey("load-00022"))
	}
}
