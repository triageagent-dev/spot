// Package personal runs zerostack, a small open source agent, as one person's agent in a
// sandbox of its own, an Agent Substrate actor.
//
// zerostack takes prompts on its standard input and tells of them on its standard
// output; it listens on no port. This package is what stands between it and the
// core: it serves the part of the Gemini Interactions API the core speaks to a
// managed agent, so the core drives this sandbox as it drives that one.
//
//	GET  /readyz
//	POST /interactions               starts a turn, or goes on with the results of functions
//	GET  /interactions/{id}          its state; answers at its end, or after a while
//	POST /interactions/{id}/cancel   stops it
//	POST /events                     an event for the person: drop, know or tell (events.go)
//
// Every request gets an engine of its own: the chat comes with the request, so what
// a person deleted there is gone here too, and no conversation grows for ever.
// One is always started ahead and waits (see Server.warm); the platform keeps
// it, in memory, while the actor is suspended.
//
// It checks no caller: the platform's router lets only the core reach an actor.
// It holds no credential: the egress and the gateway behind it put one on.
package personal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/triageagent-dev/spot/internal/events"
	"github.com/triageagent-dev/spot/internal/llm"
	"github.com/triageagent-dev/spot/internal/telemetry"
)

const (
	maxRequest = 32 << 20
	// keptTurns is how many ended turns can still be read.
	keptTurns = 16
	// pollWait is how long a read of a running turn waits for its end.
	pollWait = 10 * time.Second
	// gather is how long a call for the caller waits for others of the same step.
	gather = 50 * time.Millisecond
)

// The states of a turn, as the Interactions API has them.
const (
	statusRunning   = "in_progress"
	statusDone      = "completed"
	statusFailed    = "failed"
	statusCancelled = "cancelled"
	statusAction    = "requires_action"
)

// Options configure New.
type Options struct {
	// Zerostack is the path of the zerostack binary.
	Zerostack string
	// Dir is the workspace, on a durable volume.
	Dir string
	// CAFile is the bundle the sandbox's programs trust, empty for the system's.
	CAFile string
	// Models may be asked for; the first is the default.
	Models []string
	Effort string
	// Gateway is the address in front of Vertex AI, Project and Region the place
	// there.
	Gateway, Project, Region string
	// Tools is the MCP address of the gateway that federates the connected
	// services, empty for a spot that has none.
	Tools string
	// Events judges what is sent to POST /events with this model; without one a new
	// problem is always told.
	Events events.Asker
	Log    *slog.Logger
	// Trace sends the turns' spans, nil for none. It is made without content:
	// what a person says to their own spot is on no span.
	Trace *telemetry.Provider
}

// Server runs turns, one at a time.
type Server struct {
	o       Options
	env     string // the sandbox's id: the workspace's, not the process's
	client  *http.Client
	events  *events.Book
	version string // the engine's
	// provider is who the gateway said served the last model request.
	provider atomic.Value
	after    sync.WaitGroup // what still runs for requests that ended

	mu     sync.Mutex
	turns  map[string]*turn
	order  []string
	busy   *engine // the process a request is on
	ahead  *engine // the process that waits for the next request
	closed bool    // no process may be kept any more
}

// runner is what this program says of itself with every answer, so the caller
// shows what ran and not what it assumes.
type runner struct {
	Version string `json:"version"`
	// Provider is who served the last model request, in the gateway's words;
	// empty while the gateway has not said.
	Provider string `json:"provider"`
}

func (s *Server) runner() runner {
	p, _ := s.provider.Load().(string)
	return runner{Version: s.version, Provider: p}
}

// engineVersion asks the binary itself; without an answer only its name is known.
func engineVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	home, err := os.MkdirTemp("", "engine-version-")
	if err != nil {
		return engineName
	}
	defer func() { _ = os.RemoveAll(home) }()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Env = []string{"HOME=" + home}
	out, err := cmd.Output()
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	first = strings.TrimPrefix(first, engineName+" ")
	if err != nil || first == "" {
		return engineName
	}
	return engineName + " " + clip(first, 40)
}

const engineName = "zerostack"

// turn is one interaction: from a prompt, or the results of functions, to an
// answer or to calls for the caller.
type turn struct {
	id   string
	p    *engine
	done chan struct{}

	mu     sync.Mutex
	status string
	why    string
	steps  []step
	use    usage
}

type step struct {
	ID        string          `json:"id,omitempty"`
	Type      string          `json:"type"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Result    string          `json:"result,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Content   []textPart      `json:"content,omitempty"`
}

type textPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type usage struct {
	Total  int64 `json:"total_tokens"`
	Input  int64 `json:"total_input_tokens"`
	Cached int64 `json:"total_cached_tokens"`
	Output int64 `json:"total_output_tokens"`
}

func (u usage) minus(o usage) usage {
	return usage{Total: u.Total - o.Total, Input: u.Input - o.Input, Cached: u.Cached - o.Cached, Output: u.Output - o.Output}
}

// paid is what a budget counts: cached input is left out, as in the caller's books.
func (u usage) paid() int64 { return u.Input - u.Cached + u.Output }

// New prepares the workspace and starts an engine like the last one that was used.
func New(o Options) (*Server, error) {
	if o.Zerostack == "" || o.Dir == "" || o.Gateway == "" || o.Project == "" || len(o.Models) == 0 {
		return nil, errors.New("personal: the binary, a workspace, a gateway, a project and a model are needed")
	}
	if !slices.Contains([]string{"", "minimal", "low", "medium", "high"}, o.Effort) {
		return nil, fmt.Errorf("personal: the effort is minimal, low, medium or high, not %q", o.Effort)
	}
	if o.Region == "" {
		o.Region = "global"
	}
	if err := os.MkdirAll(filepath.Join(o.Dir, stateDir), 0o700); err != nil {
		return nil, err
	}
	idFile := filepath.Join(o.Dir, stateDir, "sandbox-id")
	id, err := os.ReadFile(idFile)
	if err != nil || len(strings.TrimSpace(string(id))) == 0 {
		id = []byte("box-" + newID())
		if err := os.WriteFile(idFile, id, 0o600); err != nil {
			return nil, err
		}
	}
	s := &Server{o: o, env: strings.TrimSpace(string(id)), client: &http.Client{Timeout: 5 * time.Minute}, turns: map[string]*turn{}}
	if s.events, err = events.Open(events.Options{File: filepath.Join(o.Dir, stateDir, "events.json"), Model: o.Events, Log: o.Log}); err != nil {
		return nil, err
	}
	s.version = engineVersion(o.Zerostack)
	if raw, err := os.ReadFile(s.specFile()); err == nil {
		var sp spec
		if json.Unmarshal(raw, &sp) == nil && slices.Contains(o.Models, sp.Model) {
			s.warm(sp)
		}
	}
	return s, nil
}

func (s *Server) specFile() string { return filepath.Join(s.o.Dir, stateDir, "agent.json") }

// warm starts the engine the next request will likely want: one with the same
// instructions, tools and model as this one had.
func (s *Server) warm(sp spec) {
	p, err := s.launch(sp)
	if err != nil {
		s.o.Log.Error("the engine did not start ahead", "err", err)
		return
	}
	s.mu.Lock()
	old := s.ahead
	if s.closed {
		old = p // Close has been here, and nothing would end this one
	} else {
		s.ahead = p
	}
	s.mu.Unlock()
	old.close()
}

// take gives a process for sp: the one that waits when it is of that kind and
// still runs, else a new one.
func (s *Server) take(sp spec) (*engine, bool, error) {
	s.mu.Lock()
	p := s.ahead
	s.ahead = nil
	s.mu.Unlock()
	if p != nil && p.alive() && p.spec.key() == sp.key() {
		return p, true, nil
	}
	p.close()
	if raw, err := json.Marshal(sp); err == nil {
		_ = os.WriteFile(s.specFile(), raw, 0o600)
	}
	p, err := s.launch(sp)
	return p, false, err
}

// Close ends every process, also one that is being started ahead. The caller
// has ended the requests before.
func (s *Server) Close() {
	s.mu.Lock()
	a, b := s.ahead, s.busy
	s.ahead, s.busy, s.closed = nil, nil, true
	s.mu.Unlock()
	a.close()
	b.close()
	s.after.Wait()
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Handler serves the core's routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /interactions", s.start)
	mux.HandleFunc("GET /interactions/{id}", s.read)
	mux.HandleFunc("POST /interactions/{id}/cancel", s.stop)
	mux.HandleFunc("POST /events", s.event)
	return mux
}

type request struct {
	Input       json.RawMessage `json:"input"`
	System      string          `json:"system_instruction"`
	Previous    string          `json:"previous_interaction_id"`
	Environment json.RawMessage `json:"environment"`
	Config      struct {
		Model  string `json:"model"`
		Budget int64  `json:"max_total_tokens"`
	} `json:"agent_config"`
	Tools []struct {
		Type string `json:"type"`
		function
	} `json:"tools"`
}

