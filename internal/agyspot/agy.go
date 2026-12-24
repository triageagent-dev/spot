package agyspot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/triageagent-dev/spot/internal/injected"
	"github.com/triageagent-dev/spot/internal/llm"
	"github.com/triageagent-dev/spot/internal/telemetry"
)

// stateDir holds what this program keeps in the workspace.
const stateDir = ".spot"

const maxStepText = 4000

// spec is what an agy is started with. Two requests with the same one can use
// the same kind of process.
type spec struct {
	Model     string     `json:"model"`
	System    string     `json:"system"`
	Search    bool       `json:"search"`
	Functions []function `json:"functions"`
}

func (s spec) key() string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// agent is the agent file agy runs: the core's words as the system prompt and
// the tools named one by one, so none of agy's own (its browser, its pictures,
// its schedule, agents of its own) is offered.
func (s spec) agent() string {
	tools := []string{"run_command", "command_status", "view_file", "write_to_file", "replace_file_content", "list_dir", "grep_search"}
	if s.Search {
		tools = append(tools, "search_web")
	}
	var b strings.Builder
	b.WriteString("---\nname: spot\ndescription: The person's own assistant.\ntools:\n")
	for _, t := range tools {
		b.WriteString("  - " + t + "\n")
	}
	b.WriteString("excludeDefaultComponents: true\nmainAgent: true\nsubagent: false\ncommandExecutionPolicy: eager\n---\n# System Prompt\n")
	b.WriteString(s.System + "\n")
	return b.String()
}

// servers is agy's MCP configuration: the caller's functions, each offered to
// the model from the start and not looked up first.
func (s spec) servers(url string) string {
	tools := map[string]any{}
	for _, f := range s.Functions {
		tools[f.Name] = map[string]bool{"eager": true}
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{mcpServer: map[string]any{"serverUrl": url, "timeoutSeconds": 600, "tools": tools}}})
	return string(b)
}

// mcpServer is the name of the server of the caller's functions.
const mcpServer = "core"

// agy is one running process and what it reaches: the model through this
// program, and the caller's functions as an MCP server.
type agy struct {
	s     *Server
	spec  spec
	home  string
	cmd   *exec.Cmd
	in    io.WriteCloser
	web   *http.Server
	gone  chan struct{}
	once  sync.Once
	trace *telemetry.Turn
	addr  string // where this program answers it
	write sync.Mutex

	budget int64

	mu    sync.Mutex
	turn  *turn
	calls map[string]*call // waiting for the caller, by id
	timer *time.Timer
	// Of zerostack alone: its session, and ready closed when that is open.
	session string
	ready   chan struct{}
	use     usage
	told    usage // what the turns before this one were told of
	base    usage // where the budget began
}

type call struct {
	step   step
	result chan string
}

// agySettings are the rules agy runs under. What works in the sandbox is allowed;
// what is not named (a page it opens itself, a browser, a tool a later version
// brings) would have to be asked for, and with nobody at a screen agy refuses it.
// They are the second wall: where a command may connect to is the sandbox's own
// network rules, which hold whatever runs in it.
const agySettings = `{"modelProvider":"gemini","permissions":{"allow":["command(*)","read_file(*)","write_file(*)","mcp(` + mcpServer + `/*)"],"deny":["read_url(*)","execute_url(*)"]}}`

