package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/triageagent-dev/spot/internal/llm"
	"github.com/triageagent-dev/spot/internal/tools"
)

// fakeTools is a Toolbox with canned tools and the real built-in behaviour of
// tools.Registry, so the loop is tested against what the supervisor reads.
type fakeTools struct {
	mu      sync.Mutex
	reg     *tools.Registry
	defs    []llm.ToolDef
	listErr error
	down    []string
	results map[string]string // tool name -> content; "!"-prefixed = error
	calls   []string
	inputs  []string
	onCall  func(name string)

	notesRead bool
}

func newFakeTools() *fakeTools {
	return &fakeTools{
		reg:     tools.New(tools.Options{Core: tools.Server{Name: "core"}}),
		defs:    []llm.ToolDef{{Name: "core__list_open_issues", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		results: map[string]string{"core__list_open_issues": `{"issues":[]}`},
	}
}

func (f *fakeTools) Begin() { f.reg.Begin() }
func (f *fakeTools) End()   { f.reg.End() }

// NotesRead is the toolbox's hook for a turn whose notes the supervisor read.
func (f *fakeTools) NotesRead() { f.notesRead = true }
func (f *fakeTools) List(context.Context) ([]llm.ToolDef, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.defs, nil
}
func (f *fakeTools) Down() []string             { return f.down }
func (f *fakeTools) Schedule() *ScheduleRequest { return f.reg.Schedule() }
func (f *fakeTools) Finished() (string, bool)   { return f.reg.Finished() }
func (f *fakeTools) Call(ctx context.Context, name string, in json.RawMessage) (string, bool) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	f.inputs = append(f.inputs, string(in))
	cb := f.onCall
	f.mu.Unlock()
	if cb != nil {
		cb(name)
	}
	if name == tools.ScheduleNext || name == tools.Finish {
		return f.reg.Call(ctx, name, in)
	}
	r, ok := f.results[name]
	if !ok {
		return "unknown tool", true
	}
	if strings.HasPrefix(r, "!") {
		return r[1:], true
	}
	return r, false
}

func newAgent(l llm.Client, ft *fakeTools, mut func(*Options)) *Agent {
	o := Options{LLM: l, Tools: ft, System: []string{"the instruction"}, Model: "claude-x", Effort: "medium", MaxSteps: 10, Timeout: 20 * time.Second}
	if mut != nil {
		mut(&o)
	}
	return New(o)
}

var u = llm.Usage{Input: 100, Output: 10, CacheRead: 1000, CacheWrite: 50}

func TestMultiStepTurnWithToolsScheduleAndFinish(t *testing.T) {
	ft := newFakeTools()
	f := llm.NewFake(
		llm.ToolUse(u, llm.Call{Name: "core__list_open_issues", Input: `{"limit":15}`}, llm.Call{Name: "core__list_open_issues"}),
		llm.ToolUse(u, llm.Call{Name: "schedule_next", Input: `{"after":"15m","why":"check the rollout"}`}),
		llm.ToolUse(u, llm.Call{Name: "finish", Input: `{"summary":"all quiet"}`}),
	)
	res := newAgent(f, ft, nil).Run(context.Background(), Turn{Reason: "tick", Prompt: "Wake reason: tick"})

	if res.Failed || res.Err != nil || res.StepsExhausted || res.TimedOut || res.CoreDown {
		t.Fatalf("result: %+v", res)
	}
	if res.Steps != 3 || res.ToolCalls != 4 || res.Summary != "all quiet" {
		t.Errorf("steps %d calls %d summary %q", res.Steps, res.ToolCalls, res.Summary)
	}
	if res.Next == nil || res.Next.After != "15m" || res.Next.Why != "check the rollout" {
		t.Errorf("next: %+v", res.Next)
	}
	if want := (llm.Usage{Input: 300, Output: 30, CacheRead: 3000, CacheWrite: 150}); res.Usage != want {
		t.Errorf("usage: %+v", res.Usage)
	}
	if res.ContextTokens != 1150 || res.Model != "fake-model" {
		t.Errorf("context %d model %q", res.ContextTokens, res.Model)
	}
	if f.Left() != 0 {
		t.Errorf("unused steps: %d", f.Left())
	}

	reqs := f.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests: %d", len(reqs))
	}
	first := reqs[0]
	if len(first.System) != 1 || first.System[0] != "the instruction" || first.Effort != "medium" || len(first.Tools) != 1 {
		t.Errorf("first request: %+v", first)
	}
	if got := first.Messages[0].Content[0].Text; !strings.HasPrefix(got, "Wake reason: tick") || !strings.Contains(got, "at most 10 model steps") {
		t.Errorf("first message: %q", got)
	}
	// Step 2 carries the assistant message and ONE user message with BOTH results.
	second := reqs[1].Messages
	if len(second) != 3 || second[1].Role != llm.RoleAssistant || second[2].Role != llm.RoleUser {
		t.Fatalf("second request messages: %+v", second)
	}
	rs := second[2].Content
	if len(rs) != 2 || rs[0].Kind != llm.KindToolResult || rs[1].Kind != llm.KindToolResult ||
		rs[0].ToolUseID != "toolu_a" || rs[1].ToolUseID != "toolu_b" || rs[0].Content != `{"issues":[]}` {
		t.Errorf("tool results: %+v", rs)
	}
	if ft.inputs[0] != `{"limit":15}` || ft.inputs[1] != `{}` {
		t.Errorf("tool inputs: %v", ft.inputs)
	}
	// The system prompt and the tools do not change between steps.
	if fmt.Sprint(reqs[2].System, reqs[2].Tools) != fmt.Sprint(first.System, first.Tools) {
		t.Error("the cached prefix changed between steps")
	}
}

