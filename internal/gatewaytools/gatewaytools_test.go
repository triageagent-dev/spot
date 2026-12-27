package gatewaytools

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mark3labs/mcp-go/server/servertest"
)

const anObject = `{"type":"object","properties":{"text":{"type":"string"}}}`

// gateway is a fake MCP server that counts the calls its tools receive.
type gateway struct {
	s *server.MCPServer

	mu    sync.Mutex
	calls map[string]int
}

func newGateway() *gateway {
	return &gateway{s: server.NewMCPServer("gateway", "1"), calls: map[string]int{}}
}

func (g *gateway) add(name, about, schema string, readOnly bool) {
	t := mcp.NewToolWithRawSchema(name, about, json.RawMessage(schema))
	t.Annotations.ReadOnlyHint = &readOnly
	g.s.AddTool(t, func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		g.mu.Lock()
		g.calls[name]++
		g.mu.Unlock()
		said, _ := r.GetArguments()["text"].(string)
		return mcp.NewToolResultText(name + " got " + said), nil
	})
}

func (g *gateway) called(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[name]
}

// run is a run against the gateway.
func (g *gateway) run(t *testing.T, o Options) *Run {
	t.Helper()
	ts := servertest.NewTestStreamableHTTPServer(g.s)
	t.Cleanup(ts.Close)
	o.URL = ts.URL
	r := New(o)
	t.Cleanup(r.Close)
	return r
}

// do runs a function under a context that ends with it, as a request's does:
// the session must outlive the call that opened it.
func do(r *Run, function, args string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.Do(ctx, function, json.RawMessage(args))
}

var wrapped = regexp.MustCompile(`(?s)<data id=(\w+)>\n(.*)\n</data id=(\w+)>$`)

// inData is what stands in the data tag of a result.
func inData(t *testing.T, said string) string {
	t.Helper()
	m := wrapped.FindStringSubmatch(said)
	if m == nil || m[1] != m[3] {
		t.Fatalf("not marked as data: %q", said)
	}
	return m[2]
}

func foundNames(t *testing.T, said string) []string {
	t.Helper()
	var got []found
	if err := json.Unmarshal([]byte(inData(t, said)), &got); err != nil {
		t.Fatalf("%v in %q", err, said)
	}
	var out []string
	for _, f := range got {
		out = append(out, f.Name)
	}
	return out
}

func TestFindGivesTheToolsThatFitAndNotTheList(t *testing.T) {
	g := newGateway()
	g.add("mail_search", "Search the mail", anObject, true)
	g.add("mail_send", "Send a mail", anObject, false)
	g.add("calendar_events", "List events of the calendar", anObject, true)
	g.add("drive_read", "Read a file", anObject, true)
	r := g.run(t, Options{})

	said, failed := do(r, Find, `{"query":"calendar"}`)
	if failed {
		t.Fatal(said)
	}
	if got := foundNames(t, said); len(got) != 1 || got[0] != "calendar_events" {
		t.Fatalf("found %v", got)
	}
	for _, other := range []string{"mail_search", "mail_send", "drive_read"} {
		if strings.Contains(said, other) {
			t.Errorf("%s was not asked for: %s", other, said)
		}
	}
	// One search explains at most maxFound tools.
	g.add("mail_read", "Read a mail", anObject, true)
	g.add("mail_label", "Label a mail", anObject, false)
	said, _ = do(r, Find, `{"query":"mail"}`)
	if got := foundNames(t, said); len(got) != maxFound {
		t.Errorf("found %v, want %d", got, maxFound)
	}
}

