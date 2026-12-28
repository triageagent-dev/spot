package personal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/triageagent-dev/spot/internal/gatewaytools"
)

// zerostack (github.com/gi-dellav/zerostack, GPL-3.0) is the engine, a program of
// its own. It is driven over the Agent Client Protocol: JSON-RPC, a
// message a line, on its standard input and output. Three things it lacks for a
// spot are done here: the system prompt is put in place of its own on the way to
// the model, and searching the web and looking at a picture are functions.

const (
	searchTool = "search_web"
	viewTool   = "view_file"
	maxView    = 15 << 20
	// zeroStart is how long it may take to be ready for a prompt.
	zeroStart = 30 * time.Second
)

// zeroConfig is its configuration. Strings of JSON are strings of TOML too.
func (p *engine) zeroConfig(base, self string) string {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	var b strings.Builder
	fmt.Fprintf(&b, "provider = \"gateway\"\nmodel = %s\n", q(p.spec.Model))
	if p.s.o.Effort != "" {
		fmt.Fprintf(&b, "reasoning = %s\n", q(p.s.o.Effort))
	}
	b.WriteString("no_context_files = true\nenable-exa-mcp = false\nenable-context7-mcp = false\nenable-grepapp-mcp = false\n")
	fmt.Fprintf(&b, "\n[custom_providers.gateway]\nprovider_type = \"gemini\"\nbase_url = %s\napi_key_env = \"GEMINI_API_KEY\"\n", q(base))
	fmt.Fprintf(&b, "\n[mcp_servers.%s]\ncommand = %s\nargs = [%s, %s]\ntool_timeout_secs = 600\n", mcpServer, q(self), q(BridgeArg), q(base+"/mcp"))
	return b.String()
}

// zeroArgs name the tools one by one, so no other is offered; the functions of
// the MCP server come on top. Nobody is there to be asked, and --yolo asks for
// little: every command runs, but sudo and what destroys
// the system are refused. --accept-all would refuse a plain $(...) too. Where a
// command may connect to is the sandbox's own network rules.
func zeroArgs() []string {
	return []string{"--acp", "--no-session", "--no-hooks", "--yolo", "--tools", "bash,read,write,edit,list_dir,grep,find_files"}
}

// zeroForget removes what zerostack would read from the workspace at its start and
// trust like its own configuration: a command of an earlier request can write it.
func (s *Server) zeroForget() error {
	return os.RemoveAll(filepath.Join(s.o.Dir, ".zerostack"))
}

type rpc struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

const (
	zeroHello  = `1`
	zeroOpen   = `2`
	zeroPrompt = `3`
)

func (p *engine) tell(id, method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": json.RawMessage(raw)})
	if err != nil {
		return err
	}
	p.write.Lock()
	defer p.write.Unlock()
	_, err = p.in.Write(append(b, '\n'))
	return err
}

// zeroSay asks once the session is open.
func (p *engine) zeroSay(text string) error {
	go func() {
		select {
		case <-p.ready:
		case <-p.gone:
			return // told by launch
		case <-time.After(zeroStart):
			p.fail("the agent did not get ready")
			return
		}
		p.mu.Lock()
		id := p.session
		p.mu.Unlock()
		if err := p.tell(zeroPrompt, "session/prompt", map[string]any{"sessionId": id, "prompt": []map[string]string{{"type": "text", "text": text}}}); err != nil {
			p.fail("the agent ended before it was asked")
		}
	}()
	return nil
}

