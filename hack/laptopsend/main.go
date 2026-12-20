// Command laptopsend sends one laptop's report as the load balancer would
// hand it on: a gRPC call with the laptop's certificate in a header. It is a
// tool for trying the laptop function inside the cluster, past the load
// balancer.
package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"flag"
	"fmt"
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
	flag.Parse()
	raw, err := os.ReadFile(*certFile)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	block, _ := pem.Decode(raw)
	leaf := ":" + base64.StdEncoding.EncodeToString(block.Bytes) + ":"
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
	conn, err := grpc.NewClient(*addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, ServerName: *authority})), grpc.WithAuthority(*authority))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "x-client-cert-leaf", leaf), 60*time.Second)
	defer cancel()
	start := time.Now()
	_, err = collectormetrics.NewMetricsServiceClient(conn).Export(ctx, req)
	fmt.Printf("%s host=%s down=%q took=%s err=%v\n", time.Now().UTC().Format(time.TimeOnly), *host, *down, time.Since(start).Round(time.Millisecond), err)
	if err != nil {
		os.Exit(1)
	}
}