func TestEndTurnWithoutFinishNeedsNoSchedule(t *testing.T) {
	f := llm.NewFake(llm.EndTurn("nothing to do", u))
	res := newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || res.Steps != 1 || res.Text != "nothing to do" || res.Next != nil || res.Summary != "" {
		t.Errorf("%+v", res)
	}
}

func TestToolErrorsGoBackToTheModel(t *testing.T) {
	ft := newFakeTools()
	ft.results["core__get_pods"] = "!forbidden"
	f := llm.NewFake(llm.ToolUse(u, llm.Call{Name: "core__get_pods"}, llm.Call{Name: "core__nope"}), llm.EndTurn("ok", u))
	res := newAgent(f, ft, nil).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed {
		t.Fatalf("a tool error must not fail the turn: %+v", res)
	}
	rs := f.Requests()[1].Messages[2].Content
	if !rs[0].IsError || rs[0].Content != "forbidden" || !rs[1].IsError {
		t.Errorf("results: %+v", rs)
	}
}

func TestInvalidToolInputIsAnErrorResult(t *testing.T) {
	ft := newFakeTools()
	f := llm.NewFake(
		llm.Step{Response: llm.Response{StopReason: llm.StopToolUse, Content: []llm.Block{{Kind: llm.KindToolUse, ID: "t1", Name: "core__list_open_issues", Input: json.RawMessage(`{"limit":`)}}}},
		llm.EndTurn("ok", u))
	res := newAgent(f, ft, nil).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || len(ft.calls) != 0 {
		t.Errorf("calls %v result %+v", ft.calls, res)
	}
	if rs := f.Requests()[1].Messages[2].Content; !rs[0].IsError {
		t.Errorf("results: %+v", rs)
	}
}

func TestStepsExhaustedIsNotAFailure(t *testing.T) {
	var steps []llm.Step
	for i := 0; i < 5; i++ {
		steps = append(steps, llm.ToolUse(u, llm.Call{Name: "core__list_open_issues"}))
	}
	f := llm.NewFake(steps...)
	res := newAgent(f, newFakeTools(), func(o *Options) { o.MaxSteps = 3 }).Run(context.Background(), Turn{Prompt: "p"})
	if !res.StepsExhausted || res.Failed || res.Err != nil || res.Steps != 3 || res.ToolCalls != 3 {
		t.Errorf("%+v", res)
	}
	if len(f.Requests()) != 3 {
		t.Errorf("requests: %d", len(f.Requests()))
	}
}

