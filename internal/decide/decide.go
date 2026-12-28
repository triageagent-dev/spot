// Package decide asks a decision model: a small model that answers a yes/no question
// about a text with how likely the yes is, and names what the text is about. It costs
// about a thousand tokens and holds no conversation.
package decide

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Model speaks the Gemini Decisions API's format, the one the core's decisions go
// out in. The gateway in front of the model holds its credentials; none is sent here.
type Model struct {
	URL, Name string
	// Bearer, when set, is sent as the bearer: the placeholder the egress
	// replaces with the platform's token of the actor.
	Bearer string
	Client *http.Client

	// What the calls cost since the model was made (Cost).
	calls, input, output *atomic.Int64
}

// New returns a Model for url; name "" takes the Gemini decision model.
func New(url, name string) *Model {
	if name == "" {
		name = "gemini-decision-1"
	}
	return &Model{URL: url, Name: name, Client: &http.Client{Timeout: 20 * time.Second}, calls: &atomic.Int64{}, input: &atomic.Int64{}, output: &atomic.Int64{}}
}

// Cost is the calls made and the tokens they took. A call that did not arrive is
// counted with what was sent: the gateway may have been charged for it.
func (m *Model) Cost() (calls, input, output int64) {
	return m.calls.Load(), m.input.Load(), m.output.Load()
}

// Question is a yes/no question, with what a yes and a no mean.
type Question struct{ Text, Yes, No string }

type question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

// estimate is what a text costs when the answer does not say: a token is about four bytes.
func estimate(n int) int64 { return int64(n+3) / 4 }

// Ask puts q about input to the model, and asks which of kinds (name to description)
// it is mainly about. It returns how likely the yes is, and the kind, "" when the
// model names none that was offered.
func (m *Model) Ask(ctx context.Context, input string, q Question, kinds map[string]string) (float64, string, error) {
	body, err := json.Marshal(map[string]any{
		"model": m.Name,
		"input": input,
		"questions": map[string]question{
			"q0": {Type: "noul", Instructions: q.Text, Criteria: map[string]string{"true_description": q.Yes, "false_description": q.No}},
			"q1": {Type: "choice", Instructions: "What is it mainly about?", Criteria: kinds},
		},
	})
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if m.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+m.Bearer)
	}
	m.calls.Add(1)
	resp, err := m.Client.Do(req)
	if err != nil {
		m.input.Add(estimate(len(body)))
		return 0, "", errors.New("the decision model does not answer")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		// A call the gateway refused (no such actor, too many, the allowance
		// used up) never reached the model and cost nothing.
		if resp.StatusCode/100 == 5 {
			m.input.Add(estimate(len(body)))
		}
		return 0, "", fmt.Errorf("the decision model answered %d: %.200s", resp.StatusCode, strings.TrimSpace(strings.ToValidUTF8(string(raw), "")))
	}
	var out struct {
		Answers map[string]struct {
			Noul   *float64 `json:"noul"`
			Choice string   `json:"choice"`
		} `json:"answers"`
		Usage struct {
			Input       int64 `json:"input_tokens"`
			Output      int64 `json:"output_tokens"`
			TotalInput  int64 `json:"total_input_tokens"`
			TotalOutput int64 `json:"total_output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		m.input.Add(estimate(len(body)))
		return 0, "", fmt.Errorf("the decision model's answer does not read: %w", err)
	}
	in := max(out.Usage.Input, out.Usage.TotalInput)
	if in <= 0 {
		// The answer does not say what the question cost.
		in = estimate(len(body))
	}
	m.input.Add(in)
	m.output.Add(max(out.Usage.Output, out.Usage.TotalOutput, 0))
	yes := out.Answers["q0"].Noul
	if yes == nil {
		return 0, "", errors.New("the decision model's answer has no yes or no")
	}
	// The kind goes on to readers that take it for one of theirs: only one that
	// was offered is taken.
	about := out.Answers["q1"].Choice
	if _, offered := kinds[about]; !offered {
		about = ""
	}
	return *yes, about, nil
}