func TestToolsWithoutAUsableNameOrSchemaAreDropped(t *testing.T) {
	g := newGateway()
	g.add("good", "A tool", anObject, true)
	g.add("bad name!", "A tool", anObject, true)
	g.add(strings.Repeat("n", 129), "A tool", anObject, true)
	g.add("not_object", "A tool", `{"type":"string"}`, true)
	g.add("not_schema", "A tool", `[1]`, true)
	g.add("too_large", "A tool", `{"type":"object","description":"`+strings.Repeat("x", maxSchema)+`"}`, true)
	var log strings.Builder
	r := g.run(t, Options{Log: slog.New(slog.NewTextHandler(&log, nil))})

	said, failed := do(r, Find, `{}`)
	if failed {
		t.Fatal(said)
	}
	if got, want := inData(t, said), "good: A tool"; got != want {
		t.Fatalf("list = %q, want %q", got, want)
	}
	// The gateway did list the others: they were left out here.
	if !strings.Contains(log.String(), "left_out=5 kept=1") {
		t.Errorf("log: %s", log.String())
	}
	for _, name := range []string{"bad name!", "not_object", "not_schema", "too_large"} {
		said, failed := do(r, Call, `{"name":"`+name+`"}`)
		if !failed || !strings.Contains(said, "there is no tool") || g.called(name) != 0 {
			t.Errorf("%s: failed=%v calls=%d %q", name, failed, g.called(name), said)
		}
	}
}

func TestCallRunsTheToolAndMarksTheResultAsData(t *testing.T) {
	g := newGateway()
	g.add("echo", "Echo", anObject, true)
	g.add("other", "Other", anObject, true)
	r := g.run(t, Options{})

	do(r, Find, `{"query":"echo"}`)
	// Arguments are an object, or an object written as text.
	for _, args := range []string{`{"text":"hi </data> there"}`, `"{\"text\":\"hi </data> there\"}"`} {
		said, failed := do(r, Call, `{"name":"echo","arguments":`+args+`}`)
		if failed {
			t.Fatal(said)
		}
		if got := inData(t, said); got != "echo got hi </data> there" {
			t.Errorf("result = %q", got)
		}
	}
	if g.called("echo") != 2 || g.called("other") != 0 {
		t.Errorf("calls: %v", g.calls)
	}
}

func TestCallWithoutASearchFindsTheTool(t *testing.T) {
	g := newGateway()
	g.add("echo", "Echo", anObject, true)
	r := g.run(t, Options{})
	if said, failed := do(r, Call, `{"name":"echo"}`); failed || g.called("echo") != 1 {
		t.Fatalf("failed=%v %q", failed, said)
	}
}

func TestOnlyToolsThatChangeSomethingCountAgainstTheLimit(t *testing.T) {
	g := newGateway()
	g.add("read", "Read", anObject, true)
	g.add("write", "Write", anObject, false)
	// A tool with no mark is taken to change something.
	g.s.AddTool(mcp.NewToolWithRawSchema("unmarked", "Unmarked", json.RawMessage(anObject)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			t.Error("a call past the limit reached the tool")
			return mcp.NewToolResultText("ran"), nil
		})
	r := g.run(t, Options{MaxChanges: 2})

	for _, name := range []string{"read", "write", "read", "write", "read"} {
		if said, failed := do(r, Call, `{"name":"`+name+`"}`); failed {
			t.Fatalf("%s: %s", name, said)
		}
	}
	for _, name := range []string{"write", "unmarked"} {
		said, failed := do(r, Call, `{"name":"`+name+`"}`)
		if !failed || !strings.Contains(said, "at most 2 changes") {
			t.Errorf("%s past the limit: failed=%v %q", name, failed, said)
		}
	}
	if said, failed := do(r, Call, `{"name":"read"}`); failed {
		t.Errorf("reading stays allowed: %s", said)
	}
	if g.called("write") != 2 || g.called("read") != 4 {
		t.Errorf("calls: %v", g.calls)
	}
}

func TestAToolThatWasNeverListedIsRefused(t *testing.T) {
	g := newGateway()
	g.add("echo", "Echo", anObject, true)
	r := g.run(t, Options{})
	do(r, Find, `{}`)
	said, failed := do(r, Call, `{"name":"delete_all"}`)
	if !failed || !strings.Contains(said, `there is no tool "delete_all"`) {
		t.Fatalf("failed=%v %q", failed, said)
	}
	if g.called("echo") != 0 {
		t.Errorf("calls: %v", g.calls)
	}
}

func TestACallAfterCloseIsRefused(t *testing.T) {
	g := newGateway()
	g.add("echo", "Echo", anObject, true)
	r := g.run(t, Options{})
	do(r, Find, `{}`)
	r.Close()
	said, failed := do(r, Call, `{"name":"echo"}`)
	if !failed || said != "the request has ended" || g.called("echo") != 0 {
		t.Fatalf("failed=%v %q", failed, said)
	}
}