// launch starts an agy that waits for a prompt.
func (s *Server) launch(sp spec) (*agy, error) {
	home, err := os.MkdirTemp("", "agy-")
	if err != nil {
		return nil, err
	}
	p := &agy{s: s, spec: sp, home: home, gone: make(chan struct{}), ready: make(chan struct{}), calls: map[string]*call{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(home)
		return nil, err
	}
	base := "http://" + ln.Addr().String()
	p.addr = base
	mux := http.NewServeMux()
	mux.HandleFunc("/", p.model)
	mux.Handle("/mcp", p.functions())
	p.web = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = p.web.Serve(ln) }()

	shell := filepath.Join(s.o.Dir, ".home")
	files := map[string]string{
		".gemini/antigravity-cli/settings.json": agySettings,
		".gemini/config/agents/spot.md":         sp.agent(),
		// agy's own home holds the conversation and goes with it. The home of a
		// command is in the workspace, so what it installs stays.
		"env.sh":   "export HOME='" + shell + "'\n",
		".bashrc":  ". '" + home + "/env.sh'\n",
		".profile": ". '" + home + "/env.sh'\n",
	}
	if s.o.Zerostack != "" {
		self, err := os.Executable()
		if err != nil {
			p.close()
			return nil, err
		}
		files[".config/zerostack/config.toml"] = p.zeroConfig(base, self)
	}
	if len(sp.Functions) > 0 {
		files[".gemini/config/mcp_config.json"] = sp.servers(base + "/mcp")
	}
	for name, text := range files {
		f := filepath.Join(home, name)
		if err = os.MkdirAll(filepath.Dir(f), 0o700); err == nil {
			err = os.WriteFile(f, []byte(text), 0o600)
		}
		if err != nil {
			p.close()
			return nil, err
		}
	}
	if err := os.MkdirAll(shell, 0o755); err != nil {
		p.close()
		return nil, err
	}
	args := []string{"--no-server", "--agent", "spot", "--model", sp.Model, "--input-format", "stream-json", "--output-format", "stream-json"}
	if s.o.Effort != "" {
		args = append(args, "--effort", s.o.Effort)
	}
	bin := s.o.Agy
	if s.o.Zerostack != "" {
		bin, args = s.o.Zerostack, zeroArgs()
		if err := s.zeroForget(); err != nil {
			p.close()
			return nil, err
		}
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir, cmd.Env = s.o.Dir, environ(home, shell, base, s.o.CAFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	var errs tail
	cmd.Stderr = &errs
	out, err := cmd.StdoutPipe()
	if err == nil {
		p.in, err = cmd.StdinPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		p.close()
		return nil, err
	}
	p.mu.Lock()
	p.cmd = cmd
	p.mu.Unlock()
	go func() {
		p.follow(out)
		err := cmd.Wait()
		close(p.gone)
		if p.fail("the agent ended before it answered") {
			s.o.Log.Error("agy ended in a turn", "err", err, "stderr", errs.String())
		}
	}()
	return p, nil
}

// environ is all the environment agy and its commands get.
func environ(home, shell, base, ca string) []string {
	env := []string{
		"HOME=" + home, "BASH_ENV=" + home + "/env.sh", "SHELL=/bin/bash", "LANG=C.UTF-8", "TERM=dumb", "PAGER=cat", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0",
		"PIP_BREAK_SYSTEM_PACKAGES=1", "PIP_USER=1", "PIP_DISABLE_PIP_VERSION_CHECK=1", "NPM_CONFIG_PREFIX=" + shell + "/.npm-global",
		"PATH=" + shell + "/.local/bin:" + shell + "/.npm-global/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		// agy asks for a key; the credential is put on behind this program.
		"GOOGLE_GEMINI_BASE_URL=" + base, "GEMINI_API_KEY=" + injected.Token,
	}
	if ca != "" {
		for _, k := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "PIP_CERT", "GIT_SSL_CAINFO", "NODE_EXTRA_CA_CERTS"} {
			env = append(env, k+"="+ca)
		}
	}
	return env
}

// tail keeps the end of what is written to it, for the log.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - 2000; over > 0 {
		t.b = append([]byte(nil), t.b[over:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

func (p *agy) alive() bool {
	select {
	case <-p.gone:
		return false
	default:
		return true
	}
}

// close ends the process with all it started, and forgets the conversation.
func (p *agy) close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.mu.Lock()
		cmd := p.cmd
		p.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-p.gone
		}
		_ = p.web.Close()
		_ = os.RemoveAll(p.home)
	})
}

func (p *agy) say(text string) error {
	if p.s.o.Zerostack != "" {
		return p.zeroSay(text)
	}
	b, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": text}})
	if err != nil {
		return err
	}
	_, err = p.in.Write(append(b, '\n'))
	return err
}

func (p *agy) on(t *turn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turn, p.told = t, p.use
}

func (p *agy) current() *turn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.turn
}

// fail ends the turn that runs, if one does, and says whether it did.
func (p *agy) fail(why string) bool {
	t := p.current()
	if t == nil {
		return false
	}
	select {
	case <-t.done:
		return false
	default:
	}
	t.end(statusFailed, why)
	return true
}

func (p *agy) total() usage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.use
}

// spent is what the current turn used.
func (p *agy) spent() usage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.use.minus(p.told)
}

func (p *agy) renew(budget int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.budget, p.base = budget, p.use
}

// event is one line agy writes.
type event struct {
	Event string `json:"event"`
	Step  struct {
		State string `json:"state"`
		Tool  string `json:"tool_name"`
		Info  struct {
			Parameters json.RawMessage `json:"parameters"`
			Output     json.RawMessage `json:"output"`
			Error      json.RawMessage `json:"error"`
		} `json:"tool_info"`
	} `json:"step_update"`
	Result struct {
		Status   string `json:"status"`
		Response string `json:"response"`
		Error    string `json:"error"`
	} `json:"result"`
}

