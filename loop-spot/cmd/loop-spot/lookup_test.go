package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/triageagent-dev/spot/internal/agent"
	"github.com/triageagent-dev/spot/internal/config"
	"github.com/triageagent-dev/spot/internal/edges"
	"github.com/triageagent-dev/spot/internal/fleet"
	"github.com/triageagent-dev/spot/internal/identity"
	"github.com/triageagent-dev/spot/internal/triggers"
)

type said struct {
	text, replyTo string
	hop           int
}

type fakeBus struct{ got []said }

func (b *fakeBus) SayInBus(_ context.Context, text, replyTo, _ string, hop int) error {
	b.got = append(b.got, said{text, replyTo, hop})
	return nil
}

// TestLaptopsTurn_AnswersEachRequestFromTheGate: a request in the bus is
// answered in the bus, as a reply to it one hop on, from what the gate keeps.
func TestLaptopsTurn_AnswersEachRequestFromTheGate(t *testing.T) {
	now := time.Now()
	g := fleet.NewGate(fleet.GateOptions{Now: func() time.Time { return now }})
	g.Observe(fleet.Report{Host: "alpha-mac", At: now, Parts: []fleet.Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	bus := &fakeBus{}
	res := laptopsTurn{gate: g, bus: bus}.Run(context.Background(), agent.Turn{Requests: []edges.Request{{ID: "r1", Text: "how is alpha-mac?", Hop: 1}}})
	if len(bus.got) != 1 || bus.got[0].replyTo != "r1" || bus.got[0].hop != 2 || !strings.Contains(bus.got[0].text, "alpha-mac: reporting") {
		t.Fatalf("answers: %+v", bus.got)
	}
	if !strings.Contains(res.Summary, "1 requests answered") || res.Model != "none" {
		t.Fatalf("summary: %+v", res)
	}
}

// TestWithLaptops_PagesTheGateAndPassesTheRest: the control "laptops" is
// answered from the gate; any other goes on.
func TestWithLaptops_PagesTheGateAndPassesTheRest(t *testing.T) {
	now := time.Now()
	g := fleet.NewGate(fleet.GateOptions{Now: func() time.Time { return now }})
	g.Observe(fleet.Report{Host: "alpha-mac", At: now, Parts: []fleet.Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	passed := false
	f := withLaptops(g, func(_ context.Context, c triggers.Control) triggers.ControlResult {
		passed = true
		return triggers.ControlResult{ID: c.ID, OK: true}
	})
	res := f(context.Background(), triggers.Control{ID: "c1", Op: "laptops", Q: "alpha"})
	var page fleet.LaptopPage
	if !res.OK || json.Unmarshal([]byte(res.Body), &page) != nil || page.Matched != 1 || page.Rows[0].Host != "alpha-mac" || passed {
		t.Fatalf("laptops: %+v", res)
	}
	if f(context.Background(), triggers.Control{ID: "c2", Op: "list"}); !passed {
		t.Fatal("another control did not go on")
	}
}

// TestLaptops_TheListIsAnsweredAtOnce: the core's first request to a spot that
// has just started may be the one for the list.
func TestLaptops_TheListIsAnsweredAtOnce(t *testing.T) {
	// Not t.TempDir: the gate saves its state as it ends, after the test.
	dir, err := os.MkdirTemp("", "laptops")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("the-core"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := triggers.NewLink("http://127.0.0.1:1", triggers.Cert{Name: "laptops-spot", Workspace: "team", TokenFile: filepath.Join(dir, "token"),
		Open: func() (*identity.Identity, error) { return nil, errors.New("not needed") }}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ca := httptest.NewTLSServer(nil)
	ca.Close()
	pemCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate().Raw})
	_, h, err := laptops(t.Context(), config.Config{Tenant: "team", Name: "laptops-spot", StateDir: dir, FleetEventsURL: "http://127.0.0.1:1/events/laptops/",
		FleetClientCA: base64.StdEncoding.EncodeToString(pemCA)}, l, l.Handler(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/frame", strings.NewReader(`{"control":{"id":"c1","op":"laptops"}}`))
	r.Header.Set("Authorization", "Bearer the-core")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