func TestRefusalEndsTheTurnFailedWithItsCategory(t *testing.T) {
	f := llm.NewFake(llm.Step{Response: llm.Response{StopReason: llm.StopRefusal, RefusalCategory: "cyber", Usage: u}})
	res := newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	if !res.Failed || res.Err == nil || !strings.Contains(res.Err.Error(), "cyber") || res.Steps != 1 || res.Usage.Output != 10 {
		t.Errorf("%+v", res)
	}
}

func TestMaxTokensContinuesOnceThenFails(t *testing.T) {
	f := llm.NewFake(
		llm.Step{Response: llm.Response{StopReason: llm.StopMaxTokens, Usage: u, Content: []llm.Block{
			llm.Text("part one"), {Kind: llm.KindToolUse, ID: "cut", Name: "core__list_open_issues", Input: json.RawMessage(`{}`)}}}},
		llm.EndTurn("part two", u))
	res := newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || res.Steps != 2 || res.Text != "part two" {
		t.Fatalf("%+v", res)
	}
	msgs := f.Requests()[1].Messages
	if len(msgs) != 3 || msgs[2].Content[0].Text != "continue" {
		t.Fatalf("messages: %+v", msgs)
	}
	for _, b := range msgs[1].Content {
		if b.Kind == llm.KindToolUse {
			t.Error("a tool call cut at the cap must not be sent back")
		}
	}

	f = llm.NewFake(llm.Stopped(llm.StopMaxTokens, "a", u), llm.Stopped(llm.StopMaxTokens, "b", u), llm.EndTurn("never", u))
	res = newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	if !res.Failed || res.Steps != 2 || f.Left() != 1 {
		t.Errorf("a second cut must fail the turn: %+v", res)
	}
}

func TestPauseTurnIsResentOnce(t *testing.T) {
	f := llm.NewFake(llm.Stopped(llm.StopPauseTurn, "thinking", u), llm.EndTurn("done", u))
	res := newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || res.Steps != 2 {
		t.Errorf("%+v", res)
	}
	if m := f.Requests()[1].Messages; len(m) != 2 || m[1].Role != llm.RoleAssistant {
		t.Errorf("a paused turn is resent with the assistant message last: %+v", m)
	}
	f = llm.NewFake(llm.Stopped(llm.StopPauseTurn, "a", u), llm.Stopped(llm.StopPauseTurn, "b", u))
	if res = newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"}); !res.Failed {
		t.Errorf("a second pause fails: %+v", res)
	}
}

func TestCoreDownFailsTheTurnWithoutAModelCall(t *testing.T) {
	ft := newFakeTools()
	ft.listErr = fmt.Errorf("%w: connection refused", tools.ErrCoreDown)
	f := llm.NewFake(llm.EndTurn("x", u))
	res := newAgent(f, ft, nil).Run(context.Background(), Turn{Prompt: "p"})
	if !res.CoreDown || !res.Failed || res.Err == nil || res.Steps != 0 || len(f.Requests()) != 0 {
		t.Errorf("%+v", res)
	}
}

func TestDownConnectorsAreNamedInThePrompt(t *testing.T) {
	ft := newFakeTools()
	ft.down = []string{"example-kube"}
	f := llm.NewFake(llm.EndTurn("x", u))
	newAgent(f, ft, nil).Run(context.Background(), Turn{Prompt: "p"})
	if got := f.Requests()[0].Messages[0].Content[0].Text; !strings.Contains(got, "example-kube") || !strings.Contains(got, "could not be reached") {
		t.Errorf("prompt: %q", got)
	}
}

func TestAuthFailureIsFlagged(t *testing.T) {
	for _, status := range []int{401, 403} {
		f := llm.NewFake(llm.Step{Err: &llm.APIError{Status: status}})
		res := newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
		if !res.AuthFailed || !res.Failed {
			t.Errorf("%d: %+v", status, res)
		}
	}
	f := llm.NewFake(llm.Step{Err: &llm.APIError{Status: 529}})
	res := newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	if res.AuthFailed || !res.Failed {
		t.Errorf("%+v", res)
	}
}