// follow reads agy's events until it ends.
func (p *agy) follow(out io.Reader) {
	if p.s.o.Zerostack != "" {
		p.zeroFollow(out)
		return
	}
	r := bufio.NewReaderSize(out, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		var e event
		if t := p.current(); t != nil && len(line) > 0 && json.Unmarshal(line, &e) == nil {
			switch {
			case e.Event == "result" && e.Result.Status == "SUCCESS":
				t.add(step{Type: "model_output", Content: []textPart{{Type: "text", Text: strings.TrimSpace(e.Result.Response)}}})
				t.end(statusDone, "")
			case e.Event == "result":
				t.end(statusFailed, clip(e.Result.Error, 300))
			case e.Event == "step_update" && e.Step.State == "DONE" && e.Step.Tool != "" && !p.isFunction(e.Step.Tool):
				p.did(t, e)
			}
		}
		if err != nil {
			return
		}
	}
}

// isFunction says whether a tool of agy's is one of the caller's functions, which
// the caller books itself.
func (p *agy) isFunction(tool string) bool {
	if tool == "call_mcp_tool" {
		return true
	}
	for _, f := range p.spec.Functions {
		if tool == f.Name || strings.HasSuffix(tool, mcpServer+"_"+f.Name) {
			return true
		}
	}
	return false
}

// did books a tool agy ran itself.
func (p *agy) did(t *turn, e event) {
	bad := len(e.Step.Info.Error) > 0 && string(e.Step.Info.Error) != "null"
	p.trace.Tool(e.Step.Tool, "", nil).End("", bad)
	if e.Step.Tool != "run_command" {
		t.add(step{Type: e.Step.Tool + "_call", Arguments: e.Step.Info.Parameters})
		return
	}
	var in struct{ CommandLine string }
	_ = json.Unmarshal(e.Step.Info.Parameters, &in)
	args, _ := json.Marshal(map[string]string{"language": "bash", "code": clip(in.CommandLine, maxStepText)})
	var text string
	if json.Unmarshal(e.Step.Info.Output, &text) != nil {
		text = string(e.Step.Info.Output)
	}
	t.add(step{Type: "code_execution_call", Arguments: args}, step{Type: "code_execution_result", Result: clip(text, maxStepText), IsError: bad})
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// functions is the MCP server of the caller's functions. A call ends the turn
// with requires_action and waits for the result the next one brings.
func (p *agy) functions() http.Handler {
	m := server.NewMCPServer(mcpServer, "1", server.WithToolCapabilities(false))
	for _, f := range p.spec.Functions {
		schema := f.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		m.AddTool(mcp.NewToolWithRawSchema(f.Name, f.Description, schema), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args, err := json.Marshal(req.GetArguments())
			if err != nil || string(args) == "null" {
				args = []byte("{}")
			}
			text, err := p.ask(ctx, f.Name, args)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(text), nil
		})
	}
	if p.s.o.Zerostack != "" {
		p.zeroTools(m)
	}
	return server.NewStreamableHTTPServer(m, server.WithStateLess(true))
}

func (p *agy) ask(ctx context.Context, name string, args json.RawMessage) (string, error) {
	c := &call{step: step{ID: "call-" + newID(), Type: "function_call", Name: name, Arguments: args}, result: make(chan string, 1)}
	p.mu.Lock()
	if p.turn == nil {
		p.mu.Unlock()
		return "", errors.New("no request runs")
	}
	p.calls[c.step.ID] = c
	if p.timer == nil {
		p.timer = time.AfterFunc(gather, p.handOver)
	}
	p.mu.Unlock()
	select {
	case text := <-c.result:
		return text, nil
	case <-ctx.Done():
	case <-p.gone:
	}
	p.mu.Lock()
	delete(p.calls, c.step.ID)
	p.mu.Unlock()
	return "", errors.New("the call was given up")
}

// handOver ends the turn with the calls that wait. A call made while the caller
// works on earlier ones comes with the turn after it (see give).
func (p *agy) handOver() {
	p.mu.Lock()
	p.timer = nil
	t := p.turn
	var steps []step
	for _, c := range p.calls {
		steps = append(steps, c.step)
	}
	p.mu.Unlock()
	if len(steps) > 0 {
		t.add(steps...)
		t.end(statusAction, "")
	}
}

// waiting says whether agy waits for results of the caller.
func (p *agy) waiting() bool {
	t := p.current()
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status == statusAction
}

