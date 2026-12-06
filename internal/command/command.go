// Package command is the turn of a spot with no model: a wake runs one program
// to its end. The spot joins the core, sleeps and wakes as any spot does; only
// what a wake does differs.
package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/triageagent-dev/spot/internal/agent"
)

// tailBytes is how much of the program's output is kept for the wake's summary.
const tailBytes = 200

// Turner runs Argv once per turn. It reads nothing of the turn's prompt: a
// spot with no model has nobody to read it.
type Turner struct {
	Argv []string
	Log  *slog.Logger
}

// New splits line into a program and its arguments at spaces.
func New(line string, log *slog.Logger) (*Turner, error) {
	argv := strings.Fields(line)
	if len(argv) == 0 {
		return nil, errors.New("command: no program to run")
	}
	return &Turner{Argv: argv, Log: log}, nil
}

// Run runs the program until it ends or ctx does and reports how it went, with
// the end of its output as the summary.
func (t *Turner) Run(ctx context.Context, turn agent.Turn) agent.Result {
	start := time.Now()
	var out tail
	cmd := exec.CommandContext(ctx, t.Argv[0], t.Argv[1:]...)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	res := agent.Result{Model: "none", Duration: time.Since(start), Text: out.String()}
	switch {
	case ctx.Err() != nil:
		res.Canceled = true
	case err != nil:
		res.Failed, res.Err = true, fmt.Errorf("command %s: %w", t.Argv[0], err)
	default:
		res.Summary = strings.TrimSpace(t.Argv[0] + " ended: " + lastLine(out.String()))
	}
	if t.Log != nil {
		t.Log.Info("command turn", "reason", turn.Reason, "program", t.Argv[0], "duration", res.Duration.Round(time.Millisecond), "failed", res.Failed, "canceled", res.Canceled)
	}
	return res
}

// lastLine is the last line of s that is not blank.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// tail keeps the last tailBytes written to it.
type tail struct{ b bytes.Buffer }

func (t *tail) Write(p []byte) (int, error) {
	t.b.Write(p)
	if over := t.b.Len() - tailBytes; over > 0 {
		t.b.Next(over)
	}
	return len(p), nil
}

func (t *tail) String() string { return t.b.String() }
