package fleet

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A laptop's warnings are signed like its report: the server takes none
// without the laptop's certificate and a signature made with its key.
func TestServer_TakesALaptopsWarningsOnlySigned(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	srv := &Server{Gate: NewGate(GateOptions{Send: func(*Payload) bool { return true }}), Workspace: "ws-1", Roots: roots}
	hs := &http.Server{Handler: srv.Handler(http.NotFoundHandler()), Protocols: new(http.Protocols)}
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
	client := collectorlogs.NewLogsServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req := &collectorlogs.ExportLogsServiceRequest{}
	if _, err := client.Export(ctx, req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("warnings with no certificate: %v, want Unauthenticated", err)
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cert, proof, err := Prove(leaf, key, body, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert), req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("warnings with the certificate and no signature: %v, want Unauthenticated", err)
	}
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof), req); err != nil {
		t.Fatalf("signed warnings were refused: %v", err)
	}
}
