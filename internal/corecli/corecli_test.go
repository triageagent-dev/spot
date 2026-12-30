package corecli

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/otel/trace"
)

type fakeCore struct {
	says      []map[string]any
	mu        sync.Mutex
	auth      []string
	traces    []string
	upserts   []map[string]any
	issuesOut string
	withRoom  bool
	cell      string // the content of the memory cell "cell-1"; empty = no such cell
	roomArgs  []map[string]any
}

func (f *fakeCore) start(t *testing.T) *httptest.Server {
	t.Helper()
	s := server.NewMCPServer("fake-core", "1")
	s.AddTool(mcp.NewTool("list_open_issues", mcp.WithString("tenant"), mcp.WithNumber("limit")),
		func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.GetArguments()["tenant"] != "example" {
				return mcp.NewToolResultError("wrong tenant"), nil
			}
			return mcp.NewToolResultText(f.issuesOut), nil
		})
	s.AddTool(mcp.NewTool("upsert_memory_item", mcp.WithString("id"), mcp.WithString("kind"), mcp.WithString("scope"),
		mcp.WithString("content"), mcp.WithString("title"), mcp.WithString("subject"), mcp.WithString("tags"), mcp.WithString("stale_after"), mcp.WithString("tenant")),
		func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.upserts = append(f.upserts, r.GetArguments())
			return mcp.NewToolResultText(`{"id":"x","status":"active"}`), nil
		})
	s.AddTool(mcp.NewTool("get_memory_cell", mcp.WithString("id")),
		func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.GetArguments()["id"] != "cell-1" || f.cell == "" {
				return mcp.NewToolResultError("memory cell not found"), nil
			}
			b, _ := json.Marshal(map[string]any{"id": "cell-1", "kind": "spot_system_identity", "content": f.cell})
			return mcp.NewToolResultText(string(b)), nil
		})
	s.AddTool(mcp.NewTool("say_in_workspace", mcp.WithString("text"), mcp.WithString("room"), mcp.WithString("reply_to"), mcp.WithString("memory"), mcp.WithString("tenant")),
		func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.says = append(f.says, r.GetArguments())
			return mcp.NewToolResultText(`{"ok":true}`), nil
		})
	if f.withRoom {
		s.AddTool(mcp.NewTool("read_workspace_room", mcp.WithString("tenant"), mcp.WithString("room"), mcp.WithNumber("since_ts")),
			func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				f.mu.Lock()
				f.roomArgs = append(f.roomArgs, r.GetArguments())
				f.mu.Unlock()
				return mcp.NewToolResultText(`{"messages":[{"id":"m1","sender":"alice","text":"hi","ts":1792672900123}]}`), nil
			})
	}
	h := server.NewStreamableHTTPServer(s)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.traces = append(f.traces, r.Header.Get("traceparent"))
		f.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
}

func tokenFile(t *testing.T, v string) string {
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestListOpenIssuesAndHeartbeatOverMCP(t *testing.T) {
	f := &fakeCore{issuesOut: `{"count":1,"issues":[{"id":"i1","severity":"critical","status":"new","summary":"boom","reopenCount":2,"comments":3}]}`}
	srv := f.start(t)
	defer srv.Close()
	tf := tokenFile(t, "tok-1")
	c := New(srv.URL, tf, "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	issues, err := c.ListOpenIssues(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].ID != "i1" || issues[0].ReopenCount != 2 || issues[0].Comments != 3 {
		t.Fatalf("issues: %+v", issues)
	}

	if err := c.Heartbeat(ctx, "system2-heartbeat-example", "hb", "alive", 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	up := f.upserts[0]
	f.mu.Unlock()
	if up["id"] != "system2-heartbeat-example" || up["kind"] != "note" || up["stale_after"] != "30m0s" || up["tenant"] != "example" {
		t.Fatalf("upsert args: %v", up)
	}

	// The token is read from the file on each request: rotate it.
	if err := os.WriteFile(tf, []byte("tok-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.auth[0] != "Bearer tok-1" || f.auth[len(f.auth)-1] != "Bearer tok-2" {
		t.Fatalf("authorization headers: %v", f.auth)
	}
}

func TestRoomToolAbsentIsTolerated(t *testing.T) {
	f := &fakeCore{}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "t"), "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, _, err := c.RoomMessages(ctx, "team", ""); err != ErrNoRoomTool {
		t.Fatalf("want ErrNoRoomTool, got %v", err)
	}
}

func TestRoomToolPresent(t *testing.T) {
	f := &fakeCore{withRoom: true}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "t"), "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	msgs, next, err := c.RoomMessages(ctx, "team", "")
	if err != nil || len(msgs) != 1 || msgs[0].Sender != "alice" || next != "1792672900123" {
		t.Fatalf("msgs=%+v next=%q err=%v", msgs, next, err)
	}
	// The cursor goes back to the core as the number since_ts, not as "since".
	if _, _, err := c.RoomMessages(ctx, "team", next); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, has := f.roomArgs[0]["since_ts"]; has {
		t.Fatalf("first read must not send a cursor: %v", f.roomArgs[0])
	}
	if got, ok := f.roomArgs[1]["since_ts"].(float64); !ok || int64(got) != 1792672900123 {
		t.Fatalf("second read args: %v", f.roomArgs[1])
	}
	if _, has := f.roomArgs[1]["since"]; has {
		t.Fatalf("the old since argument must be gone: %v", f.roomArgs[1])
	}
}

