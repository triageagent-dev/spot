package personal

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary stands in for zerostack when it is started as one.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == BridgeArg {
		_ = Bridge(os.Args[2], os.Stdin, os.Stdout)
		return
	}
	if slices.Contains(os.Args, "--acp") {
		fakeEngine()
		return
	}
	if slices.Contains(os.Args, "--version") {
		fmt.Println("zerostack 9.9.9")
		return
	}
	os.Exit(m.Run())
}

func fakeEngine() {
	home := os.Getenv("HOME")
	conf, _ := os.ReadFile(filepath.Join(home, ".config/zerostack/config.toml"))
	_, base, _ := strings.Cut(string(conf), `base_url = "`)
	base, _, _ = strings.Cut(base, `"`)
	// It must run under its rules, and never with all of them off.
	if !slices.Contains(os.Args, "--yolo") || !slices.Contains(os.Args, "--tools") || slices.Contains(os.Args, "--dangerously-skip-permissions") {
		os.Exit(9)
	}
	say := func(v map[string]any) {
		v["jsonrpc"] = "2.0"
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}
	update := func(u map[string]any) {
		say(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "s", "update": u}})
	}
	tool := func(id, title, out string, in any) {
		update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": title, "rawInput": in})
		update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "completed", "content": []any{map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": out}}}})
	}
	var id json.RawMessage
	result := func(why, text string) {
		update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
		say(map[string]any{"id": id, "result": map[string]string{"stopReason": why}})
	}
	post := func(path, body string) (int, string) {
		resp, err := http.Post(base+path, "application/json", strings.NewReader(body))
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	call := func(name string) string {
		_, b := post("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":{"query":"q"}}}`)
		var r struct {
			Result struct{ Content []struct{ Text string } }
		}
		if json.Unmarshal([]byte(b), &r) != nil || len(r.Result.Content) == 0 {
			return "broken: " + b
		}
		return r.Result.Content[0].Text
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		var q struct {
			ID     json.RawMessage
			Method string
			Params struct{ Prompt []struct{ Text string } }
		}
		_ = json.Unmarshal(in.Bytes(), &q)
		id = q.ID
		switch q.Method {
		case "initialize":
			say(map[string]any{"id": id, "result": map[string]any{}})
			continue
		case "session/new":
			say(map[string]any{"id": id, "result": map[string]string{"sessionId": "s"}})
			continue
		}
		text := q.Params.Prompt[0].Text
		switch strings.Fields(text + " .")[0] {
		case "who":
			_, has := post("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
			result("end_turn", fmt.Sprintf("%d|%s|%s|%s|%s", os.Getpid(), home, conf, has, strings.Join(os.Environ(), " ")))
		case "call":
			var wg sync.WaitGroup
			var a, b string
			wg.Add(2)
			go func() { defer wg.Done(); a = call("recall") }()
			go func() { defer wg.Done(); b = call("remember") }()
			wg.Wait()
			result("end_turn", a+"+"+b+"+"+call("recall"))
		case "tool":
			tool("1", "bash", "a.txt", map[string]string{"command": "ls"})
			tool("2", "mcp__core__recall", "x", map[string]string{})
			result("end_turn", text)
		case "model":
			var codes []string
			for range 3 {
				c, _ := post("/v1beta/models/m-1:streamGenerateContent?alt=sse", `{"contents":[]}`)
				codes = append(codes, fmt.Sprint(c))
			}
			other, _ := post("/v1beta/other", "{}")
			dear, _ := post("/v1beta/models/m-2:generateContent", "{}")
			result("end_turn", strings.Join(codes, ",")+" other "+fmt.Sprint(other, " ", dear))
		case "die":
			os.Exit(3)
		case "hang":
			_ = exec.Command("bash", "-c", "(sleep 1.5; touch late) & touch started; wait").Run()
		default:
			result("refusal", "[error: what?]")
		}
	}
}

func start(t *testing.T, dir string, model http.HandlerFunc) (*Server, string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if model == nil {
		model = func(http.ResponseWriter, *http.Request) {}
	}
	gw := httptest.NewServer(model)
	t.Cleanup(gw.Close)
	s, err := New(Options{Zerostack: self, Dir: dir, CAFile: "/ca.pem", Models: []string{"m-1"}, Gateway: gw.URL, Project: "proj", Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return s, srv.URL + "/interactions"
}

type reply struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Env    string `json:"environment_id"`
	Usage  usage  `json:"usage"`
	Runner runner `json:"runner"`
	Steps  []step `json:"steps"`
	Error  struct{ Message string }
}

func (r reply) text() string {
	for _, s := range slices.Backward(r.Steps) {
		if s.Type == "model_output" {
			return s.Content[0].Text
		}
	}
	return ""
}

var tools = []map[string]any{{"type": "code_execution"}, {"type": "google_search"}, {"type": "url_context"},
	{"type": "function", "name": "recall", "description": "Search your notes.", "parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}},
	{"type": "function", "name": "remember", "description": "Keep a note.", "parameters": map[string]any{"type": "object"}}}

func post(t *testing.T, url string, body map[string]any) (int, reply) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var a reply
	_ = json.NewDecoder(resp.Body).Decode(&a)
	return resp.StatusCode, a
}

func ask(prompt string) map[string]any {
	return map[string]any{"input": prompt, "system_instruction": "Be kind.", "tools": tools, "environment": "remote"}
}

// waits until an engine waits for the next request.
func ahead(t *testing.T, s *Server) *engine {
	t.Helper()
	for range 500 {
		s.mu.Lock()
		p := s.ahead
		s.mu.Unlock()
		if p != nil {
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no engine waits")
	return nil
}

// Every request has an engine of its own, which was started ahead when the request
// is of the kind before it; what the last one held is gone.
func TestEachRequestHasItsOwnEngineStartedAhead(t *testing.T) {
	t.Setenv("SPOT_SECRET", "s3cret")
	dir := t.TempDir()
	s, url := start(t, dir, nil)
	code, a := post(t, url, ask("who"))
	if code != 200 || a.Status != statusDone || !strings.HasPrefix(a.Env, "box-") {
		t.Fatalf("%d %+v", code, a)
	}
	f := strings.SplitN(a.text(), "|", 5)
	for _, want := range []string{`model = "m-1"`, "no_context_files = true", "enable-exa-mcp = false", "tool_timeout_secs = 600"} {
		if !strings.Contains(f[2], want) {
			t.Errorf("the configuration lacks %q:\n%s", want, f[2])
		}
	}
	for _, want := range []string{`"recall"`, `"remember"`, `"search_web"`, `"view_file"`} {
		if !strings.Contains(f[3], want) {
			t.Errorf("no function %s: %s", want, f[3])
		}
	}
	if strings.Contains(f[4], "s3cret") || !strings.Contains(f[4], "SSL_CERT_FILE=/ca.pem") {
		t.Errorf("env = %s", f[4])
	}
	next := ahead(t, s)
	if _, err := os.Stat(f[1]); !os.IsNotExist(err) {
		t.Errorf("the conversation of an ended request is still there: %v", err)
	}
	_, b := post(t, url, ask("who"))
	if g := strings.SplitN(b.text(), "|", 5); g[0] != fmt.Sprint(next.cmd.Process.Pid) || g[0] == f[0] {
		t.Errorf("process %s answered, want the one that waited (%d), not the first (%s)", g[0], next.cmd.Process.Pid, f[0])
	}
	// Without the web the model has none, and that is another kind of engine.
	waited := ahead(t, s)
	q := ask("who")
	q["tools"] = []map[string]any{{"type": "code_execution"}}
	_, c := post(t, url, q)
	if strings.Contains(c.text(), "search_web") || strings.HasPrefix(c.text(), fmt.Sprint(waited.cmd.Process.Pid)+"|") {
		t.Errorf("a request without the web: %s", c.text())
	}
	if waited.alive() {
		t.Error("the engine of the other kind was left running")
	}
}

// After a cold start an engine like the last one waits at once, in the same sandbox.
func TestAColdStartWaitsWithTheLastKind(t *testing.T) {
	dir := t.TempDir()
	one, url := start(t, dir, nil)
	_, a := post(t, url, ask("who"))
	one.Close()
	two, url := start(t, dir, nil)
	pid := ahead(t, two).cmd.Process.Pid
	q := ask("who")
	q["environment"] = a.Env
	code, b := post(t, url, q)
	if code != 200 || b.Env != a.Env || !strings.HasPrefix(b.text(), fmt.Sprint(pid)+"|") {
		t.Errorf("%d %+v", code, b)
	}
}

// A function the engine asks for ends the turn; the caller's results go back to the engine
// that waits, and a later call ends the next turn.
func TestFunctionsAreTheCallers(t *testing.T) {
	_, url := start(t, t.TempDir(), nil)
	_, a := post(t, url, ask("call"))
	answer := func(r reply, prefix string) map[string]any {
		var in []map[string]any
		for _, s := range r.Steps {
			if s.Type == "function_call" {
				in = append(in, map[string]any{"type": "function_result", "call_id": s.ID, "name": s.Name, "result": prefix + s.Name + string(s.Arguments)})
			}
		}
		return map[string]any{"previous_interaction_id": r.ID, "input": in}
	}
	if a.Status != statusAction || len(a.Steps) != 2 {
		t.Fatalf("%+v", a)
	}
	bad := map[string]any{"previous_interaction_id": a.ID, "input": []map[string]any{{"type": "function_result", "call_id": "x", "result": "y"}}}
	if code, _ := post(t, url, bad); code != 400 {
		t.Errorf("a result nobody asked for: %d", code)
	}
	_, b := post(t, url, answer(a, "1:"))
	if b.Status != statusAction || len(b.Steps) != 1 {
		t.Fatalf("%+v", b)
	}
	if code, _ := post(t, url, answer(a, "1:")); code != 400 && code != 404 {
		t.Errorf("the first results again: %d", code)
	}
	_, c := post(t, url, answer(b, "2:"))
	if want := `1:recall{"query":"q"}+1:remember{"query":"q"}+2:recall{"query":"q"}`; c.Status != statusDone || c.text() != want {
		t.Errorf("%+v, want %s", c, want)
	}
	if code, _ := post(t, url, answer(b, "2:")); code != 404 {
		t.Errorf("a turn that is over went on: %d", code)
	}
}

// Model requests go to Vertex AI's path behind the gateway, their cost is
// counted, and at the budget the request ends.
func TestTheModelIsReachedThroughTheGatewayWithinTheBudget(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	provider := "somebody"
	gw := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.String()+" "+r.Header.Get("Authorization")+r.Header.Get("x-goog-api-key"))
		mu.Unlock()
		w.Header().Set("X-Model-Provider", provider)
		_, _ = io.WriteString(w, `data: {"usageMetadata":{"promptTokenCount":1}}`+"\n\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, `data: {"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,"candidatesTokenCount":5,"thoughtsTokenCount":2}}`+"\n\n")
	}
	_, url := start(t, t.TempDir(), gw)
	_, a := post(t, url, ask("model"))
	if want := (runner{Version: "zerostack 9.9.9", Provider: "somebody"}); a.Runner != want {
		t.Errorf("runner = %+v, want %+v", a.Runner, want)
	}
	if a.Status != statusDone || a.text() != "200,200,200 other 404 403" {
		t.Fatalf("%+v", a)
	}
	if want := (usage{Total: 321, Input: 300, Cached: 120, Output: 21}); a.Usage != want {
		t.Errorf("usage = %+v, want %+v", a.Usage, want)
	}
	if want := "/v1beta1/projects/proj/locations/global/publishers/google/models/m-1:streamGenerateContent?alt=sse Bearer replaced-by-egress"; seen[0] != want {
		t.Errorf("asked %q, want %q", seen[0], want)
	}
	provider = "" // a gateway that does not say is not guessed for
	q := ask("model")
	q["agent_config"] = map[string]any{"max_total_tokens": 100}
	_, b := post(t, url, q)
	if b.Runner.Provider != "" {
		t.Errorf("the provider %q was made up", b.Runner.Provider)
	}
	if b.Status != statusFailed || !strings.Contains(b.Error.Message, "tokens") || b.Usage.paid() != 134 {
		t.Errorf("%+v", b)
	}
}

// What the engine did itself is told; the caller's functions are not told twice.
func TestStepsAndAttachments(t *testing.T) {
	dir := t.TempDir()
	_, url := start(t, dir, nil)
	q := ask("")
	q["input"] = []map[string]any{{"type": "text", "text": "tool"}, {"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("PNG"))}}
	_, a := post(t, url, q)
	var kinds []string
	for _, s := range a.Steps {
		kinds = append(kinds, s.Type)
	}
	if strings.Join(kinds, ",") != "code_execution_call,code_execution_result,model_output" || a.Steps[1].Result != "a.txt" {
		t.Errorf("%+v", a)
	}
	in, _ := filepath.Glob(filepath.Join(dir, "inbox", "*.png"))
	if len(in) != 1 || !strings.Contains(a.text(), in[0]) {
		t.Errorf("attachments %v, prompt %q", in, a.text())
	}
}

func TestFailuresAreTold(t *testing.T) {
	s, url := start(t, t.TempDir(), nil)
	if _, a := post(t, url, ask("die")); a.Status != statusFailed || a.Error.Message == "" {
		t.Errorf("an engine that ends: %+v", a)
	}
	ahead(t, s)
	if _, a := post(t, url, ask("nonsense")); a.Status != statusFailed || a.Error.Message != "what?" {
		t.Errorf("an engine that fails: %+v", a)
	}
	for what, c := range map[string]struct {
		code int
		body map[string]any
	}{
		"another sandbox":    {404, map[string]any{"input": "who", "environment": "box-other"}},
		"rules of a network": {400, map[string]any{"input": "who", "environment": map[string]any{"type": "remote"}}},
		"another model":      {400, map[string]any{"input": "who", "agent_config": map[string]any{"model": "m-2"}}},
		"no prompt":          {400, map[string]any{"input": " "}},
		"an unknown turn":    {404, map[string]any{"input": "who", "previous_interaction_id": "turn-x"}},
	} {
		if code, _ := post(t, url, c.body); code != c.code {
			t.Errorf("%s: %d, want %d", what, code, c.code)
		}
	}
}

// A stop right after an answer also ends the engine that is being started ahead.
func TestAStopLeavesNoEngine(t *testing.T) {
	for range 10 {
		s, url := start(t, t.TempDir(), nil)
		if _, a := post(t, url, ask("tool")); a.Status != statusDone {
			t.Fatalf("%+v", a)
		}
		s.Close()
		s.warm(spec{Model: "m-1"})
		s.mu.Lock()
		left := s.ahead
		s.mu.Unlock()
		if left != nil {
			t.Fatal("an engine still waits after the stop")
		}
	}
}

// A cancel ends the engine with all it started, and the next request has a new one.
func TestACancelEndsTheEngineAndItsCommands(t *testing.T) {
	dir := t.TempDir()
	s, url := start(t, dir, nil)
	done := make(chan reply, 1)
	go func() {
		_, a := post(t, url, ask("hang"))
		done <- a
	}()
	for i := 0; ; i++ {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		if i > 500 {
			t.Fatal("the command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, _ := post(t, url, ask("who")); code != http.StatusConflict {
		t.Errorf("a second request beside the first: %d", code)
	}
	s.mu.Lock()
	id := s.busy.current().id
	s.mu.Unlock()
	if code, a := post(t, url+"/"+id+"/cancel", nil); code != 200 || a.Status != statusCancelled {
		t.Fatalf("%d %+v", code, a)
	}
	if a := <-done; a.Status != statusCancelled {
		t.Errorf("%+v", a)
	}
	ahead(t, s)
	if _, a := post(t, url, ask("who")); a.Status != statusDone {
		t.Errorf("after the cancel: %+v", a)
	}
	time.Sleep(1600 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "late")); err == nil {
		t.Error("what the command started went on after the cancel")
	}
}

// The effort is on every model request, beside what the engine set itself. The
// spot's instructions are on those of the conversation, whatever the engine sent,
// and not on a question this program asks aside.
func TestWhatTheModelIsTold(t *testing.T) {
	p := &engine{s: &Server{o: Options{Effort: "low", Dir: "/w"}}, spec: spec{System: "Be kind."}}
	for _, c := range []struct {
		in, want string
		talk     bool
	}{
		{`{"generationConfig":{"maxOutputTokens":5}}`, `{"generationConfig":{"maxOutputTokens":5,"thinkingConfig":{"thinkingLevel":"LOW"}}}`, false},
		{`{"systemInstruction":{"parts":[{"text":"Search well."}]}}`, `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}},"systemInstruction":{"parts":[{"text":"Search well."}]}}`, false},
		{`{"systemInstruction":{"parts":[{"text":"You are a coder."}]}}`, "Be kind.", true},
		{`{}`, "Be kind.", true},
	} {
		r, n, err := p.instruct(strings.NewReader(c.in), c.talk)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(r)
		if n != int64(len(got)) || !c.talk && string(got) != c.want || c.talk && (!strings.Contains(string(got), c.want) || strings.Contains(string(got), "coder")) {
			t.Errorf("%s became %s, want %s", c.in, got, c.want)
		}
	}
	if _, err := New(Options{Zerostack: "x", Dir: t.TempDir(), Gateway: "x", Project: "x", Models: []string{"m"}, Effort: "lots"}); err == nil {
		t.Error("an effort the model does not know is taken")
	}
}