type function struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type inputPart struct {
	Type   string          `json:"type"`
	Text   string          `json:"text"`
	CallID string          `json:"call_id"`
	Result json.RawMessage `json:"result"`
	Data   string          `json:"data"`
	MIME   string          `json:"mime_type"`
}

func (p inputPart) result() string {
	var s string
	if json.Unmarshal(p.Result, &s) == nil {
		return s
	}
	return string(p.Result)
}

var errNoSandbox = errors.New("no such sandbox")

// sandbox checks the sandbox the request names: none, a new one, or this one.
func (q request) sandbox(mine string) error {
	if len(q.Environment) == 0 || string(q.Environment) == "null" {
		return nil
	}
	var id string
	if json.Unmarshal(q.Environment, &id) != nil {
		return errors.New("the network of this sandbox is set by its platform")
	}
	if id != "" && id != "remote" && id != mine {
		return errNoSandbox
	}
	return nil
}

// fileTypes are the attachments the engine can look at, and the end of their names.
var fileTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp", "application/pdf": ".pdf"}

// input is the request as a prompt and the results of functions. It takes text
// alone, so a picture or a document is put in the workspace and named.
func (s *Server) input(q request) (text string, results map[string]string, err error) {
	if json.Unmarshal(q.Input, &text) == nil {
		return text, nil, nil
	}
	var parts []inputPart
	if err := json.Unmarshal(q.Input, &parts); err != nil {
		return "", nil, errors.New("input is neither a text nor a list")
	}
	results = map[string]string{}
	var b strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "function_result":
			results[p.CallID] = p.result()
		case "text":
			b.WriteString(p.Text + "\n")
		case "image", "document":
			ext, ok := fileTypes[p.MIME]
			raw, derr := base64.StdEncoding.DecodeString(p.Data)
			if !ok || derr != nil {
				return "", nil, fmt.Errorf("an attachment of type %q is not read here", p.MIME)
			}
			name := filepath.Join(s.o.Dir, "inbox", time.Now().UTC().Format("20060102-150405-")+newID()[:6]+ext)
			if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return "", nil, err
			}
			if err := os.WriteFile(name, raw, 0o644); err != nil {
				return "", nil, err
			}
			fmt.Fprintf(&b, "[that attachment is the file %s: look at it with view_file]\n", name)
		default:
			return "", nil, fmt.Errorf("input of type %q is not read here", p.Type)
		}
	}
	return b.String(), results, nil
}

func (s *Server) spec(q request) (spec, error) {
	sp := spec{Model: q.Config.Model, System: q.System}
	if sp.Model == "" {
		sp.Model = s.o.Models[0]
	}
	if !slices.Contains(s.o.Models, sp.Model) {
		return sp, fmt.Errorf("model %q is not offered here", sp.Model)
	}
	for _, t := range q.Tools {
		switch t.Type {
		case "google_search":
			sp.Search = true
		case "url_context": // no page is opened here; the search answers with what it read
		case "function":
			sp.Functions = append(sp.Functions, t.function)
		}
	}
	return sp, nil
}

func refuse(w http.ResponseWriter, code int, why string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": why}})
}

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	var q request
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRequest)).Decode(&q); err != nil {
		refuse(w, http.StatusBadRequest, "unreadable request")
		return
	}
	if err := q.sandbox(s.env); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errNoSandbox) {
			code = http.StatusNotFound
		}
		refuse(w, code, err.Error())
		return
	}
	text, results, err := s.input(q)
	if err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	if q.Previous != "" {
		s.goOn(w, r, q, results)
		return
	}
	sp, err := s.spec(q)
	switch {
	case err != nil:
		refuse(w, http.StatusBadRequest, err.Error())
		return
	case strings.TrimSpace(text) == "" || len(results) > 0:
		refuse(w, http.StatusBadRequest, "a new turn needs a prompt")
		return
	}
	began := time.Now()
	s.mu.Lock()
	left := s.busy
	// A process that still waits for results its caller never sent is the one of
	// a request that was given up: the core runs one request of a spot at a time.
	running := left != nil && !left.waiting()
	if !running {
		s.busy = nil
	}
	s.mu.Unlock()
	if running {
		refuse(w, http.StatusConflict, "a turn is running")
		return
	}
	left.close()
	p, waited, err := s.take(sp)
	if err != nil {
		s.o.Log.Error("the engine did not start", "err", err)
		refuse(w, http.StatusInternalServerError, "the agent did not start")
		return
	}
	s.mu.Lock()
	closed := s.closed
	if !closed {
		s.busy = p
	}
	s.mu.Unlock()
	if closed {
		p.close()
		refuse(w, http.StatusServiceUnavailable, "the spot is stopping")
		return
	}
	p.budget = q.Config.Budget
	_, p.trace = s.o.Trace.StartTurn(context.Background(), "request", "")
	t := s.begin(p)
	if err := p.zeroSay(text); err != nil {
		p.fail("the agent ended before it was asked")
	}
	s.o.Log.Info("turn", "id", t.id, "waited_for_it", waited, "ready_after", time.Since(began).Round(time.Millisecond).String())
	s.answer(w, r, t)
}

