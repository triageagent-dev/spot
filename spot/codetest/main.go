// Command codetest gives a running spot coding tasks and checks its work with tests
// the spot does not see. It drives the spot as the core does and checks in containers
// of their own.
//
//	codetest proxy                          passes model requests on to Vertex AI (in Google Cloud)
//	codetest run -name N -container C -url U    gives container C, at U, every task
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "proxy" {
		log.Fatal(proxy())
	}
	f := flag.NewFlagSet("run", flag.ExitOnError)
	name := f.String("name", "spot", "what the results are listed under")
	box := f.String("container", "", "the spot's container")
	addr := f.String("url", "", "the spot's address")
	model := f.String("model", "gemini-3.8-flash", "the model")
	system := f.String("system", "", "a file with the system prompt")
	qjs := f.String("qjs-image", "", "an image with qjs and sqlite3, for the checks")
	most := f.Duration("limit", 2*time.Minute, "how long one task may take")
	only := f.String("only", "", "run the tasks whose name matches this")
	if len(os.Args) < 2 {
		log.Fatal("codetest proxy | run")
	}
	_ = f.Parse(os.Args[2:])
	prompt, err := os.ReadFile(*system)
	if err != nil {
		log.Fatal(err)
	}
	limit = *most
	pick := regexp.MustCompile("^(" + *only + ")$")
	if *only == "" {
		pick = regexp.MustCompile("")
	}
	passed, all := 0, 0
	var secs float64
	var tokens int64
	for _, t := range tasks {
		if !pick.MatchString(t.name) {
			continue
		}
		all++
		r := one(t, *box, *addr, *model, string(prompt), *qjs)
		mark := "FAIL"
		if r.err == nil {
			mark = "pass"
			passed++
		}
		secs, tokens = secs+r.took.Seconds(), tokens+r.tokens
		fmt.Printf("RESULT|%s|%s|%s|%.1f|%d|%d|%s\n", *name, t.name, mark, r.took.Seconds(), r.tokens, r.commands, short(r.err))
	}
	fmt.Printf("TOTAL|%s|%d/%d|%.1f|%d\n", *name, passed, all, secs, tokens)
}

// limit is how long one task may take.
var limit time.Duration

func short(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 260 {
		s = "…" + s[len(s)-260:]
	}
	return s
}

type result struct {
	took     time.Duration
	tokens   int64
	commands int
	err      error
}

