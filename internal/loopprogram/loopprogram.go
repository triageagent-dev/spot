// Package loopprogram is the turn of a spot whose loop is a program of its own. The
// core gives the workspace's records, the program makes a question of them, the spot
// asks its model, and the program makes the answer of the reply. The spot knows
// neither what the records say nor what the loop thinks of them: a loop is changed by
// another program in the image.
//
// The program is run once for each step, with JSON on its input and output:
//
//	version  nothing in; the version of the records it reads, a number
//	ask      the records in; a Question out
//	read     {"question", "reply"} in; the answer for the core out
package loopprogram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/triageagent-dev/spot/internal/agent"
	"github.com/triageagent-dev/spot/internal/llm"
	"github.com/triageagent-dev/spot/internal/telemetry"
)

const (
	// maxPasses is how many questions one wake answers: a loop that always has
	// another waits for the next wake.
	maxPasses = 12
	// stepTime bounds one step of the program. It only computes.
	stepTime = time.Minute
	// replyTokens is the model's room for a reply when the question names none.
	replyTokens = 8192
	// errBytes is how much of what the program says of a failure is kept.
	errBytes = 400
)

// Core is where the records come from and the answers go.
type Core interface {
	// TakeLoopRecords gives the records of the loop's next pass and the pass's name,
	// an empty name when none is due.
	TakeLoopRecords(ctx context.Context, version int) (pass string, records []byte, err error)
	// FinishLoopPass hands an answer in and says what the core did with it and how many
	// passes wait.
	FinishLoopPass(ctx context.Context, pass, answer string) (applied string, more int, err error)
}

// Question is what the program wants asked. The rest of what it writes is its own, and
// comes back to it with the reply.
type Question struct {
	Skip      string `json:"skip"` // why there is nothing to ask
	Name      string `json:"name"`
	System    string `json:"system"`
	User      string `json:"user"`
	MaxTokens int    `json:"maxTokens"`
}

// Options of a Turner.
type Options struct {
	Program   string // and its arguments, separated by spaces
	Core      Core
	LLM       llm.Client
	Model     string
	Effort    string
	Release   string // of the spot, for the record of a pass
	MaxTokens int64  // billed tokens a wake may use before no further question is asked, 0 for no cap
	Timeout   time.Duration
	Telemetry *telemetry.Provider
	Log       *slog.Logger
}

// Turner answers the passes of a loop that are due.
type Turner struct {
	o       Options
	argv    []string
	version int
}

// New finds out which records the program reads.
func New(ctx context.Context, o Options) (*Turner, error) {
	t := &Turner{o: o, argv: strings.Fields(o.Program)}
	if len(t.argv) == 0 {
		return nil, errors.New("loop program: none is named")
	}
	out, err := t.step(ctx, "version", nil)
	if err != nil {
		return nil, err
	}
	if t.version, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil || t.version < 1 {
		return nil, fmt.Errorf("loop program %s: version says %q, not a number", t.argv[0], out)
	}
	return t, nil
}

// step runs the program for one step. What it writes to its standard error is told
// when it fails.
func (t *Turner) step(ctx context.Context, name string, in []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, stepTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.argv[0], append([]string{name}, t.argv[1:]...)...)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &out, &errOut
	if err := cmd.Run(); err != nil {
		said := strings.TrimSpace(errOut.String())
		return nil, fmt.Errorf("loop program: %s: %w: %s", name, err, said[:min(errBytes, len(said))])
	}
	return out.Bytes(), nil
}

