package agent

import (
	"strings"
	"testing"

	"github.com/triageagent-dev/spot/internal/llm"
)

func passTurn(finishFailed bool) []llm.Message {
	use := func(id, name string) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.Block{{Kind: llm.KindToolUse, ID: id, Name: name}}}
	}
	res := func(id, text string, failed bool) llm.Message {
		return llm.Message{Role: llm.RoleUser, Content: []llm.Block{{Kind: llm.KindToolResult, ToolUseID: id, Content: text, IsError: failed}}}
	}
	return []llm.Message{
		llm.UserText("wake"),
		use("1", "get_loop_pass"), res("1", strings.Repeat("m", 600_000), false),
		use("2", "finish_loop_pass"), res("2", "applied", finishFailed),
	}
}

func TestElideHandedBack_APassThatWasTakenIsNotSentAgain(t *testing.T) {
	msgs := passTurn(false)
	elideHandedBack(msgs)
	if n := len(msgs[2].Content[0].Content); n > 2*elideHead {
		t.Fatalf("the material still has %d bytes after its answer was taken", n)
	}
	next := append(msgs, passTurn(false)[1:3]...)
	next[5].Content[0].ID, next[6].Content[0].ToolUseID = "3", "3"
	elideHandedBack(next)
	if n := len(next[6].Content[0].Content); n != 600_000 {
		t.Fatalf("the next pass was cut to %d bytes before it was answered", n)
	}
}

func TestElideHandedBack_ARefusedAnswerKeepsItsMaterial(t *testing.T) {
	msgs := passTurn(true)
	elideHandedBack(msgs)
	if n := len(msgs[2].Content[0].Content); n != 600_000 {
		t.Fatalf("the material was cut to %d bytes although the answer was refused", n)
	}
}