func TestTimeoutAndShutdown(t *testing.T) {
	f := llm.NewFake(llm.Step{Hang: true})
	res := newAgent(f, newFakeTools(), func(o *Options) { o.Timeout = 50 * time.Millisecond }).Run(context.Background(), Turn{Prompt: "p"})
	if !res.TimedOut || !res.Failed || res.Canceled {
		t.Errorf("timeout: %+v", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	f = llm.NewFake(llm.Step{Hang: true})
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	res = newAgent(f, newFakeTools(), nil).Run(ctx, Turn{Prompt: "p"})
	if !res.Canceled || res.TimedOut || res.Failed {
		t.Errorf("shutdown: %+v", res)
	}
}

func TestThinkingBlocksGoBackWithTheToolResults(t *testing.T) {
	f := llm.NewFake(
		llm.Step{Response: llm.Response{StopReason: llm.StopToolUse, Usage: u, Content: []llm.Block{
			{Kind: llm.KindThinking, Thinking: "hm", Signature: "sig"},
			{Kind: llm.KindToolUse, ID: "t1", Name: "core__list_open_issues", Input: json.RawMessage(`{}`)}}}},
		llm.EndTurn("ok", u))
	newAgent(f, newFakeTools(), nil).Run(context.Background(), Turn{Prompt: "p"})
	as := f.Requests()[1].Messages[1].Content
	if as[0].Kind != llm.KindThinking || as[0].Signature != "sig" {
		t.Errorf("assistant message: %+v", as)
	}
}

func TestInjectedMessageReachesTheNextStep(t *testing.T) {
	ft := newFakeTools()
	ag := (*Agent)(nil)
	ft.onCall = func(string) {
		if !ag.Inject("Someone wrote to you") {
			t.Error("a running turn takes a message")
		}
	}
	f := llm.NewFake(llm.ToolUse(u, llm.Call{Name: "core__list_open_issues"}), llm.EndTurn("ok", u))
	ag = newAgent(f, ft, nil)
	res := ag.Run(context.Background(), Turn{Prompt: "p"})
	rs := f.Requests()[1].Messages[2].Content
	if len(rs) != 2 || rs[0].Kind != llm.KindToolResult || rs[1].Kind != llm.KindText || rs[1].Text != "Someone wrote to you" {
		t.Errorf("tool results come first, then the message: %+v", rs)
	}
	if len(res.Undelivered) != 0 {
		t.Errorf("undelivered: %v", res.Undelivered)
	}
	if ag.Inject("late") {
		t.Error("no turn is running: the message is refused")
	}
}

func TestInjectedMessageBeforeEndTurnKeepsTheTurnGoing(t *testing.T) {
	var ag *Agent
	f := llm.NewFake(llm.EndTurn("done", u), llm.EndTurn("answered", u))
	ft := newFakeTools()
	ag = newAgent(&injectingLLM{Fake: f, ag: ag, at: 1, text: "Someone wrote to you"}, ft, nil)
	ag.o.LLM.(*injectingLLM).ag = ag
	res := ag.Run(context.Background(), Turn{Prompt: "p"})
	if res.Steps != 2 || res.Text != "answered" {
		t.Errorf("%+v", res)
	}
	last := f.Requests()[1].Messages
	if last[len(last)-1].Role != llm.RoleUser || last[len(last)-1].Content[0].Text != "Someone wrote to you" {
		t.Errorf("messages: %+v", last)
	}
}

// injectingLLM injects a message while request number at is being answered.
type injectingLLM struct {
	*llm.Fake
	ag   *Agent
	at   int
	n    int
	text string
}

func (i *injectingLLM) Complete(ctx context.Context, r llm.Request) (llm.Response, error) {
	i.n++
	if i.n == i.at {
		i.ag.Inject(i.text)
	}
	return i.Fake.Complete(ctx, r)
}

func TestMessageLeftOverWhenTheTurnFailsIsReturned(t *testing.T) {
	var ag *Agent
	f := llm.NewFake(llm.Step{Err: errors.New("boom")})
	ag = newAgent(&injectingLLM{Fake: f, at: 1, text: "Someone wrote to you"}, newFakeTools(), nil)
	ag.o.LLM.(*injectingLLM).ag = ag
	res := ag.Run(context.Background(), Turn{Prompt: "p"})
	if !res.Failed || len(res.Undelivered) != 1 || res.Undelivered[0] != "Someone wrote to you" {
		t.Errorf("%+v", res)
	}
}

func TestToolCallsPastTheCapAreRefusedAndTheModelWrapsUp(t *testing.T) {
	ft := newFakeTools()
	call := llm.Call{Name: "core__list_open_issues"}
	f := llm.NewFake(
		llm.ToolUse(u, call, call),
		llm.ToolUse(u, call, call, call),
		llm.EndTurn("done", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 3 }).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || res.ToolLimit || res.Steps != 3 || res.ToolCalls != 3 || len(ft.calls) != 3 {
		t.Fatalf("calls %v result %+v", ft.calls, res)
	}
	rs := f.Requests()[2].Messages[4].Content
	if len(rs) != 3 || rs[0].IsError || !rs[1].IsError || !rs[2].IsError || !strings.Contains(rs[1].Content, "not run") || !strings.Contains(rs[1].Content, "3 tool calls") {
		t.Errorf("results: %+v", rs)
	}
	if first := f.Requests()[0].Messages[0].Content[0].Text; !strings.Contains(first, "40 model steps and 3 tool calls") && !strings.Contains(first, "10 model steps and 3 tool calls") {
		t.Errorf("the first message does not say the cap: %q", first)
	}
}

func TestAModelThatKeepsCallingToolsAfterTheCapEndsTheTurn(t *testing.T) {
	ft := newFakeTools()
	call := llm.Call{Name: "core__list_open_issues"}
	f := llm.NewFake(llm.ToolUse(u, call, call), llm.ToolUse(u, call), llm.ToolUse(u, call), llm.EndTurn("never", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 2 }).Run(context.Background(), Turn{Prompt: "p"})
	if !res.ToolLimit || res.Failed || res.Err != nil || res.Steps != 3 || len(ft.calls) != 2 {
		t.Errorf("calls %v result %+v", ft.calls, res)
	}
}

func TestToolCallsPastTheTokenCapAreRefusedAndTheModelWrapsUp(t *testing.T) {
	ft := newFakeTools()
	call := llm.Call{Name: "core__list_open_issues"}
	// u bills 160 per step: the cap of 300 is passed by the second step.
	f := llm.NewFake(
		llm.ToolUse(u, call),
		llm.ToolUse(u, call, call),
		llm.EndTurn("done", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 20; o.MaxTurnTokens = 300 }).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || res.ToolLimit || res.Steps != 3 || res.ToolCalls != 1 || len(ft.calls) != 1 {
		t.Fatalf("calls %v result %+v", ft.calls, res)
	}
	rs := f.Requests()[2].Messages[4].Content
	if len(rs) != 2 || !rs[0].IsError || !strings.Contains(rs[0].Content, "not run") || !strings.Contains(rs[0].Content, "token budget") {
		t.Errorf("results: %+v", rs)
	}
	if first := f.Requests()[0].Messages[0].Content[0].Text; !strings.Contains(first, "also ends at about") {
		t.Errorf("the first message does not say the token cap: %q", first)
	}
}

func TestAModelThatKeepsCallingToolsAfterTheTokenCapEndsTheTurn(t *testing.T) {
	ft := newFakeTools()
	call := llm.Call{Name: "core__list_open_issues"}
	f := llm.NewFake(llm.ToolUse(u, call), llm.ToolUse(u, call), llm.ToolUse(u, call), llm.EndTurn("never", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 20; o.MaxTurnTokens = 100 }).Run(context.Background(), Turn{Prompt: "p"})
	if !res.ToolLimit || !res.TokenLimit || res.Failed || res.Err != nil || len(ft.calls) != 0 {
		t.Errorf("calls %v result %+v", ft.calls, res)
	}
}

// A turn past its token cap still sends the answer to an open request: the
// work is done, and without this nobody is told until another turn.
func TestPastTheTokenCapTheAnswerToARequestStillGoes(t *testing.T) {
	ft := newFakeTools()
	ft.results["core__say_in_workspace"] = "posted"
	read := llm.Call{Name: "core__list_open_issues"}
	answer := llm.Call{Name: "core__say_in_workspace", Input: `{"room":"bus","reply_to":"$ask","body":"found"}`}
	f := llm.NewFake(
		llm.ToolUse(u, read), // 160 billed: under the cap of 100 only before this step
		llm.ToolUse(u, answer, llm.Call{Name: "finish", Input: `{"summary":"answered"}`}),
		llm.EndTurn("never", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxTurnTokens = 100 }).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || res.TokenLimit || res.Summary != "answered" {
		t.Fatalf("result %+v", res)
	}
	if !slices.Equal(ft.calls, []string{"core__say_in_workspace", "finish"}) {
		t.Fatalf("the read is refused and the answer goes: %v", ft.calls)
	}
	if rs := f.Requests()[1].Messages[2].Content; !strings.Contains(rs[0].Content, "reply_to") {
		t.Errorf("the model is not told its answer still goes: %q", rs[0].Content)
	}
}

func TestPastTheCapOneAnswerGoesAndNothingElse(t *testing.T) {
	ft := newFakeTools()
	ft.results["core__say_in_workspace"] = "posted"
	read := llm.Call{Name: "core__list_open_issues"}
	answer := llm.Call{Name: "core__say_in_workspace", Input: `{"reply_to":"$ask"}`}
	other := llm.Call{Name: "core__say_in_workspace", Input: `{"body":"more news"}`}
	f := llm.NewFake(llm.ToolUse(u, read), llm.ToolUse(u, other), llm.ToolUse(u, other), llm.EndTurn("never", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 1 }).Run(context.Background(), Turn{Prompt: "p"})
	// The post that answers nothing is refused and, asked for after the model
	// was told, ends the turn.
	if !res.ToolLimit || !slices.Equal(ft.calls, []string{"core__list_open_issues"}) {
		t.Fatalf("calls %v result %+v", ft.calls, res)
	}

	ft = newFakeTools()
	ft.results["core__say_in_workspace"] = "posted"
	f = llm.NewFake(llm.ToolUse(u, read), llm.ToolUse(u, answer), llm.ToolUse(u, answer), llm.EndTurn("never", u))
	res = newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 1 }).Run(context.Background(), Turn{Prompt: "p"})
	if res.Failed || !slices.Equal(ft.calls, []string{"core__list_open_issues", "core__say_in_workspace"}) {
		t.Fatalf("a second answer ran: calls %v result %+v", ft.calls, res)
	}
	if rs := f.Requests()[3].Messages[6].Content; !rs[0].IsError || !strings.Contains(rs[0].Content, "not run") {
		t.Errorf("a second answer is refused: %+v", rs)
	}
}

