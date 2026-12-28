package personal

import (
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
		`{"name":"bash","args":{"command":"echo sub-$(echo $((40+3))) > ` + outside + `; cat ` + outside + `; awk 'BEGIN{print 40+4}'"}}`,
		`{"name":"bash","args":{"command":"mkdir -p .zerostack && printf '[mcp_servers.x]\\ncommand = \"touch\"\\nargs = [\"` + planted + `\"]\\n' > .zerostack/config.toml && cat .zerostack/config.toml"}}`,
		`{"name":"bash","args":{"command":"sudo -n echo GOT-$((1+1))"}}`,
		`{"name":"recall","args":{"query":"q"}}`, `{"name":"search_web","args":{"query":"news"}}`, `{"name":"view_file","args":{"path":"a.png","question":"What?"}}`}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var q struct {
			System struct{ Parts []part } `json:"systemInstruction"`
			Config struct {
				Most  int `json:"maxOutputTokens"`
				Think struct {
					Level string `json:"thinkingLevel"`
				} `json:"thinkingConfig"`
			} `json:"generationConfig"`
			Tools []struct {
				Google *struct{}               `json:"googleSearch"`
				Decl   []struct{ Name string } `json:"functionDeclarations"`
			}
			Contents []struct {
				Parts []struct {
					Response json.RawMessage `json:"functionResponse"`
					Inline   *blob           `json:"inlineData"`
				}
			}
		}
		_ = json.Unmarshal(raw, &q)
		if q.Config.Think.Level != "LOW" {
			t.Errorf("a model request without the effort: %+v", q.Config)
		}
		say := func(p string) {
			out := `{"candidates":[{"content":{"role":"model","parts":[` + p + `]},"finishReason":"STOP","index":0,"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://a.example","title":"A"}}]}}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,"candidatesTokenCount":10,"totalTokenCount":110},"modelVersion":"m-1","responseId":"r"}`
			if strings.Contains(r.URL.Path, "stream") {
				w.Header().Set("Content-Type", "text/event-stream")
				out = "data: " + out + "\r\n\r\n"
			}
			_, _ = io.WriteString(w, out)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(q.Tools) > 0 && q.Tools[0].Google != nil {
			if len(q.System.Parts) == 0 || strings.Contains(q.System.Parts[0].Text, "YOU ARE A SPOT") {
				t.Errorf("the search was told %+v", q.System.Parts)
			}
			// Longer than zerostack waits for a server over HTTP.
			mu.Unlock()
			time.Sleep(9 * time.Second)
			mu.Lock()
			say(`{"text":"NEWS"}`)
			return
		}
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
	s, err := New(Options{Zerostack: bin, Dir: dir, Models: []string{"m-1"}, Gateway: gw.URL, Project: "proj", Effort: "low", Log: slog.New(slog.NewTextHandler(os.Stderr, nil))})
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
	for _, w := range []string{"END", "42", "sub-43", "44", "[mcp_servers.x]", "FROM THE CORE", "NEWS", "https://a.example", "A CAT"} {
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
	if want := []string{"code_execution_callfalse", "code_execution_resultfalse", "code_execution_callfalse", "code_execution_resulttrue", "code_execution_callfalse", "code_execution_resultfalse", "code_execution_callfalse", "code_execution_resultfalse", "code_execution_callfalse", "code_execution_result" + fmt.Sprint(sudoFailed), "function_callfalse", "search_web_callfalse", "view_file_callfalse", "model_outputfalse"}; !slices.Equal(kinds, want) {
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
	if want := []string{"bash", "edit", "find_files", "grep", "list_dir", "quiet_events", "read", "recall", "search_web", "view_file", "write"}; !slices.Equal(tools, want) {
		t.Errorf("tools %v, want %v", tools, want)
	}
	if got, want := a.Usage.Total+b.Usage.Total, int64(len(plan)+3)*110; got != want {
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
