package loopprogram

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/triageagent-dev/spot/internal/agent"
	"github.com/triageagent-dev/spot/internal/llm"
)

// program is a loop in a shell script: it asks about the records as they are, skips
// those that say quiet, and answers with what it was handed.
func program(t *testing.T, version string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "loop")
	script := `#!/bin/sh
case "$1" in
version) echo ` + version + ` ;;
ask) in=$(cat); case "$in" in *broken*) echo "cannot read it" >&2; exit 3 ;; *quiet*) echo '{"skip":"all quiet","own":1}' ;; *) echo '{"name":"q","system":"sys '"$2"'","user":"about '"$in"'","own":7}' ;; esac ;;
read) in=$(cat); printf '{"version":1,"operations":[],"got":%s}' "$in" ;;
esac
`
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil { //nolint:gosec // the test runs it
		t.Fatal(err)
	}
	return p
}

type fakeCore struct {
	records []string // of the passes that are due, in order
	version int
	answers []map[string]json.RawMessage
	passes  []string
	refuse  error
}

func (c *fakeCore) TakeLoopRecords(_ context.Context, version int) (string, []byte, error) {
	c.version = version
	if len(c.answers) == len(c.records) {
		return "", nil, nil
	}
	return "p" + string(rune('1'+len(c.answers))), []byte(c.records[len(c.answers)]), nil
}

func (c *fakeCore) FinishLoopPass(_ context.Context, pass, answer string) (string, int, error) {
	if c.refuse != nil {
		return "", 0, c.refuse
	}
	var a map[string]json.RawMessage
	if err := json.Unmarshal([]byte(answer), &a); err != nil {
		return "", 0, err
	}
	c.answers, c.passes = append(c.answers, a), append(c.passes, pass)
	return "applied " + pass, len(c.records) - len(c.answers), nil
}

type fakeModel struct {
	asked  []llm.Request
	err    error
	refuse bool
}

func (m *fakeModel) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	m.asked = append(m.asked, r)
	if m.refuse {
		return llm.Response{StopReason: llm.StopRefusal, Usage: llm.Usage{Input: 100, Output: 10}}, nil
	}
	return llm.Response{Content: []llm.Block{{Kind: llm.KindThinking, Thinking: "hm"}, llm.Text("sa"), llm.Text("id")}, StopReason: llm.StopEndTurn, Usage: llm.Usage{Input: 100, Output: 10}}, m.err
}

func turner(t *testing.T, c *fakeCore, m *fakeModel, change func(*Options)) *Turner {
	t.Helper()
	o := Options{Program: program(t, "1") + " --flag", Core: c, LLM: m, Model: "m", Release: "v9", Timeout: time.Minute}
	if change != nil {
		change(&o)
	}
	tr, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestAWakeAnswersThePassesThatWait(t *testing.T) {
	c, m := &fakeCore{records: []string{"one", "quiet", "two"}}, &fakeModel{}
	res := turner(t, c, m, nil).Run(context.Background(), agent.Turn{Reason: "manual"})
	if res.Err != nil || res.Failed || res.Steps != 2 || res.Usage.Billable() != 220 || res.Summary != "applied p3" || c.version != 1 {
		t.Fatalf("result %+v, version %d", res, c.version)
	}
	if strings.Join(c.passes, " ") != "p1 p2 p3" || len(m.asked) != 2 {
		t.Fatalf("answered %v with %d questions", c.passes, len(m.asked))
	}
	if q := m.asked[0]; q.System[0] != "sys --flag" || q.Messages[0].Content[0].Text != "about one" || q.MaxTokens != replyTokens || len(q.Tools) != 0 {
		t.Errorf("asked %+v", q)
	}
	var got struct {
		Question struct{ Own int }
		Reply    string
	}
	if err := json.Unmarshal(c.answers[0]["got"], &got); err != nil || got.Question.Own != 7 || got.Reply != "said" {
		t.Errorf("the program was handed %s", c.answers[0]["got"])
	}
	var run struct {
		Spot, Model, Question, Reply string
		InputTokens                  int
	}
	if err := json.Unmarshal(c.answers[0]["run"], &run); err != nil || run.Spot != "v9" || run.Model != "m" || run.Question != "about one" || run.Reply != "said" || run.InputTokens != 100 {
		t.Errorf("the record of the pass is %s", c.answers[0]["run"])
	}
}

func TestAWakeEndsAtItsCap(t *testing.T) {
	c, m := &fakeCore{records: make([]string, 40)}, &fakeModel{}
	res := turner(t, c, m, func(o *Options) { o.MaxTokens = 150 }).Run(context.Background(), agent.Turn{})
	if len(m.asked) != 2 || !res.TokenLimit || res.Failed {
		t.Errorf("%d questions, result %+v", len(m.asked), res)
	}
	c, m = &fakeCore{records: make([]string, 40)}, &fakeModel{}
	if turner(t, c, m, nil).Run(context.Background(), agent.Turn{}); len(m.asked) != maxPasses {
		t.Errorf("%d questions in one wake, want %d", len(m.asked), maxPasses)
	}
}

func TestWhatFailsIsToldAndNothingIsHandedIn(t *testing.T) {
	for name, tc := range map[string]struct {
		records string
		model   error
		core    error
		says    string
		auth    bool
	}{
		"the program":   {records: "broken", says: "cannot read it"},
		"the model":     {records: "one", model: &llm.APIError{Status: 401, Message: "no key"}, says: "no key", auth: true},
		"the core":      {records: "one", core: errors.New("that pass is over"), says: "over"},
		"nothing is up": {records: "", says: ""},
	} {
		c, m := &fakeCore{records: []string{tc.records}, refuse: tc.core}, &fakeModel{err: tc.model}
		if tc.says == "" {
			c.records = nil
		}
		res := turner(t, c, m, nil).Run(context.Background(), agent.Turn{})
		if len(c.answers) != 0 || res.Failed != (tc.says != "") || res.AuthFailed != tc.auth || res.Err != nil && !strings.Contains(res.Err.Error(), tc.says) {
			t.Errorf("%s: result %+v, %d answers", name, res, len(c.answers))
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res := turner(t, &fakeCore{records: []string{"one"}}, &fakeModel{}, nil).Run(ctx, agent.Turn{}); !res.Canceled || res.Failed {
		t.Errorf("a spot that stops: %+v", res)
	}
}

func TestAProgramSaysWhichRecordsItReads(t *testing.T) {
	for _, p := range []string{"", "/no/such/program", program(t, "none"), program(t, "0")} {
		if _, err := New(context.Background(), Options{Program: p}); err == nil {
			t.Errorf("%q was taken", p)
		}
	}
}

// A refusal is paid for, and what comes of it is the program's to say.
func TestARefusalIsCountedAndGoesToTheProgram(t *testing.T) {
	c := &fakeCore{records: []string{"one"}}
	res := turner(t, c, &fakeModel{refuse: true}, nil).Run(context.Background(), agent.Turn{})
	if res.Err != nil || res.Steps != 1 || res.Usage.Billable() != 110 || len(c.answers) != 1 {
		t.Fatalf("result %+v, %d answers", res, len(c.answers))
	}
	var got struct{ Reply *string }
	if err := json.Unmarshal(c.answers[0]["got"], &got); err != nil || got.Reply == nil || *got.Reply != "" {
		t.Errorf("the program was handed %s", c.answers[0]["got"])
	}
}