func TestParseRoomShapes(t *testing.T) {
	m, next, err := ParseRoom(`[{"event_id":"e2","from":"bob","body":"x","created_at":"t"}]`, "e1")
	if err != nil || len(m) != 1 || m[0].Sender != "bob" || m[0].Text != "x" || next != "e2" {
		t.Fatalf("%+v %q %v", m, next, err)
	}
	m, next, _ = ParseRoom(`{"messages":[],"next":"c9"}`, "c1")
	if len(m) != 0 || next != "c9" {
		t.Fatalf("%+v %q", m, next)
	}
	if _, _, err := ParseRoom(`oops`, ""); err == nil {
		t.Fatal("garbage must error")
	}
}

func TestUnreachableCoreErrors(t *testing.T) {
	c := New("http://127.0.0.1:1/mcp", tokenFile(t, "t"), "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.ListOpenIssues(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

// A core that cannot be reached is not a core without the room tool: the
// spot disables a room for ten minutes on the second, never on the first.
func TestUnreachableCoreIsNotAMissingRoomTool(t *testing.T) {
	c := New("http://127.0.0.1:1/mcp", tokenFile(t, "t"), "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := c.RoomMessages(ctx, "team", ""); err == nil || errors.Is(err, ErrNoRoomTool) {
		t.Fatalf("want a transport error, got %v", err)
	}
}

// The shape the core's read_workspace_room really returns (ts is a number in
// milliseconds, the cursor is the newest ts, and it is sent back as since_ts).
func TestParseRoomCoreShape(t *testing.T) {
	reply := `{"room":"team","messages":[` +
		`{"id":"$a","sender":"@u.alice:srv","name":"alice","body":"hey","ts":1792672900123},` +
		`{"id":"$b","sender":"@u.spot.t:srv","name":"t-spot","body":"hi","ts":1792672901123,"spot":"t-spot","hop":0},` +
		`{"id":"$c","sender":"@tria:srv","name":"Tria","body":"ok","ts":1792672902123,"tria":true}]}`
	m, next, err := ParseRoom(reply, "")
	if err != nil || len(m) != 3 {
		t.Fatalf("%+v %v", m, err)
	}
	if next != "1792672902123" || m[0].TS != 1792672900123 || m[0].Name != "alice" || m[1].Spot != "t-spot" || !m[2].Tria {
		t.Fatalf("next=%q msgs=%+v", next, m)
	}
	// An empty read keeps the cursor.
	if _, next, _ := ParseRoom(`{"room":"team","messages":[]}`, "1792672902123"); next != "1792672902123" {
		t.Fatalf("empty read moved the cursor to %q", next)
	}
}

func TestParseRoomCarriesTheCoresAddressee(t *testing.T) {
	m, _, err := ParseRoom(`{"messages":[`+
		`{"id":"$a","sender":"@u.alice:s","body":"@other hi","ts":1,"mentions":["other"],"forYou":false},`+
		`{"id":"$b","sender":"@u.alice:s","body":"hi all","ts":2,"mentions":[],"forYou":true},`+
		`{"id":"$c","sender":"@u.alice:s","body":"old core","ts":3}]}`, "")
	if err != nil || len(m) != 3 {
		t.Fatalf("%+v %v", m, err)
	}
	if len(m[0].Mentions) != 1 || m[0].Mentions[0] != "other" || m[0].ForYou == nil || *m[0].ForYou {
		t.Fatalf("addressed to another spot: %+v", m[0])
	}
	if len(m[1].Mentions) != 0 || m[1].ForYou == nil || !*m[1].ForYou {
		t.Fatalf("for nobody, this spot answers: %+v", m[1])
	}
	if m[2].ForYou != nil || m[2].Mentions != nil {
		t.Fatalf("a core without the fields must leave them unset: %+v", m[2])
	}
}

func TestParseRoomKeepsWhatAReplyAnswers(t *testing.T) {
	m, _, err := ParseRoom(`{"messages":[{"id":"$a","sender":"@u.alice:s","body":"q","ts":1},{"id":"$b","sender":"@u.alice:s","body":"re","ts":2,"replyTo":"$a"}]}`, "")
	if err != nil || len(m) != 2 || m[0].ReplyTo != "" || m[1].ReplyTo != "$a" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestParseRoomKeepsWhatARequestInTheBusCarries(t *testing.T) {
	m, _, err := ParseRoom(`{"messages":[{"id":"$r","sender":"@tria:s","body":"check","ts":3,"tria":true,"hop":1,"issue":"ISS-7","for":"user:alice","due":1793400000000},{"id":"$w","sender":"@tria:s","body":"now","ts":4,"tria":true}]}`, "")
	if err != nil || len(m) != 2 {
		t.Fatalf("%+v %v", m, err)
	}
	if m[0].Issue != "ISS-7" || m[0].For != "user:alice" || m[0].Due != 1793400000000 || m[0].Hop != 1 {
		t.Fatalf("%+v", m[0])
	}
	if m[1].Issue != "" || m[1].For != "" || m[1].Due != 0 {
		t.Fatalf("a workspace ask for now carries none: %+v", m[1])
	}
}

func TestParseRoomShowsAnAttachment(t *testing.T) {
	m, _, err := ParseRoom(`{"messages":[{"id":"$i","sender":"@u.alice:s","body":"shot.png","ts":5,"file":{"name":"shot.png","mime":"image/png","size":9}},{"id":"$t","sender":"@u.alice:s","body":"hi","ts":6}]}`, "")
	if err != nil || len(m) != 2 || m[0].File != "image/png" || m[0].FileName != "shot.png" || m[1].File != "" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestMemoryCellContent(t *testing.T) {
	f := &fakeCore{cell: "You are {{NAME}}."}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "tok-1"), "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	got, err := c.MemoryCellContent(ctx, "cell-1")
	if err != nil || got != "You are {{NAME}}." {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := c.MemoryCellContent(ctx, "nope"); err == nil {
		t.Error("an unknown cell must be an error")
	}
	f.mu.Lock()
	f.cell = "  \n"
	f.mu.Unlock()
	if _, err := c.MemoryCellContent(ctx, "cell-1"); err == nil {
		t.Error("an empty cell must be an error")
	}
}

func TestSelectNotesPutsRulesFirstAndFindsAHoldRule(t *testing.T) {
	items := []Note{
		{ID: "n1", Title: "Status update", Content: "all healthy", Tags: []string{"spot-note", "spot:s"}, Updated: "2026-10-27T14:00:00Z"},
		{ID: "n2", Title: "Status later", Content: "still healthy", Tags: []string{"spot-note", "spot:s"}, Updated: "2026-10-27T15:00:00Z"},
		{ID: "r1", Title: "Operational Rule: No autonomous checks without human request", Content: `Instruction from a person: "next wakeup dont check any services or statuses before I aks".`, Tags: []string{"spot-note", "spot:s"}, Updated: "2026-10-27T15:03:00Z"},
		{ID: "x", Title: "Another spot's note", Content: "not mine", Tags: []string{"spot-note", "spot:other"}},
		{ID: "n1", Title: "Status update", Content: "dup", Tags: []string{"spot-note", "spot:s"}},
	}
	lines, hold := SelectNotes(items, "s")
	if !hold {
		t.Error("a rule saying not to check before being asked is a hold rule")
	}
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "RULE: ") || !strings.Contains(lines[1], "still healthy") || !strings.Contains(lines[2], "all healthy") {
		t.Fatalf("lines: %q", lines)
	}
	_, hold = SelectNotes([]Note{{ID: "r", Title: "Rule", Content: "always say hello", Tags: []string{"spot-rule"}}}, "s")
	if hold {
		t.Error("a rule that holds nothing back is not a hold rule")
	}
	_, hold = SelectNotes([]Note{{ID: "r", Title: "Pause", Content: "stand by", Tags: []string{"spot-rule", "spot-hold"}}}, "s")
	if !hold {
		t.Error("the spot-hold tag is a hold rule")
	}
}

func TestARuleTheSpotRewroteKeepsOnlyTheCoresStampAndStillHolds(t *testing.T) {
	items := []Note{{
		ID: "r1", Title: "Operational Rule: Zero infra checks or reactions without human request",
		Content: "Instruction from a person: 'zero check on infra, just wait for my command'. On wake (startup, tick, edge, or human), do not perform rounds, check service/cluster health, or react to infra events unless explicitly asked by a human.",
		Tags:    []string{"author/system:serviceaccount:ns:example-spot", "tenant/t1"}, Updated: "2",
	}}
	lines, hold := SelectNotes(items, "example-spot")
	if !hold || len(lines) != 1 || !strings.HasPrefix(lines[0], "RULE:") {
		t.Fatalf("hold=%v lines=%v", hold, lines)
	}
}

// A core that refuses the token is asked once; nothing more is sent until the
// token file holds another one.
func TestARefusedTokenIsNotSentAgainUntilTheFileChanges(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("expired"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(srv.URL+"/mcp", tok, "example")
	defer c.Close()
	var logs bytes.Buffer
	c.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))

	_, err := c.ListOpenIssues(context.Background())
	if err == nil {
		t.Fatal("a refused token gave issues")
	}
	first := hits.Load()
	if first == 0 {
		t.Fatal("the core was never asked")
	}
	for i := 0; i < 200; i++ {
		_, err = c.ListOpenIssues(context.Background())
	}
	if !errors.Is(err, ErrCredentialRejected) {
		t.Fatalf("err = %v, want ErrCredentialRejected", err)
	}
	if hits.Load() != first {
		t.Fatalf("%d requests after the refusal, want none", hits.Load()-first)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Fatalf("%d warnings for 201 failed calls, want 1:\n%s", n, logs.String())
	}

	// A new token is tried at once.
	if err := os.WriteFile(tok, []byte("renewed"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = c.ListOpenIssues(context.Background())
	if hits.Load() == first {
		t.Fatal("a changed token file was not tried")
	}
}

// A core that cannot be reached is tried less and less often, up to a cap, and
// the failures are said once a minute.
func TestAnUnreachableCoreIsRetriedWithABackoff(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(srv.URL+"/mcp", tok, "example")
	defer c.Close()
	now := time.Unix(1_000_000, 0)
	c.now = func() time.Time { return now }
	var logs bytes.Buffer
	c.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))

	ask := func() { _, _ = c.ListOpenIssues(context.Background()) }
	ask()
	one := hits.Load()
	for i := 0; i < 50; i++ {
		ask() // the same instant: gated
	}
	if hits.Load() != one {
		t.Fatalf("%d requests inside the backoff", hits.Load()-one)
	}
	for _, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		now = now.Add(want)
		before := hits.Load()
		ask()
		if hits.Load() == before {
			t.Fatalf("no attempt after %s", want)
		}
	}
	// The wait is capped.
	for i := 0; i < 30; i++ {
		now = now.Add(retryMax)
		ask()
	}
	if got := c.retryAt.Sub(now); got != retryMax {
		t.Fatalf("the backoff is %s, want the cap %s", got, retryMax)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n < 1 || n > 33 {
		t.Fatalf("%d warnings:\n%s", n, logs.String())
	}
}

func TestATaskLeavesOneNoteAndOneLineInTheBus(t *testing.T) {
	f := &fakeCore{}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "tok-1"), "example")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id, err := c.RememberTask(ctx, "task-1", "check the nightly job", "the job ran at 02:00 and passed", "example-spot")
	if err != nil || id != "x" {
		t.Fatalf("id %q err %v", id, err)
	}
	if err := c.SayInBus(ctx, "done, see the note", "$req", id, 2); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.upserts[len(f.upserts)-1]
	if u["kind"] != "note" || u["scope"] != "global" || u["subject"] != "task-1" || u["title"] != "check the nightly job" ||
		u["content"] != "the job ran at 02:00 and passed" || u["tags"] != "task,spot:example-spot" || u["tenant"] != "example" {
		t.Fatalf("the note: %v", u)
	}
	if len(f.says) != 1 || f.says[0]["room"] != "bus" || f.says[0]["reply_to"] != "$req" || f.says[0]["memory"] != "x" || f.says[0]["hop"] != float64(2) || f.says[0]["tenant"] != "example" {
		t.Fatalf("the line in the bus: %v", f.says)
	}
}

