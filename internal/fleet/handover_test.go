package fleet

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A laptop is handed over under the name its certificate gives it, to whom the
// core names for the pass; without its signature, or with a pass that is not
// good, it stays.
func TestServer_ALaptopIsHandedOver(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	gate := NewGate(GateOptions{Person: (&ownerSpot{}).take})
	var took string
	srv := &Server{Gate: gate, Workspace: "ws-1", Roots: roots, TakeOver: func(_ context.Context, name, pass string) (string, error) {
		took = name + " " + pass
		switch pass {
		case "good":
			return "github:ann", nil
		case "away":
			return "", errors.New("no core")
		}
		return "", ErrNoSpot
	}}
	srv.SetRevoked(nil)
	hs := &http.Server{Handler: srv.Handler(http.NotFoundHandler()), Protocols: new(http.Protocols)}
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
	send := func(scope, pass string, signed bool) (codes.Code, bool) {
		req := &collectorlogs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
			Scope:      &commonpb.InstrumentationScope{Name: scope},
			LogRecords: []*logspb.LogRecord{{Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: pass}}}},
		}}}}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if signed {
			body, _ := proto.MarshalOptions{Deterministic: true}.Marshal(req)
			cert, proof, err := Prove(leaf, key, body, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			ctx = metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof)
		}
		var h metadata.MD
		_, err := collectorlogs.NewLogsServiceClient(conn).Export(ctx, req, grpc.Header(&h))
		return status.Code(err), len(h.Get(handoverHeader)) == 1
	}
	for _, c := range []struct {
		scope, pass string
		signed      bool
		code        codes.Code
		taken       bool
	}{
		{handoverScope, "good", false, codes.Unauthenticated, false},
		{handoverScope, "bad", true, codes.FailedPrecondition, false},
		{handoverScope, "", true, codes.FailedPrecondition, false},
		{handoverScope, "away", true, codes.Unavailable, false},
		{"triage", "good", true, codes.OK, false}, // a warning
	} {
		if code, taken := send(c.scope, c.pass, c.signed); code != c.code || taken != c.taken {
			t.Errorf("%+v: %v, taken %v", c, code, taken)
		}
		if who := gate.owners["lap-1"]; who != "" {
			t.Fatalf("%+v: the laptop went to %q", c, who)
		}
	}
	if code, taken := send(handoverScope, "good", true); code != codes.OK || !taken || took != "lap-1 good" || gate.owners["lap-1"] != "github:ann" {
		t.Fatalf("%v, taken %v, asked %q, owners %v", code, taken, took, gate.owners)
	}
	if n := gate.Warnings.Load(); n != 1 {
		t.Fatalf("%d warnings: a pass was taken for one", n)
	}
	srv.TakeOver = nil
	if code, _ := send(handoverScope, "good2", true); code != codes.Unimplemented {
		t.Fatalf("with no way to hand over: %v", code)
	}
}