// zeroFollow reads its messages until it ends.
func (p *engine) zeroFollow(out io.Reader) {
	_ = p.tell(zeroHello, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	r := bufio.NewReaderSize(out, 1<<20)
	calls := map[string]zeroCall{}
	var said strings.Builder // since the last tool: what came before was on the way
	for {
		line, err := r.ReadBytes('\n')
		var m rpc
		if len(line) > 0 && json.Unmarshal(line, &m) == nil {
			switch {
			case m.Method == "session/update":
				p.zeroUpdate(m.Params, calls, &said)
			case m.Method != "" && len(m.ID) > 0:
				p.refuseAsk(m)
			case string(m.ID) == zeroHello && m.Error == nil:
				_ = p.tell(zeroOpen, "session/new", map[string]any{"cwd": p.s.o.Dir, "mcpServers": []any{}})
			case string(m.ID) == zeroOpen && m.Error == nil:
				var s struct {
					ID string `json:"sessionId"`
				}
				_ = json.Unmarshal(m.Result, &s)
				p.mu.Lock()
				p.session = s.ID
				p.mu.Unlock()
				close(p.ready)
			case string(m.ID) == zeroPrompt && m.Error == nil:
				p.zeroEnd(m.Result, strings.TrimSpace(said.String()))
			case m.Error != nil:
				p.s.o.Log.Warn("zerostack", "error", clip(m.Error.Message, 300))
				p.fail(clip(m.Error.Message, 300))
			}
		}
		if err != nil {
			return
		}
	}
}

type zeroCall struct {
	title string
	input json.RawMessage
}

func (p *engine) zeroUpdate(raw json.RawMessage, calls map[string]zeroCall, said *strings.Builder) {
	var u struct {
		Update struct {
			Kind    string          `json:"sessionUpdate"`
			Call    string          `json:"toolCallId"`
			Title   string          `json:"title"`
			Input   json.RawMessage `json:"rawInput"`
			Status  string          `json:"status"`
			Content json.RawMessage `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	switch u.Update.Kind {
	case "agent_message_chunk":
		var c struct{ Text string }
		_ = json.Unmarshal(u.Update.Content, &c)
		said.WriteString(c.Text)
	case "tool_call":
		said.Reset()
		calls[u.Update.Call] = zeroCall{u.Update.Title, u.Update.Input}
	case "tool_call_update":
		c, ok := calls[u.Update.Call]
		if !ok || u.Update.Status != "completed" {
			return
		}
		delete(calls, u.Update.Call)
		var parts []struct{ Content struct{ Text string } }
		_ = json.Unmarshal(u.Update.Content, &parts)
		var text strings.Builder
		for _, x := range parts {
			text.WriteString(x.Content.Text)
		}
		p.zeroDid(c, text.String())
	}
}

// zeroDid books a tool that ran, in the words the caller knows.
func (p *engine) zeroDid(c zeroCall, text string) {
	t := p.current()
	name := strings.TrimPrefix(c.title, "mcp__"+mcpServer+"__")
	if t == nil || (name != c.title && name != searchTool && name != viewTool && name != gatewaytools.Find && name != gatewaytools.Call) {
		return // a function of the caller, which books it itself
	}
	bad := name == "bash" && strings.Contains(text, "\nExit code: ")
	p.trace.Tool(name, "", nil).End("", bad)
	if name != "bash" {
		t.add(step{Type: name + "_call", Arguments: c.input})
		return
	}
	var in struct{ Command string }
	_ = json.Unmarshal(c.input, &in)
	args, _ := json.Marshal(map[string]string{"language": "bash", "code": clip(in.Command, maxStepText)})
	t.add(step{Type: "code_execution_call", Arguments: args}, step{Type: "code_execution_result", Result: clip(text, maxStepText), IsError: bad})
}

func (p *engine) zeroEnd(raw json.RawMessage, text string) {
	var r struct {
		Why string `json:"stopReason"`
	}
	_ = json.Unmarshal(raw, &r)
	t := p.current()
	if t == nil {
		return
	}
	if r.Why != "end_turn" || text == "" {
		why := strings.TrimSuffix(strings.TrimPrefix(text, "[error: "), "]")
		if why == "" {
			why = "the agent gave no answer (" + r.Why + ")"
		}
		t.end(statusFailed, clip(why, 300))
		return
	}
	t.add(step{Type: "model_output", Content: []textPart{{Type: "text", Text: text}}})
	t.end(statusDone, "")
}

// refuseAsk answers a question for a person: what is not allowed already is not.
func (p *engine) refuseAsk(m rpc) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}})
	p.write.Lock()
	defer p.write.Unlock()
	_, _ = p.in.Write(append(b, '\n'))
}

// sandboxTools tells the model what the image has: it would reach for Python first.
const sandboxTools = "There is no Python, no Node.js and no package to install. Scripts are JavaScript for QuickJS: `qjs --std file.js`, " +
	"where print writes a line, std.loadFile(name) reads a file, std.open(name, \"w\") writes one and scriptArgs holds the arguments. " +
	"jq is for JSON, and sqlite3 for tables: `.import --csv file.csv t` reads a CSV file, and zipfile('book.xlsx') lists the XML files of an Excel file."

// instruct puts the spot's system prompt in the place of zerostack's own, which
// is a coder's and wants answers of a line or two. talk is false for a question
// this program asks aside, which has instructions of its own.
func (p *engine) instruct(body io.Reader, talk bool) (io.Reader, int64, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxRequest))
	if err != nil {
		return nil, 0, err
	}
	var q map[string]json.RawMessage
	if err := json.Unmarshal(raw, &q); err != nil {
		return nil, 0, err
	}
	if talk {
		q["systemInstruction"], _ = json.Marshal(content("", part{Text: p.spec.System + "\n\nYou work in the directory " + p.s.o.Dir + ". `write` makes a new file, `edit` changes one, after `read`. " + sandboxTools + p.s.known()}))
	}
	if p.s.o.Effort != "" {
		// zerostack has a setting for this and does not pass it on, and without it
		// the model may think for minutes about a small thing.
		conf := map[string]json.RawMessage{}
		if raw, ok := q["generationConfig"]; ok {
			if err := json.Unmarshal(raw, &conf); err != nil {
				return nil, 0, err
			}
		}
		conf["thinkingConfig"], _ = json.Marshal(map[string]string{"thinkingLevel": strings.ToUpper(p.s.o.Effort)})
		q["generationConfig"], _ = json.Marshal(conf)
	}
	out, err := json.Marshal(q)
	return bytes.NewReader(out), int64(len(out)), err
}

type part struct {
	Text   string `json:"text,omitempty"`
	Inline *blob  `json:"inlineData,omitempty"`
}

type blob struct {
	MIME string `json:"mimeType"`
	Data string `json:"data"`
}

func content(role string, parts ...part) map[string]any {
	c := map[string]any{"parts": parts}
	if role != "" {
		c["role"] = role
	}
	return c
}

// searchAsk is what a search is asked beside the question. Without it the model writes
// an essay for another model to read, and names an older version as the latest one
// more often. The day is said, because the model does not know it.
func searchAsk(day time.Time) string {
	return "Search the web, read what you find and answer the question from it. Today is " + day.UTC().Format(time.DateOnly) + ". Prefer the newest and the official source; compare the dates of what you find before you name a latest version. Answer in at most 150 words with the facts, names, numbers and dates, no introduction. Say so when the sources do not answer it."
}

// zeroTools are the functions zerostack gets beside the caller's.
func (p *engine) zeroTools(m *server.MCPServer) {
	p.s.eventTools(m)
	text := func(s string, err error) (*mcp.CallToolResult, error) {
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(s), nil
	}
	if p.services != nil {
		for _, f := range gatewaytools.Functions() {
			m.AddTool(mcp.NewToolWithRawSchema(f.Name, f.Description, f.Schema), func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				raw, err := json.Marshal(r.GetArguments())
				if err != nil {
					return text("", errors.New("the arguments cannot be read"))
				}
				said, failed := p.services.Do(ctx, f.Name, raw)
				if failed {
					return mcp.NewToolResultError(said), nil
				}
				return mcp.NewToolResultText(said), nil
			})
		}
	}
	if p.spec.Search {
		m.AddTool(mcp.NewTool(searchTool, mcp.WithDescription("Searches the web and answers from what it read, with the sources."), mcp.WithString("query", mcp.Required())),
			func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return text(p.askModel(ctx, map[string]any{"systemInstruction": content("", part{Text: searchAsk(time.Now())}), "contents": []any{content("user", part{Text: r.GetString("query", "")})}, "tools": []any{map[string]any{"googleSearch": map[string]any{}}}}))
			})
	}
	m.AddTool(mcp.NewTool(viewTool, mcp.WithDescription("Looks at a picture or a PDF file and answers a question about it."), mcp.WithString("path", mcp.Required()), mcp.WithString("question", mcp.Required())),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name := r.GetString("path", "")
			if !filepath.IsAbs(name) {
				name = filepath.Join(p.s.o.Dir, name)
			}
			kind, _, _ := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))))
			if _, ok := fileTypes[kind]; !ok {
				return text("", errors.New("not a picture or a PDF: use read"))
			}
			if st, err := os.Stat(name); err != nil || st.Size() > maxView {
				return text("", errors.New("no such file, or it is too large"))
			}
			raw, err := os.ReadFile(name)
			if err != nil {
				return text("", errors.New("the file cannot be read"))
			}
			return text(p.askModel(ctx, map[string]any{"contents": []any{content("user", part{Inline: &blob{kind, base64.StdEncoding.EncodeToString(raw)}}, part{Text: r.GetString("question", "Describe it.")})}}))
		})
}

// aside marks a request of askModel.
const aside = "X-Spot-Aside"

// askModel is one question to the model outside the conversation. It goes the way
// of every model request, so it is counted and held to the budget.
func (p *engine) askModel(ctx context.Context, body map[string]any) (string, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.addr+"/v1beta/models/"+p.spec.Model+":generateContent", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(aside, "1")
	resp, err := p.s.client.Do(req)
	if err != nil {
		return "", errors.New("the model cannot be reached")
	}
	defer func() { _ = resp.Body.Close() }()
	var r struct {
		Candidates []struct {
			Content   struct{ Parts []part }
			Grounding struct {
				Chunks []struct {
					Web struct{ URI, Title string }
				} `json:"groundingChunks"`
			} `json:"groundingMetadata"`
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRequest)).Decode(&r); err != nil || resp.StatusCode != http.StatusOK || len(r.Candidates) == 0 {
		return "", fmt.Errorf("the model did not answer (%d)", resp.StatusCode)
	}
	var b strings.Builder
	for _, x := range r.Candidates[0].Content.Parts {
		b.WriteString(x.Text)
	}
	for i, c := range r.Candidates[0].Grounding.Chunks {
		if i == 0 {
			b.WriteString("\n\nSources:\n")
		}
		fmt.Fprintf(&b, "- %s %s\n", c.Web.Title, c.Web.URI)
	}
	return b.String(), nil
}