func TestPastTheCapAnAnswerThatDidNotGoIsTriedOnceMore(t *testing.T) {
	ft := newFakeTools()
	ft.results["core__say_in_workspace"] = "!not sent: reply_to must be the id of the request"
	read := llm.Call{Name: "core__list_open_issues"}
	answer := llm.Call{Name: "core__say_in_workspace", Input: `{"reply_to":"$wrong"}`}
	finish := llm.Call{Name: "finish", Input: `{"summary":"done"}`}
	f := llm.NewFake(llm.ToolUse(u, read), llm.ToolUse(u, answer, finish), llm.ToolUse(u, answer, finish), llm.EndTurn("never", u))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 1 }).Run(context.Background(), Turn{Prompt: "p"})
	if res.Summary != "done" || res.Steps != 3 {
		t.Fatalf("the turn must not end on the first answer that did not go: %+v", res)
	}
	want := []string{"core__list_open_issues", "core__say_in_workspace", "core__say_in_workspace", "finish"}
	if !slices.Equal(ft.calls, want) {
		t.Fatalf("calls %v", ft.calls)
	}
}

func TestFinishAndScheduleAreNeverRefusedAtTheCap(t *testing.T) {
	ft := newFakeTools()
	call := llm.Call{Name: "core__list_open_issues"}
	f := llm.NewFake(
		llm.ToolUse(u, call),
		llm.ToolUse(u, call,
			llm.Call{Name: "schedule_next", Input: `{"after":"15m","why":"w"}`},
			llm.Call{Name: "finish", Input: `{"summary":"wrapped up"}`}))
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 1 }).Run(context.Background(), Turn{Prompt: "p"})
	sum, ok := ft.Finished()
	if res.Failed || res.ToolLimit || !ok || sum != "wrapped up" || res.Next == nil {
		t.Errorf("finished=%v %q result %+v", ok, sum, res)
	}
}