// With SetToken the client shows the core the token it is given, fresh on
// every request, and never the one in the file.
func TestSetTokenReplacesTheTokenFile(t *testing.T) {
	f := &fakeCore{issuesOut: `{"count":0,"issues":[]}`}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "access-token"), "example")
	defer c.Close()
	var mu sync.Mutex
	next := "identity-1"
	c.SetToken(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return next, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	next = "identity-2"
	mu.Unlock()
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.auth[0] != "Bearer identity-1" || f.auth[len(f.auth)-1] != "Bearer identity-2" {
		t.Fatalf("authorization headers: %v", f.auth)
	}
	for _, a := range f.auth {
		if strings.Contains(a, "access-token") {
			t.Fatalf("the access token was shown: %v", f.auth)
		}
	}
}

// Every request carries the token, the one that closes the session included:
// a gateway that knows its callers by their token refuses one without.
func TestTheSessionIsClosedWithTheToken(t *testing.T) {
	f := &fakeCore{issuesOut: `{"count":0,"issues":[]}`}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "unused"), "example")
	c.SetToken(func(context.Context) (string, error) { return "identity", nil })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	before := len(f.auth)
	f.mu.Unlock()
	c.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.auth) <= before {
		t.Fatal("closing sent no request: the test does not cover the close")
	}
	for i, a := range f.auth {
		if a != "Bearer identity" {
			t.Fatalf("request %d of %d went with %q", i+1, len(f.auth), a)
		}
	}
}