// Run answers the passes that are due, one after the other.
func (t *Turner) Run(parent context.Context, turn agent.Turn) (res agent.Result) {
	start := time.Now()
	ctx := parent
	if t.o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, t.o.Timeout)
		defer cancel()
	}
	ctx, span := t.o.Telemetry.StartTurn(ctx, turn.Reason, turn.Prompt)
	res.Model = t.o.Model
	done := 0
	for ; done < maxPasses; done++ {
		if t.o.MaxTokens > 0 && res.Usage.Billable() >= t.o.MaxTokens {
			res.ToolLimit, res.TokenLimit = true, true
			break
		}
		more, err := t.pass(ctx, span, &res)
		if err != nil {
			res.Err = err
			break
		}
		if !more {
			break
		}
	}
	res.Duration = time.Since(start)
	res.Canceled = parent.Err() != nil
	res.TimedOut = !res.Canceled && errors.Is(ctx.Err(), context.DeadlineExceeded)
	res.Failed = res.Err != nil && !res.Canceled
	res.AuthFailed = llm.IsAuth(res.Err)
	if res.Summary == "" {
		res.Summary = "nothing was due"
	}
	span.End(res.Summary, res.Err)
	if t.o.Telemetry != nil {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer cancel()
		_ = t.o.Telemetry.Flush(fctx)
	}
	if t.o.Log != nil {
		t.o.Log.Info("loop turn", "reason", turn.Reason, "questions", res.Steps, "tokens", res.Usage.Billable(), "duration", res.Duration.Round(time.Millisecond), "result", res.Summary, "err", res.Err)
	}
	return res
}

// pass answers one pass and reports whether another waits.
func (t *Turner) pass(ctx context.Context, span *telemetry.Turn, res *agent.Result) (more bool, err error) {
	name, records, err := t.o.Core.TakeLoopRecords(ctx, t.version)
	if err != nil || name == "" {
		return false, err
	}
	asked, err := t.step(ctx, "ask", records)
	if err != nil {
		return false, err
	}
	var q Question
	if err := json.Unmarshal(asked, &q); err != nil {
		return false, fmt.Errorf("loop program: ask: %w", err)
	}
	run := map[string]any{"spot": t.o.Release, "model": t.o.Model}
	reply := ""
	if q.Skip == "" {
		var u llm.Usage
		if reply, u, err = t.ask(ctx, span, q); err != nil {
			return false, err
		}
		// Counted before anything can fail: it is paid for.
		res.Steps++
		res.Usage, res.ContextTokens = res.Usage.Add(u), u.Input+u.CacheRead+u.CacheWrite
		run["inputTokens"], run["outputTokens"], run["question"], run["reply"] = u.Input+u.CacheRead+u.CacheWrite, u.Output, q.User, reply
	}
	in, err := json.Marshal(map[string]any{"question": json.RawMessage(asked), "reply": reply})
	if err != nil {
		return false, err
	}
	out, err := t.step(ctx, "read", in)
	if err != nil {
		return false, err
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(out, &answer); err != nil {
		return false, fmt.Errorf("loop program: read: %w", err)
	}
	if answer["run"], err = json.Marshal(run); err != nil {
		return false, err
	}
	b, err := json.Marshal(answer)
	if err != nil {
		return false, err
	}
	applied, left, err := t.o.Core.FinishLoopPass(ctx, name, string(b))
	if err != nil {
		return false, err
	}
	res.Summary = applied
	return left > 0, nil
}

func (t *Turner) ask(ctx context.Context, span *telemetry.Turn, q Question) (string, llm.Usage, error) {
	req := llm.Request{System: []string{q.System}, Messages: []llm.Message{llm.UserText(q.User)}, MaxTokens: q.MaxTokens, Effort: t.o.Effort}
	if req.MaxTokens <= 0 {
		req.MaxTokens = replyTokens
	}
	chat := span.Chat(t.o.Model, req)
	resp, err := t.o.LLM.Complete(ctx, req)
	chat.End(resp, err)
	if err != nil {
		return "", llm.Usage{}, fmt.Errorf("%s: %w", q.Name, err)
	}
	var parts []string
	for _, b := range resp.Content {
		if b.Kind == llm.KindText {
			parts = append(parts, b.Text)
		}
	}
	if resp.StopReason == llm.StopRefusal {
		// The program gets no words and says what comes of it.
		if t.o.Log != nil {
			t.o.Log.Warn("the model refused", "question", q.Name, "category", resp.RefusalCategory)
		}
		return "", resp.Usage, nil
	}
	// One reply may come in parts, cut anywhere.
	return strings.Join(parts, ""), resp.Usage, nil
}