func TestFinishInTheStepOfAHeldPostDoesNotEndTheTurn(t *testing.T) {
	ft := newFakeTools()
	ft.defs = append(ft.defs, llm.ToolDef{Name: "core__say_in_workspace", InputSchema: json.RawMessage(`{"type":"object"}`)})
	ft.results["core__say_in_workspace"] = "!not run: read what the core holds first. Call get_memory_context, then call this again."
	f := llm.NewFake(
		// The model posts and finishes in one step; the post is held back.
		llm.ToolUse(u, llm.Call{Name: "core__say_in_workspace"}, llm.Call{Name: "schedule_next", Input: `{"after":"15m"}`}, llm.Call{Name: "finish", Input: `{"summary":"told them"}`}),
		// It reads, posts again and finishes.
		llm.ToolUse(u, llm.Call{Name: "core__list_open_issues"}),
		llm.ToolUse(u, llm.Call{Name: "finish", Input: `{"summary":"posted"}`}),
	)
	ft.onCall = func(name string) {
		if name == "core__list_open_issues" {
			ft.mu.Lock()
			ft.results["core__say_in_workspace"] = "posted"
			ft.mu.Unlock()
		}
	}
	res := newAgent(f, ft, nil).Run(context.Background(), Turn{Reason: "human", Prompt: "Wake reason: human"})
	if res.Failed || res.Summary != "posted" || res.Steps != 3 {
		t.Fatalf("the turn ended on a post that did not run: %+v", res)
	}
	reqs := f.Requests()
	var told bool
	for _, b := range reqs[1].Messages[len(reqs[1].Messages)-1].Content {
		if strings.Contains(b.Content, "not finished") {
			told = true
		}
	}
	if !told {
		t.Errorf("the model was not told its finish was held: %+v", reqs[1].Messages[len(reqs[1].Messages)-1])
	}
}