func (p *agy) check(results map[string]string) error {
	if len(results) == 0 {
		return errors.New("the interaction waits for the results of its functions")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range results {
		if p.calls[id] == nil {
			return fmt.Errorf("no call %q waits for a result", id)
		}
	}
	return nil
}

func (p *agy) give(results map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, text := range results {
		if c := p.calls[id]; c != nil {
			c.result <- text
			delete(p.calls, id)
		}
	}
	if len(p.calls) > 0 && p.timer == nil {
		p.timer = time.AfterFunc(gather, p.handOver)
	}
}

// modelPath is a model request as agy makes it.
var modelPath = regexp.MustCompile(`^/v1(?:beta|alpha)?/models/([A-Za-z0-9.-]+):(generateContent|streamGenerateContent|countTokens)$`)

// model passes a model request on to Vertex AI through the gateway, counts what
// it cost and holds the request to its budget. What else agy asks for on this
// address (news, counters) has no answer.
func (p *agy) model(w http.ResponseWriter, r *http.Request) {
	m := modelPath.FindStringSubmatch(r.URL.Path)
	if m == nil || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if p.current() == nil {
		// Nothing was asked yet, so nothing is spent.
		refuse(w, http.StatusServiceUnavailable, "no request runs")
		return
	}
	p.mu.Lock()
	over := p.budget > 0 && p.use.minus(p.base).paid() >= p.budget
	p.mu.Unlock()
	if over {
		p.fail("it used up the tokens one request may use")
		refuse(w, http.StatusForbidden, "the request's budget is used up")
		return
	}
	u := strings.TrimRight(p.s.o.Gateway, "/") + "/v1beta1/projects/" + p.s.o.Project + "/locations/" + p.s.o.Region + "/publishers/google/models/" + m[1] + ":" + m[2]
	if r.URL.Query().Get("alt") == "sse" {
		u += "?alt=sse"
	}
	body, size := io.Reader(r.Body), r.ContentLength
	if p.s.o.Zerostack != "" {
		var err error
		if body, size, err = p.instruct(r.Body); err != nil {
			refuse(w, http.StatusBadRequest, "unreadable request")
			return
		}
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u, body)
	if err != nil {
		refuse(w, http.StatusBadGateway, "the model cannot be reached")
		return
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/json")
	// The egress puts the actor's own token in the placeholder's place.
	req.Header.Set("Authorization", "Bearer "+injected.Token)
	span := p.trace.Chat(m[1], llm.Request{})
	resp, err := p.s.client.Do(req)
	if err != nil {
		span.End(llm.Response{}, errors.New("the model did not answer"))
		p.s.o.Log.Warn("model", "model", m[1], "err", err)
		refuse(w, http.StatusBadGateway, "the model cannot be reached")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	var c counter
	buf := make([]byte, 32<<10)
	fl, _ := w.(http.Flusher)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			c.write(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	use := c.usage()
	p.mu.Lock()
	p.use.Input += use.Input
	p.use.Cached += use.Cached
	p.use.Output += use.Output
	p.use.Total += use.Total
	p.mu.Unlock()
	var failed error
	if resp.StatusCode/100 != 2 {
		failed = fmt.Errorf("status %d", resp.StatusCode)
		p.s.o.Log.Warn("model", "model", m[1], "status", resp.StatusCode, "says", clip(string(c.b), 300))
	}
	span.End(llm.Response{Model: m[1], StopReason: llm.StopEndTurn, Usage: modelUsage(use)}, failed)
}

// counter reads the cost out of an answer as it passes: the last usageMetadata
// of a stream is the whole request's.
type counter struct{ b []byte }

const usageKey = `"usageMetadata"`

func (c *counter) write(p []byte) {
	c.b = append(c.b, p...)
	// The start of the last one stays, and else the end: one may begin there.
	if i := bytes.LastIndex(c.b, []byte(usageKey)); i > 0 {
		c.b = append([]byte(nil), c.b[i:]...)
	} else if i < 0 && len(c.b) > 64<<10 {
		c.b = append([]byte(nil), c.b[len(c.b)-len(usageKey):]...)
	}
}

func (c *counter) usage() usage {
	i := bytes.LastIndex(c.b, []byte(usageKey))
	if i < 0 {
		return usage{}
	}
	rest := c.b[i+len(usageKey):]
	j := bytes.IndexByte(rest, '{')
	if j < 0 {
		return usage{}
	}
	var raw struct {
		Prompt   int64 `json:"promptTokenCount"`
		Cached   int64 `json:"cachedContentTokenCount"`
		Out      int64 `json:"candidatesTokenCount"`
		Thoughts int64 `json:"thoughtsTokenCount"`
		Tool     int64 `json:"toolUsePromptTokenCount"`
	}
	if json.NewDecoder(bytes.NewReader(rest[j:])).Decode(&raw) != nil {
		return usage{}
	}
	in, out := raw.Prompt+raw.Tool, raw.Out+raw.Thoughts
	return usage{Input: in, Cached: raw.Cached, Output: out, Total: in + out}
}
