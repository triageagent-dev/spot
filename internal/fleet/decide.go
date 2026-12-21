package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// DecisionModel asks a decision model about a computer's change of state
// over the Gemini Decisions API's format (the one the core's decisions go
// out in): the report as text, one yes/no question and one choice. The
// gateway in front of the model holds its credentials; none is sent here.
type DecisionModel struct {
	URL, Model string
	// Bearer, when set, is sent as the bearer: the placeholder the egress
	// replaces with the platform's token of the actor.
	Bearer string
	Client *http.Client
}

// NewDecisionModel returns a DecisionModel for url; model "" takes the
// Gemini decision model.
func NewDecisionModel(url, model string) *DecisionModel {
	if model == "" {
		model = "gemini-decision-1"
	}
	return &DecisionModel{URL: url, Model: model, Client: &http.Client{Timeout: 20 * time.Second}}
}

// decisionKinds is what the model may name as what the change is about.
var decisionKinds = map[string]string{
	"storage":   "A disk or volume: it is filling up, failing or unreadable.",
	"battery":   "The battery: worn, failing or not charging.",
	"hardware":  "Another piece of hardware: memory, processor, graphics, temperature, network adapter.",
	"software":  "A service or program on the computer stopped or does not start.",
	"transient": "A passing state that clears by itself: a restart, an update in progress, a brief load.",
}

type decisionQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

// reportText is the report as the model reads it.
func reportText(prev *Report, cur Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Computer %s", cur.Host)
	if cur.Description != "" {
		fmt.Fprintf(&b, " (%s)", cur.Description)
	}
	if cur.Build != "" {
		fmt.Fprintf(&b, ", system %s", cur.Build)
	}
	b.WriteString(".\nIts parts now, each in the computer's own words:\n")
	for _, p := range cur.Parts {
		ready := "ready"
		if !p.Ready {
			ready = "NOT READY"
		}
		fmt.Fprintf(&b, "- %s %s: %s", p.Kind, p.Name, ready)
		if p.Note != "" {
			fmt.Fprintf(&b, ". %s", strings.Join(strings.Fields(p.Note), " "))
		}
		b.WriteString("\n")
	}
	if prev != nil {
		b.WriteString("Its parts at the report before:\n")
		for _, p := range prev.Parts {
			ready := "ready"
			if !p.Ready {
				ready = "NOT READY"
			}
			fmt.Fprintf(&b, "- %s %s: %s\n", p.Kind, p.Name, ready)
		}
	}
	b.WriteString("The set of parts that are ready changed since its last report.\n")
	return b.String()
}

// Decide implements Decider.
func (d *DecisionModel) Decide(ctx context.Context, prev *Report, cur Report) (Verdict, error) {
	yes, reason, err := d.ask(ctx, reportText(prev, cur), decisionQuestion{Type: "noul",
		Instructions: "Does this computer need a person's attention because of the state it is in now?",
		Criteria: map[string]string{
			"true_description":  "A part is failing, full, worn out or stopped in a way that will not clear by itself, or the person using it will soon be unable to work.",
			"false_description": "Every part is ready, or what is not ready is passing and clears by itself without anyone acting.",
		}})
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Attention: yes >= 0.5, Reason: reason, Model: d.Model}
	var wrong []string
	for _, p := range cur.Parts {
		if !p.Ready {
			wrong = append(wrong, p.Kind+" "+p.Name)
		}
	}
	sort.Strings(wrong)
	v.Summary = fmt.Sprintf("needs attention: %.0f%% likely", yes*100)
	if v.Reason != "" {
		v.Summary += ", about " + v.Reason
	}
	if len(wrong) > 0 {
		v.Summary += "; not ready: " + strings.Join(wrong, ", ")
	}
	return v, nil
}

// ask puts one yes/no question about input to the model, and what it is
// mainly about: how likely the yes is, and the kind.
func (d *DecisionModel) ask(ctx context.Context, input string, q decisionQuestion) (float64, string, error) {
	body, err := json.Marshal(map[string]any{
		"model": d.Model,
		"input": input,
		"questions": map[string]decisionQuestion{
			"q0": q,
			"q1": {Type: "choice", Instructions: "What is it mainly about?", Criteria: decisionKinds},
		},
	})
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if d.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+d.Bearer)
	}
	resp, err := d.Client.Do(req)
	if err != nil {
		return 0, "", errors.New("the decision model does not answer")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("the decision model answered %d: %s", resp.StatusCode, cut(strings.TrimSpace(string(raw)), 200))
	}
	var out struct {
		Answers map[string]struct {
			Noul          *float64           `json:"noul"`
			Choice        string             `json:"choice"`
			Probabilities map[string]float64 `json:"probabilities"`
		} `json:"answers"`
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, "", fmt.Errorf("the decision model's answer does not read: %w", err)
	}
	yes := out.Answers["q0"].Noul
	if yes == nil {
		return 0, "", errors.New("the decision model's answer has no yes or no")
	}
	return *yes, out.Answers["q1"].Choice, nil
}