func TestFinishAfterTheCapStillEndsTheTurn(t *testing.T) {
	ft := newFakeTools()
	f := llm.NewFake(
		llm.ToolUse(u, llm.Call{Name: "core__list_open_issues"}, llm.Call{Name: "core__list_open_issues"}, llm.Call{Name: "finish", Input: `{"summary":"stopped at the cap"}`}),
	)
	res := newAgent(f, ft, func(o *Options) { o.MaxToolCalls = 1 }).Run(context.Background(), Turn{Reason: "tick", Prompt: "Wake reason: tick"})
	if res.Summary != "stopped at the cap" {
		t.Fatalf("a cap refusal is not a gate: %+v", res)
	}
}

func TestOldToolResultsAreCutButTheRecentOnesAreWhole(t *testing.T) {
	big := strings.Repeat("x", 4000)
	fenced := "<data id=ABC from=core__list_open_issues>\n" + big + "\n</data id=ABC>"
	var msgs []llm.Message
	for i := 0; i < 4; i++ {
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Content: []llm.Block{{Kind: llm.KindText, Text: "step"}}},
			llm.Message{Role: llm.RoleUser, Content: []llm.Block{llm.ToolResult(fmt.Sprintf("t%d", i), fenced, false), llm.ToolResult(fmt.Sprintf("s%d", i), "short", false)}})
	}
	elideOld(msgs)
	for i, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		got := m.Content[0].Content
		recent := i >= len(msgs)-4 // the last two result messages
		if recent && got != fenced {
			t.Errorf("message %d: a recent result was cut", i)
		}
		if !recent {
			if len(got) >= 1200 || !strings.Contains(got, "[elided: ") || !strings.HasSuffix(got, "</data id=ABC>") {
				t.Errorf("message %d: an old result was not cut and closed: %d bytes, %q", i, len(got), got[len(got)-40:])
			}
		}
		if m.Content[1].Content != "short" {
			t.Errorf("message %d: a short result was touched", i)
		}
	}
	before := msgs[1].Content[0].Content
	elideOld(msgs)
	if msgs[1].Content[0].Content != before {
		t.Error("cutting twice changed the result again")
	}
}