// A token that cannot be had is said as that, not as the core refusing a
// token, and the client works again once there is one.
func TestATokenThatCannotBeHadIsNotARefusal(t *testing.T) {
	f := &fakeCore{issuesOut: `{"count":0,"issues":[]}`}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "unused"), "example")
	defer c.Close()
	clock := time.Now()
	c.now = func() time.Time { return clock }
	var mu sync.Mutex
	fail := true
	c.SetToken(func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return "", errors.New("the spot has not said hello")
		}
		return "identity", nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := c.ListOpenIssues(ctx)
	if err == nil || !strings.Contains(err.Error(), "has not said hello") || errors.Is(err, ErrCredentialRejected) {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	sent := len(f.auth)
	f.mu.Unlock()
	if sent != 0 {
		t.Fatalf("%d requests went to the core with no token", sent)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	clock = clock.Add(time.Hour) // past the wait after a failure
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatalf("with a token again: %v", err)
	}
}

// A token the core refuses is reported to its source, and the next try, with
// another token, waits as after any failure.
func TestARefusedSourceTokenIsReportedAndSpacedOut(t *testing.T) {
	f := &fakeCore{issuesOut: `{"count":0,"issues":[]}`}
	inner := f.start(t)
	defer inner.Close()
	var mu sync.Mutex
	good := "identity-2"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ok := r.Header.Get("Authorization") == "Bearer "+good
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		r.URL.Path = "/"
		proxy, _ := http.NewRequest(r.Method, inner.URL, r.Body)
		proxy.Header = r.Header
		resp, err := http.DefaultClient.Do(proxy)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer srv.Close()

	c := New(srv.URL, tokenFile(t, "unused"), "example")
	defer c.Close()
	clock := time.Now()
	c.now = func() time.Time { return clock }
	next := "identity-1"
	c.SetToken(func(context.Context) (string, error) { return next, nil })
	var forgotten []string
	c.OnRefused(func(tok string) { forgotten = append(forgotten, tok); next = "identity-2" })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := c.ListOpenIssues(ctx); err == nil {
		t.Fatal("a refused token was accepted")
	}
	if len(forgotten) != 1 || forgotten[0] != "identity-1" {
		t.Fatalf("told its source: %v", forgotten)
	}
	// at once, even with another token, it waits
	if _, err := c.ListOpenIssues(ctx); err == nil || !strings.Contains(err.Error(), "next try") {
		t.Fatalf("the next call at once: %v", err)
	}
	clock = clock.Add(time.Hour)
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatalf("with the new token after the wait: %v", err)
	}
}

