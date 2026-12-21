// Command laptopsend sends one laptop's report as the load balancer would
// hand it on: a gRPC call with the laptop's certificate in a header. It is a
// tool for trying the laptop function inside the cluster, past the load
// balancer.
package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"flag"
	"fmt"
	"github.com/triageagent-dev/spot/internal/fleet"
	"google.golang.org/protobuf/proto"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

func kv(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8443", "where the gateway listens")
	authority := flag.String("authority", "triage-otlp.preview.gfknewron.com", "the host the laptop asked for")
	certFile := flag.String("cert", "", "the laptop's certificate, PEM")
	host := flag.String("host", "ate-one-1", "the laptop's name")
	down := flag.String("down", "", "parts that are not ready, comma-separated, of: disk0, battery, memory")
	post := flag.String("url", "", "send the report as a plain POST to this address and not over gRPC, for example https://example.com/laptops/v1/metrics")
	keyFile := flag.String("key", "", "the laptop's key, PEM: the report is signed with it")
	forge := flag.Bool("forge", false, "send the certificate with no signature, as a forger without the key would")
	hostHeader := flag.String("host-header", "", "with -url: the Host to ask for")
	flag.Parse()
	raw, err := os.ReadFile(*certFile)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	block, _ := pem.Decode(raw)
	// The laptop signs its report with its own key (fleet.Prove). -forge
	// sends the certificate alone, in the header a hop in front once added,
	// to show such a report is refused.
	prove := func(body []byte) (string, string) {
		if *forge {
			return ":" + base64.StdEncoding.EncodeToString(block.Bytes) + ":", ""
		}
		pair, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		signer, ok := pair.PrivateKey.(crypto.Signer)
		if !ok {
			fmt.Println("the key cannot sign")
			os.Exit(1)
		}
		cert, proof, err := fleet.Prove(block.Bytes, signer, body, time.Now())
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		return cert, proof
	}
	notReady := map[string]bool{}
	for _, d := range strings.Split(*down, ",") {
		notReady[d] = true
	}
	now := time.Now()
	var pts []*metricspb.NumberDataPoint
	for _, p := range [][3]string{{"disk0", "volume", "Volume C: 212 GB free of 476 GB"}, {"battery", "battery", "Battery at 91% of its design capacity"}, {"memory", "memory", "16 GB, 41% in use"}} {
		v, note := int64(1), p[2]
		if notReady[p[0]] {
			v = 0
			switch p[0] {
			case "disk0":
				note = "Volume C: 1 GB free of 476 GB, the disk reports 37 reallocated sectors"
			case "battery":
				note = "Battery at 38% of its design capacity, service recommended"
			default:
				note = "Memory test failed at the last start"
			}
		}
		pts = append(pts, &metricspb.NumberDataPoint{TimeUnixNano: uint64(now.UnixNano()), Value: &metricspb.NumberDataPoint_AsInt{AsInt: v},
			Attributes: []*commonpb.KeyValue{kv("part", p[0]), kv("kind", p[1]), kv("report", strconv.FormatInt(now.Unix(), 10)), kv("note", note)}})
	}
	req := &collectormetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{kv("host.name", *host), kv("k8s.namespace.name", *host),
			kv("triage.computer.description", "test laptop sent past the load balancer"), kv("os.version", "Windows 11 26H1")}},
		ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: &commonpb.InstrumentationScope{Name: "triage.computer"},
			Metrics: []*metricspb.Metric{{Name: "triage.computer.part", Unit: "1", Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: pts}}}}}},
	}}}
	if *post != "" {
		body, err := proto.Marshal(req)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		hr, _ := http.NewRequest(http.MethodPost, *post, bytes.NewReader(body))
		hr.Header.Set("Content-Type", "application/x-protobuf")
		if *hostHeader != "" {
			hr.Host = *hostHeader
		}
		tc := &tls.Config{}
		cert, proof := prove(body)
		hr.Header.Set(fleet.ProofCertHeader, cert)
		if proof != "" {
			hr.Header.Set(fleet.ProofHeader, proof)
		} else {
			hr.Header.Set("X-Client-Cert-Leaf", cert)
		}
		start := time.Now()
		resp, err := (&http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}).Do(hr)
		status := 0
		if err == nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		fmt.Printf("%s host=%s down=%q took=%s status=%d err=%v\n", time.Now().UTC().Format(time.TimeOnly), *host, *down, time.Since(start).Round(time.Millisecond), status, err)
		if err != nil || status/100 != 2 {
			os.Exit(1)
		}
		return
	}
	conn, err := grpc.NewClient(*addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, ServerName: *authority})), grpc.WithAuthority(*authority))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer func() { _ = conn.Close() }()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	cert, proof := prove(body)
	md := []string{fleet.ProofCertHeader, cert, "x-client-cert-leaf", cert}
	if proof != "" {
		md = []string{fleet.ProofCertHeader, cert, fleet.ProofHeader, proof}
	}
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), md...), 60*time.Second)
	defer cancel()
	start := time.Now()
	_, err = collectormetrics.NewMetricsServiceClient(conn).Export(ctx, req)
	fmt.Printf("%s host=%s down=%q took=%s err=%v\n", time.Now().UTC().Format(time.TimeOnly), *host, *down, time.Since(start).Round(time.Millisecond), err)
	if err != nil {
		os.Exit(1)
	}
}