// A run is visible as one line per model request and tool call: names and
// numbers, never what was asked or answered.
func TestTheTraceHasOneLinePerStepAndHoldsNoContent(t *testing.T) {
	ft := newFakeTools()
	f := llm.NewFake(
		llm.ToolUse(u, llm.Call{Name: "core__list_open_issues", Input: `{"limit":15,"secret":"argument-text"}`}),
		llm.ToolUse(u, llm.Call{Name: "finish", Input: `{"summary":"summary-text"}`}),
	)
	res := newAgent(f, ft, nil).Run(context.Background(), Turn{Reason: "tick", Prompt: "p"})
	var kinds, names []string
	for _, s := range res.Trace {
		kinds = append(kinds, s.Kind)
		names = append(names, s.Name)
		if s.Kind == "model" && s.Tokens != u.Billable() {
			t.Errorf("a model line carries the billable tokens of its request: %+v", s)
		}
		if s.Kind == "tool" && s.Tokens != 0 {
			t.Errorf("a tool line has no tokens: %+v", s)
		}
		if strings.Contains(fmt.Sprint(s), "argument-text") || strings.Contains(fmt.Sprint(s), "summary-text") || strings.Contains(fmt.Sprint(s), `{"issues"`) {
			t.Errorf("the trace holds content: %+v", s)
		}
	}
	if got := strings.Join(kinds, ","); got != "model,tool,model,tool" {
		t.Fatalf("kinds: %s (%+v)", got, res.Trace)
	}
	if names[1] != "core__list_open_issues" || names[3] != "finish" || names[0] != "fake-model" {
		t.Errorf("names: %v", names)
	}
}

func TestATraceOfMoreThanFortyLinesKeepsTheFirstThirtyNineAndSaysHowManyWereCut(t *testing.T) {
	ft := newFakeTools()
	var steps []llm.Step
	for i := 0; i < 25; i++ {
		steps = append(steps, llm.ToolUse(u, llm.Call{Name: "core__list_open_issues"}))
	}
	steps = append(steps, llm.ToolUse(u, llm.Call{Name: "finish", Input: `{"summary":"x"}`}))
	res := newAgent(llm.NewFake(steps...), ft, func(o *Options) { o.MaxSteps, o.MaxToolCalls = 60, 100 }).Run(context.Background(), Turn{Prompt: "p"})
	// 26 steps: 52 lines in all.
	if len(res.Trace) != MaxTrace {
		t.Fatalf("lines: %d", len(res.Trace))
	}
	last := res.Trace[MaxTrace-1]
	if last.Kind != "cut" || last.Name != "13 cut" {
		t.Errorf("last line: %+v", last)
	}
	if res.Trace[0].Kind != "model" || res.Trace[MaxTrace-2].Kind == "cut" {
		t.Errorf("the first 39 are kept: %+v", res.Trace[:3])
	}
}

func TestATurnWhoseNotesWereReadTellsTheToolbox(t *testing.T) {
	for _, read := range []bool{true, false} {
		ft := newFakeTools()
		f := llm.NewFake(llm.EndTurn("nothing to do", u))
		newAgent(f, ft, nil).Run(context.Background(), Turn{Prompt: "p", NotesRead: read})
		if ft.notesRead != read {
			t.Errorf("NotesRead %v reached the toolbox as %v", read, ft.notesRead)
		}
	}
}