// What the supervisor reads and writes for a wake carries that wake's trace,
// the connection it opens for it included.
func TestCallsCarryTheTraceOfTheWake(t *testing.T) {
	f := &fakeCore{issuesOut: `{"count":0,"issues":[]}`}
	srv := f.start(t)
	defer srv.Close()
	c := New(srv.URL, tokenFile(t, "tok"), "example")
	defer c.Close()
	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	ctx, cancel := context.WithTimeout(trace.ContextWithSpanContext(context.Background(), sc), 20*time.Second)
	defer cancel()
	if _, err := c.ListOpenIssues(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.traces) == 0 {
		t.Fatal("no request reached the core")
	}
	for i, tp := range f.traces {
		if tp != "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01" {
			t.Fatalf("request %d of %d went with traceparent %q", i+1, len(f.traces), tp)
		}
	}
}

func TestLoopRecordsAreUnpackedAndTheAnswerIsHandedIn(t *testing.T) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, _ = z.Write([]byte(`{"workspace":"w"}`))
	_ = z.Close()
	out := `{"due":true,"pass":"p1","records":"` + base64.StdEncoding.EncodeToString(b.Bytes()) + `"}`
	var took, gave map[string]any
	s := server.NewMCPServer("fake-core", "1")
	s.AddTool(mcp.NewTool("get_loop_pass", mcp.WithNumber("contract")), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		took = r.GetArguments()
		return mcp.NewToolResultText(out), nil
	})
	s.AddTool(mcp.NewTool("finish_loop_pass", mcp.WithString("pass"), mcp.WithString("answer")), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		gave = r.GetArguments()
		return mcp.NewToolResultText(`{"ok":true,"applied":"1 written","more":2}`), nil
	})
	srv := httptest.NewServer(server.NewStreamableHTTPServer(s))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(srv.URL, token, "example")
	defer c.Close()
	pass, records, err := c.TakeLoopRecords(context.Background(), 1)
	if err != nil || pass != "p1" || string(records) != `{"workspace":"w"}` || took["contract"] != float64(1) {
		t.Fatalf("pass %q, records %s, %v; asked with %v", pass, records, err, took)
	}
	if applied, more, err := c.FinishLoopPass(context.Background(), "p1", "{}"); err != nil || applied != "1 written" || more != 2 || gave["pass"] != "p1" || gave["answer"] != "{}" {
		t.Fatalf("%q, %d, %v; handed in %v", applied, more, err, gave)
	}
	for _, out = range []string{`{"due":true,"pass":"p1","material":"a question"}`, `{"due":true,"pass":"p1","records":"AAAA"}`} {
		if _, _, err := c.TakeLoopRecords(context.Background(), 1); err == nil {
			t.Errorf("%s was taken for records", out)
		}
	}
	out = `{"due":false}`
	if pass, _, err := c.TakeLoopRecords(context.Background(), 1); err != nil || pass != "" {
		t.Errorf("nothing due gives pass %q, %v", pass, err)
	}
}
