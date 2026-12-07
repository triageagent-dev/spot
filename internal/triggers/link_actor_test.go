package triggers

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/triageagent-dev/spot/internal/identity"
	"github.com/triageagent-dev/spot/internal/injected"
)

// An actor the core knows by the platform's token holds nothing: it makes no
// key, joins nothing, says hello with no certificate, is given no token, and
// sends the placeholder on everything. What the core sends it still has to be
// a token the core CA signed; the placeholder opens nothing.
func TestAnActorKnownByThePlatformTokenHoldsNothing(t *testing.T) {
	c := newLinkCore(t)
	var mu sync.Mutex
	var kinds, bearers []string
	var helloBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Kind  string         `json:"kind"`
			Nonce []byte         `json:"nonce"`
			Hello map[string]any `json:"hello"`
		}
		_ = json.Unmarshal(body, &in)
		mu.Lock()
		bearers = append(bearers, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == LinkReportPath:
			mu.Lock()
			kinds = append(kinds, "report")
			mu.Unlock()
			_, _ = io.WriteString(w, `{"budget":{"spent":5,"cap":100,"remaining":95}}`)
		case in.Kind == "challenge":
			mu.Lock()
			kinds = append(kinds, "challenge")
			mu.Unlock()
			nonce := []byte("core-nonce-0123456789")
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "challenge", "challenge": map[string]any{
				"nonce": nonce, "caCert": c.caDER, "agentNonce": in.Nonce,
				"sig": ed25519.Sign(c.caPriv, identity.ProofMessage("challenge", nonce, base64Std(in.Nonce))),
			}})
		case in.Kind == "hello":
			mu.Lock()
			kinds, helloBody = append(kinds, "hello"), in.Hello
			mu.Unlock()
			_, _ = io.WriteString(w, `{"kind":"hello","name":"Example","actor":"spots/s0123","tasks":true}`)
		default:
			mu.Lock()
			kinds = append(kinds, in.Kind)
			mu.Unlock()
			http.Error(w, `{"error":"not expected"}`, http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	// What an earlier join by certificate left behind is dropped.
	for _, f := range []string{"key.pem", "cert.der"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := NewLink(srv.URL, Cert{
		Open: func() (*identity.Identity, error) {
			return identity.LoadTrust(dir, "example-spot", "ws-1", identity.Fingerprint(c.caPub))
		},
		Name: "example-spot", Workspace: "ws-1", Version: "test", TokenFile: tok,
		GatewayBearer: injected.Token, ActorIdentity: true,
	}, quiet())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runUntilCleanup(t, cancel, ctx, l.Run)
	wctx, wcancel := context.WithTimeout(ctx, 20*time.Second)
	defer wcancel()
	if err := l.WaitReady(wctx); err != nil {
		t.Fatalf("never ready: %v", err)
	}
	wait(t, "connected", l.Connected)
	if !l.TasksOffered() {
		t.Fatal("the hello's answer was not taken")
	}

	l.ReportStats(Stats{})
	l.Idle()

	mu.Lock()
	defer mu.Unlock()
	for _, k := range kinds {
		if k != "challenge" && k != "hello" && k != "report" {
			t.Fatalf("the actor sent a %q: it joins nothing (%v)", k, kinds)
		}
	}
	if helloBody["cert"] != nil || helloBody["proof"] != nil || helloBody["tokenCheck"] != "signed" {
		t.Fatalf("hello: %v", helloBody)
	}
	for _, b := range bearers {
		if b != "Bearer "+injected.Token {
			t.Fatalf("a request carried %q, not the placeholder", b)
		}
	}
	for _, f := range []string{"key.pem", "cert.der", "token"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("the actor keeps %s", f)
		}
	}

	// What the core sends: a token its CA signed for this spot is taken, with
	// no key of the spot's in it; the placeholder and a stranger's are not.
	good := c.coreToken("example-spot", "ws-1", "", time.Now().Add(10*time.Minute))
	if resp := frameReqAs(t, l, "/frame", `{"rooms":["team"]}`, good); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("a frame with a signed token: %d", resp.StatusCode)
	}
	for name, bad := range map[string]string{
		"the placeholder": injected.Token,
		"another spot":    c.coreToken("other-spot", "ws-1", "", time.Now().Add(10*time.Minute)),
		"no token":        "",
	} {
		if resp := frameReqAs(t, l, "/frame", `{"rooms":["team"]}`, bad); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: %d", name, resp.StatusCode)
		}
	}
}
