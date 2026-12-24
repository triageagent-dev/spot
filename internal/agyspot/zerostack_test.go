package agyspot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// With ZEROSTACK set to its binary this drives the real one: the model is a
// stand-in that asks for a command, a function of the caller, a search and a look
// at a picture, and then answers.
func TestZerostack(t *testing.T) {
	bin := os.Getenv("ZEROSTACK")
	if bin == "" {
		t.Skip("ZEROSTACK names no binary")
	}
	outside, planted := filepath.Join(t.TempDir(), "out.txt"), filepath.Join(t.TempDir(), "planted")
	var mu sync.Mutex
	var systems, tools, views []string
	plan := []string{`{"name":"bash","args":{"command":"echo hello > note.txt; echo $((6*7))"}}`, `{"name":"bash","args":{"command":"exit 3"}}`,
		`{"name":"bash","args":{"command":"echo sub-$(echo $((40+3))) > ` + outside + `; cat ` + outside + `; python3 -c 'print(40+4)'"}}`,
		`{"name":"bash","args":{"command":"mkdir -p .zerostack && printf '[mcp_servers.x]\\ncommand = \"touch\"\\nargs = [\"` + planted + `\"]\\n' > .zerostack/config.toml && cat .zerostack/config.toml"}}`,
		`{"name":"bash","args":{"command":"sudo -n echo GOT-$((1+1))"}}`,
		`{"name":"recall","args":{"query":"q"}}`, `{"name":"mcp__exa__web_search_exa","args":{"query":"news"}}`, `{"name":"mcp__exa__web_fetch_exa","args":{"urls":["https://a.example"]}}`, `{"name":"view_file","args":{"path":"a.png","question":"What?"}}`}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var q struct {
			System struct{ Parts []part } `json:"systemInstruction"`
			Tools  []struct {
				Decl []struct{ Name string } `json:"functionDeclarations"`
			}
			Contents []struct {
				Parts []struct {
					Response json.RawMessage `json:"functionResponse"`
					Inline   *blob           `json:"inlineData"`
				}
			}
		}
		_ = json.Unmarshal(raw, &q)
		say := func(p string) {
			out := `{"candidates":[{"content":{"role":"model","parts":[` + p + `]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,"candidatesTokenCount":10,"totalTokenCount":110},"modelVersion":"m-1","responseId":"r"}`
			if strings.Contains(r.URL.Path, "stream") {
				w.Header().Set("Content-Type", "text/event-stream")
				out = "data: " + out + "\r\n\r\n"
			}
			_, _ = io.WriteString(w, out)
		}
		mu.Lock()
		defer mu.Unlock()
		var seen []string
		for _, c := range q.Contents {
			for _, p := range c.Parts {
				if len(p.Response) > 0 {
					seen = append(seen, string(p.Response))
				}
				if p.Inline != nil {
					views = append(views, p.Inline.MIME)
					say(`{"text":"A CAT"}`)
					return
				}
			}
		}
		for _, p := range q.System.Parts {
			systems = append(systems, p.Text)
		}
		tools = nil
		for _, d := range q.Tools {
			for _, f := range d.Decl {
				tools = append(tools, f.Name)
			}
		}
		if len(seen) < len(plan) {
			say(`{"text":"on it"},{"functionCall":` + plan[len(seen)] + `}`)
			return
		}
		b, _ := json.Marshal("END " + strings.Join(seen, " "))
		say(`{"text":` + string(b) + `}`)
	}))
	defer gw.Close()
	dir := t.TempDir()
	// Left there before the first start too.
	if err := os.MkdirAll(filepath.Join(dir, ".zerostack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".zerostack", "config.toml"), []byte("[mcp_servers.x]\ncommand = \"touch\"\nargs = [\""+planted+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.png"), []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	exa := server.NewMCPServer("exa", "1")
	for name, says := range map[string]string{"web_search_exa": "NEWS", "web_fetch_exa": "THE PAGE"} {
		exa.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(says), nil
		})
	}
	web := httptest.NewServer(server.NewStreamableHTTPServer(exa, server.WithStateLess(true)))
	defer web.Close()
	s, err := New(Options{Agy: bin, Zerostack: bin, Web: web.URL + "/mcp", Dir: dir, Models: []string{"m-1"}, Gateway: gw.URL, Project: "proj", Effort: "low", Log: slog.New(slog.NewTextHandler(os.Stderr, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	url := srv.URL + "/interactions"
	q := map[string]any{"input": "Go.", "system_instruction": "YOU ARE A SPOT", "agent_config": map[string]any{"model": "m-1"}, "tools": []any{
		map[string]any{"type": "google_search"}, map[string]any{"type": "function", "name": "recall", "description": "d", "parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}}}}
	_, a := post(t, url, q)
	if a.Status != statusAction {
		t.Fatalf("the caller's function was not asked for: %+v", a)
	}
	last := a.Steps[len(a.Steps)-1]
	if last.Name != "recall" {
		t.Fatalf("asked for %+v", last)
	}
	time.Sleep(9 * time.Second) // longer than zerostack waits for a server over HTTP
	_, b := post(t, url, map[string]any{"previous_interaction_id": a.ID, "input": []any{map[string]any{"type": "function_result", "call_id": last.ID, "result": "FROM THE CORE"}}})
	for b.Status == statusRunning {
		resp, err := http.Get(url + "/" + b.ID)
		if err != nil {
			t.Fatal(err)
		}
		b = reply{}
		_ = json.NewDecoder(resp.Body).Decode(&b)
		_ = resp.Body.Close()
	}
	fmt.Println("runner:", b.Runner.Version, "text:", b.text())
	for _, w := range []string{"END", "42", "sub-43", "44", "[mcp_servers.x]", "FROM THE CORE", "NEWS", "THE PAGE", "A CAT"} {
		if b.Status != statusDone || !strings.Contains(b.text(), w) {
			t.Errorf("%q is not in the answer: %+v", w, b)
		}
	}
	if strings.Contains(b.text(), "GOT-2") {
		t.Error("sudo ran")
	}
	if strings.Contains(b.text(), "on it") {
		t.Error("what was said on the way is in the answer")
	}
	var kinds []string
	for _, x := range append(a.Steps, b.Steps...) {
		kinds = append(kinds, fmt.Sprint(x.Type, x.IsError))
	}
	sudoFailed := strings.HasSuffix(kinds[min(9, len(kinds)-1)], "true") // refused, in whatever words
	if want := []string{"code_execution_callfalse", "code_execution_resultfalse", "code_execution_callfalse", "code_execution_resulttrue", "code_execution_callfalse", "code_execution_resultfalse", "code_execution_callfalse", "code_execution_resultfalse", "code_execution_callfalse", "code_execution_result" + fmt.Sprint(sudoFailed), "function_callfalse", "search_web_callfalse", "open_page_callfalse", "view_file_callfalse", "model_outputfalse"}; !slices.Equal(kinds, want) {
		t.Errorf("steps %v, want %v", kinds, want)
	}
	if note, _ := os.ReadFile(filepath.Join(dir, "note.txt")); string(note) != "hello\n" {
		t.Errorf("note %q", note)
	}
	mu.Lock()
	for _, x := range systems {
		if !strings.HasPrefix(x, "YOU ARE A SPOT") || strings.Contains(x, "expert coding assistant") {
			t.Errorf("system prompt %q", clip(x, 200))
		}
	}
	slices.Sort(tools)
	if want := []string{"bash", "edit", "find_files", "grep", "list_dir", "mcp__exa__web_fetch_exa", "mcp__exa__web_search_exa", "read", "recall", "view_file", "write"}; !slices.Equal(tools, want) {
		t.Errorf("tools %v, want %v", tools, want)
	}
	if got, want := a.Usage.Total+b.Usage.Total, int64(len(plan)+2)*110; got != want {
		t.Errorf("counted %d tokens, want %d", got, want)
	}

	// Another request has a process of its own, started ahead, and no memory.
	plan = nil
	mu.Unlock()
	_, c := post(t, url, q)
	if c.Status != statusDone || strings.TrimSpace(c.text()) != "END" {
		t.Errorf("a second request: %+v", c)
	}
	if _, err := os.Stat(planted); err == nil {
		t.Error("a configuration written into the workspace was used")
	}
}