type answer struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Usage  struct {
		Total int64 `json:"total_tokens"`
	} `json:"usage"`
	Steps []struct {
		Type string `json:"type"`
	} `json:"steps"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

func one(t task, box, addr, model, system, qjs string) (r result) {
	dir := "/workspace/" + t.name
	for name, text := range t.files {
		if out, err := sh(text, "docker", "exec", "-i", box, "/bin/sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "sh", dir+"/"+name); err != nil {
			r.err = fmt.Errorf("preparing: %w: %s", err, out)
			return r
		}
	}
	if t.setup != "" {
		if out, err := sh("", "docker", "exec", "-w", dir, box, "/bin/sh", "-c", t.setup); err != nil {
			r.err = fmt.Errorf("preparing: %w: %s", err, out)
			return r
		}
	}
	began := time.Now()
	a, err := ask(addr, map[string]any{"input": "Work in the directory " + dir + ".\n" + t.prompt, "system_instruction": system, "agent_config": map[string]any{"model": model}})
	r.took, r.tokens = time.Since(began), a.Usage.Total
	for _, s := range a.Steps {
		if s.Type == "code_execution_call" {
			r.commands++
		}
	}
	if err != nil {
		r.err = err
		return r
	}
	work, err := os.MkdirTemp(".", "work-")
	if err != nil {
		r.err = err
		return r
	}
	defer func() { _ = os.RemoveAll(work) }()
	for name, text := range t.hidden {
		p := filepath.Join(work, "hidden", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.err = err
			return r
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			r.err = err
			return r
		}
	}
	image := map[string]string{"": qjs, "go": "docker.io/library/golang:1.27.5", "python": "docker.io/library/python:3.13-slim"}[t.checker]
	id, err := sh("", "docker", "create", "--network", "none", "-w", "/check", "--entrypoint", "/bin/sh", image, "-ec", "cp -r /hidden/. /check/ 2>/dev/null || true\n"+t.check)
	if err != nil {
		r.err = fmt.Errorf("checking: %w: %s", err, id)
		return r
	}
	id = strings.TrimSpace(id[strings.LastIndex(strings.TrimSpace(id), "\n")+1:])
	defer func() { _, _ = sh("", "docker", "rm", "-f", id) }()
	if out, err := sh("", "docker", "cp", box+":"+dir, filepath.Join(work, "done")); err != nil {
		r.err = fmt.Errorf("its files: %w: %s", err, out)
		return r
	}
	for from, to := range map[string]string{"done/.": "/check", "hidden": "/hidden"} {
		if _, err := os.Stat(filepath.Join(work, filepath.Clean(from))); err != nil {
			continue
		}
		if out, err := sh("", "docker", "cp", filepath.Join(work, filepath.Clean(from))+map[bool]string{true: "/.", false: ""}[strings.HasSuffix(from, "/.")], id+":"+to); err != nil {
			r.err = fmt.Errorf("checking: %w: %s", err, out)
			return r
		}
	}
	if out, err := sh("", "docker", "start", "-a", id); err != nil {
		r.err = fmt.Errorf("%w: %s", err, out)
	}
	return r
}

func sh(in, name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.Stdin = strings.NewReader(in)
	b, err := c.CombinedOutput()
	return string(b), err
}

func ask(addr string, body map[string]any) (a answer, err error) {
	b, err := json.Marshal(body)
	if err != nil {
		return a, err
	}
	get := func(resp *http.Response, err error) error {
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("the spot answered %d: %s", resp.StatusCode, raw)
		}
		a = answer{}
		return json.Unmarshal(raw, &a)
	}
	if err = get(http.Post(addr+"/interactions", "application/json", bytes.NewReader(b))); err != nil {
		return a, err
	}
	for end := time.Now().Add(limit); a.Status == "in_progress"; {
		id := a.ID
		if time.Now().After(end) {
			_, _ = http.Post(addr+"/interactions/"+id+"/cancel", "", nil)
			return a, fmt.Errorf("no answer after %s", limit)
		}
		if err = get(http.Get(addr + "/interactions/" + id)); err != nil {
			return a, err
		}
	}
	if a.Status != "completed" {
		return a, fmt.Errorf("the turn %s: %s", a.Status, a.Error.Message)
	}
	return a, nil
}

// proxy lets the spot reach the model and nothing else: it holds the identity, and
// the spot's network has no other way out.
func proxy() error {
	var mu sync.Mutex
	var token string
	var until time.Time
	identity := func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if time.Now().Before(until) {
			return token, nil
		}
		req, err := http.NewRequest(http.MethodGet, "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		var t struct {
			Token   string `json:"access_token"`
			Seconds int    `json:"expires_in"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
			return "", err
		}
		token, until = t.Token, time.Now().Add(time.Duration(t.Seconds-120)*time.Second)
		return token, nil
	}
	path := regexp.MustCompile(`^/v1beta1/projects/[a-z0-9-]+/locations/global/publishers/google/models/[A-Za-z0-9.-]+:(generateContent|streamGenerateContent|countTokens)$`)
	to := &url.URL{Scheme: "https", Host: "aiplatform.googleapis.com"}
	p := &httputil.ReverseProxy{FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(to)
		if t, err := identity(); err == nil {
			r.Out.Header.Set("Authorization", "Bearer "+t)
		}
	}}
	srv := &http.Server{Addr: ":8081", ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !path.MatchString(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		// How long the model takes, and what it was asked to think.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		var q struct {
			Config json.RawMessage `json:"generationConfig"`
		}
		_ = json.Unmarshal(body, &q)
		r.Body = io.NopCloser(bytes.NewReader(body))
		seen := &watched{ResponseWriter: w, code: http.StatusOK}
		began := time.Now()
		p.ServeHTTP(seen, r)
		use := thoughts.FindAllSubmatch(seen.tail, -1)
		thought := "0"
		if len(use) > 0 {
			thought = string(use[len(use)-1][1])
		}
		host, _, _ := strings.Cut(r.RemoteAddr, ":")
		fmt.Printf("CALL|%s|%d|%.1f|%.1f|%d|%s|%s\n", host, seen.code, seen.first.Sub(began).Seconds(), time.Since(began).Seconds(), len(body), thought, q.Config)
	})}
	return srv.ListenAndServe()
}

var thoughts = regexp.MustCompile(`"thoughtsTokenCount":\s*(\d+)`)

// watched notes the status, the first byte and the end of an answer.
type watched struct {
	http.ResponseWriter
	code  int
	first time.Time
	tail  []byte
}

func (w *watched) WriteHeader(code int) { w.code = code; w.ResponseWriter.WriteHeader(code) }

func (w *watched) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *watched) Write(b []byte) (int, error) {
	if w.first.IsZero() {
		w.first = time.Now()
	}
	w.tail = append(w.tail, b...)
	if over := len(w.tail) - 8192; over > 0 {
		w.tail = append([]byte(nil), w.tail[over:]...)
	}
	return w.ResponseWriter.Write(b)
}
