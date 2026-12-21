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
	"google.golang.org/protobuf/types/known/emptypb"
)

// A laptop's warnings are signed like its report: the server takes none
// without the laptop's certificate and a signature made with its key.
func TestServer_TakesALaptopsWarningsOnlySigned(t *testing.T) {
	roots, leaf, key := laptopCert(t, "ws-1")
	srv := &Server{Gate: NewGate(GateOptions{Send: func(*Payload) bool { return true }}), Workspace: "ws-1", Roots: roots}
	srv.SetRevoked(nil)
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

	// Every path of the server but the two it hands on is refused unsigned.
	for _, path := range []string{"/v1/logs", "/v1/metrics"} {
		resp, err := http.Post("http://"+ln.Addr().String()+path, "application/x-protobuf", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("an unsigned POST %s: %d, want 401", path, resp.StatusCode)
		}
	}

	// Every gRPC method the server has, whatever is registered on it later, is
	// refused unsigned; so is a method it does not have, and a stream.
	methods := []string{"/no.such.Service/Call"}
	for svc, info := range srv.grpc.GetServiceInfo() {
		for _, m := range info.Methods {
			methods = append(methods, "/"+svc+"/"+m.Name)
		}
	}
	if len(methods) < 3 {
		t.Fatalf("the server's methods were not listed: %v", methods)
	}
	for _, m := range methods {
		if err := conn.Invoke(ctx, m, &emptypb.Empty{}, &emptypb.Empty{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("an unsigned call of %s: %v, want Unauthenticated", m, err)
		}
	}
	st, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, "/no.such.Service/Stream")
	if err == nil {
		_ = st.CloseSend()
		err = st.RecvMsg(&emptypb.Empty{})
	}
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("an unsigned stream: %v, want Unauthenticated", err)
	}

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
	// A request routed by a key that is not of its certificate's name is refused; by its own, taken.
	_, proofR, _ := Prove(leaf, key, body, time.Now().Add(4*time.Second))
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proofR, RouteHeader, RouteKey("another-laptop")), req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a request routed by another laptop's key: %v, want Unauthenticated", err)
	}
	_, proofS, _ := Prove(leaf, key, body, time.Now().Add(5*time.Second))
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proofS, RouteHeader, RouteKey("lap-1")), req); err != nil {
		t.Fatalf("a request routed by its own key was refused: %v", err)
	}
	// A revoked laptop is refused though its certificate still reads as valid.
	srv.SetRevoked([]string{"lap-1"})
	_, proof2, _ := Prove(leaf, key, body, time.Now().Add(time.Second))
	if _, err := client.Export(metadata.AppendToOutgoingContext(ctx, ProofCertHeader, cert, ProofHeader, proof2), req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a revoked laptop: %v, want Unauthenticated", err)
	}
	// A request that comes before the first list waits for it.
	late := &Server{Workspace: "ws-1", Roots: roots}
	go func() { time.Sleep(50 * time.Millisecond); late.SetRevoked(nil) }()
	_, proof3, _ := Prove(leaf, key, body, time.Now().Add(2*time.Second))
	if _, err := late.sender([]string{cert}, []string{proof3}, body); err != nil {
		t.Fatalf("a request that came before the list was not held for it: %v", err)
	}
	// What one run took, the next run does not take again.
	late.File = t.TempDir() + "/last.json"
	late.SaveLast()
	next := &Server{Workspace: "ws-1", Roots: roots, File: late.File}
	next.SetRevoked(nil)
	next.LoadLast()
	if _, err := next.sender([]string{cert}, []string{proof3}, body); err == nil {
		t.Fatal("a request an earlier run took was taken again after a restart")
	}
	_, proof4, _ := Prove(leaf, key, body, time.Now().Add(3*time.Second))
	if _, err := next.sender([]string{cert}, []string{proof4}, body); err != nil {
		t.Fatalf("a newer request was refused after a restart: %v", err)
	}
	// A server that was never told who is revoked takes nothing.
	listWait = 100 * time.Millisecond
	fresh := &Server{Workspace: "ws-1", Roots: roots}
	if _, err := fresh.sender([]string{cert}, []string{proof2}, body); err == nil {
		t.Fatal("a server with no list of revoked laptops took a report")
	}
}