// goOn gives the results of functions to the engine that waits for them.
func (s *Server) goOn(w http.ResponseWriter, r *http.Request, q request, results map[string]string) {
	s.mu.Lock()
	prev := s.turns[q.Previous]
	s.mu.Unlock()
	if prev == nil || !prev.p.waiting() || !prev.p.alive() {
		refuse(w, http.StatusNotFound, "no such interaction, or it waits for nothing")
		return
	}
	if err := prev.p.check(results); err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	t := s.begin(prev.p)
	if q.Config.Budget > 0 {
		// The caller counts what each interaction used and sends what is left.
		prev.p.renew(q.Config.Budget)
	}
	prev.p.give(results)
	s.answer(w, r, t)
}

// begin books a turn of p and follows it to its end.
func (s *Server) begin(p *engine) *turn {
	t := &turn{id: "turn-" + newID(), p: p, done: make(chan struct{}), status: statusRunning}
	p.on(t)
	s.mu.Lock()
	s.turns[t.id] = t
	s.order = append(s.order, t.id)
	if len(s.order) > keptTurns {
		delete(s.turns, s.order[0])
		s.order = s.order[1:]
	}
	s.mu.Unlock()
	s.after.Add(1)
	go func() {
		defer s.after.Done()
		<-t.done
		if t.status == statusAction {
			return
		}
		// The request is over, and with it its engine.
		s.mu.Lock()
		if s.busy == p {
			s.busy = nil
		}
		s.mu.Unlock()
		var failed error
		if t.status == statusFailed {
			failed = errors.New("the turn failed")
		}
		p.trace.End("", failed)
		s.o.Log.Info("request ended", "status", t.status, "why", t.why, "input", p.total().Input, "cached", p.total().Cached, "output", p.total().Output)
		p.close()
		s.warm(p.spec)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.o.Trace.Flush(ctx) // the platform may suspend the process soon
	}()
	return t
}

func (s *Server) entry(id string) *turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turns[id]
}

func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	t := s.entry(r.PathValue("id"))
	if t == nil {
		refuse(w, http.StatusNotFound, "no such interaction")
		return
	}
	s.answer(w, r, t)
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	t := s.entry(r.PathValue("id"))
	if t == nil {
		refuse(w, http.StatusNotFound, "no such interaction")
		return
	}
	t.end(statusCancelled, "")
	t.p.close()
	s.answer(w, r, t)
}

// end settles a turn once.
func (t *turn) end(status, why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status != statusRunning {
		return
	}
	t.status, t.why, t.use = status, why, t.p.spent()
	close(t.done)
}

func (t *turn) add(s ...step) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status == statusRunning {
		t.steps = append(t.steps, s...)
	}
}

// answer tells a turn's state: at its end, or as it is once pollWait is over, so
// a caller learns of the end at once and holds no request open for long.
func (s *Server) answer(w http.ResponseWriter, r *http.Request, t *turn) {
	timer := time.NewTimer(pollWait)
	defer timer.Stop()
	select {
	case <-t.done:
	case <-timer.C:
	case <-r.Context().Done():
		return
	}
	t.mu.Lock()
	out := map[string]any{"id": t.id, "status": t.status, "environment_id": s.env, "runner": s.runner(), "usage": t.use, "steps": append([]step{}, t.steps...)}
	if t.why != "" {
		out["error"] = map[string]string{"message": t.why}
	}
	t.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// modelUsage is a model request's cost on a span.
func modelUsage(u usage) llm.Usage {
	return llm.Usage{Input: u.Input - u.Cached, CacheRead: u.Cached, Output: u.Output}
}
