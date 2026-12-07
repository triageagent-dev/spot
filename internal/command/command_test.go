package command

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/triageagent-dev/spot/internal/agent"
)

func TestNewSplitsTheLineAtSpaces(t *testing.T) {
	tr, err := New(" echo  one two ", nil)
	if err != nil || strings.Join(tr.Argv, "|") != "echo|one|two" {
		t.Fatalf("argv = %v, err = %v", tr, err)
	}
}

func TestRunReportsTheEndOfTheOutput(t *testing.T) {
	tr := &Turner{Argv: []string{"sh", "-c", "echo one; echo two"}}
	res := tr.Run(context.Background(), agent.Turn{Reason: "manual"})
	if res.Failed || res.Canceled || !strings.HasSuffix(res.Summary, "two") {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunFailsWhenTheProgramDoes(t *testing.T) {
	tr := &Turner{Argv: []string{"sh", "-c", "exit 3"}}
	if res := tr.Run(context.Background(), agent.Turn{}); !res.Failed || res.Err == nil {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	tr := &Turner{Argv: []string{"sleep", "5"}}
	if res := tr.Run(ctx, agent.Turn{}); !res.Canceled || res.Failed {
		t.Fatalf("result = %+v", res)
	}
}

func TestNewRefusesAnEmptyLine(t *testing.T) {
	if _, err := New("  ", nil); err == nil {
		t.Fatal("an empty command was taken")
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	var tl tail
	_, _ = tl.Write([]byte(strings.Repeat("a", 300) + "end"))
	if s := tl.String(); len(s) != tailBytes || !strings.HasSuffix(s, "end") {
		t.Fatalf("tail = %d bytes", len(s))
	}
}
