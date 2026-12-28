package personal

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/triageagent-dev/spot/internal/decide"
	"github.com/triageagent-dev/spot/internal/events"
)

// An event goes in over HTTP, the decision model is asked over HTTP too, and what
// was learned is in the instructions of the next request.
func TestAnEventForThePerson(t *testing.T) {
	yes := "0.93"
	var question string
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		question = string(raw)
		_, _ = io.WriteString(w, `{"answers":{"q0":{"noul":`+yes+`},"q1":{"choice":"device"}},"usage":{"input_tokens":400}}`)
	}))
	defer model.Close()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := decide.New(model.URL, "")
	s, err := New(Options{Zerostack: self, Dir: t.TempDir(), Models: []string{"m-1"}, Gateway: "http://127.0.0.1:1", Project: "p", Events: m, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	var cost asked
	send := func(body string) (int, events.Outcome) {
		t.Helper()
		resp, err := http.Post(srv.URL+"/events", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			events.Outcome
			Asked asked `json:"asked"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		cost = out.Asked
		return resp.StatusCode, out.Outcome
	}
	code, out := send(`{"subject":"laptop studio","topic":"disk","text":"Disk is 97% full.","problem":true,"report":true}`)
	if code != http.StatusOK || out.Do != events.Tell || out.Report == nil || !strings.Contains(question, "97% full") {
		t.Fatalf("%d %+v, asked %s", code, out, question)
	}
	yes = "0.05"
	if _, out = send(`{"subject":"repository example","topic":"build","text":"Build 7 passed."}`); out.Do != events.Know {
		t.Errorf("news: %+v", out)
	}
	if cost != (asked{Model: m.Name, Calls: 1, Input: 400}) {
		t.Errorf("the second event cost %+v", cost)
	}
	p := &engine{s: s, spec: spec{System: "YOU ARE A SPOT"}}
	r, _, err := p.instruct(strings.NewReader(`{"contents":[]}`), true)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(r)
	if said := string(raw); !strings.Contains(said, "97% full") || !strings.Contains(said, "Build 7 passed") {
		t.Errorf("the spot does not know: %s", said)
	}
	if code, _ = send(`{"subject":"x"}`); code != http.StatusBadRequest {
		t.Errorf("half an event: %d", code)
	}
}
