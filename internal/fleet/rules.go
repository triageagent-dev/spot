package fleet

import (
	"context"
	"strings"
)

// Rules judges a laptop by its parts, with no model and no tokens: a part
// that is not ready needs attention, of the kind its part names, and a
// laptop's own warning is a forecast of that kind. It is the Decider when no
// decision model is set.
type Rules struct{}

// ruleKinds maps words in a part's kind or name to the kind of problem.
var ruleKinds = []struct{ word, kind string }{
	{"volume", "storage"}, {"disk", "storage"}, {"storage", "storage"}, {"drive", "storage"}, {"ssd", "storage"},
	{"battery", "battery"}, {"power", "battery"},
	{"service", "software"}, {"process", "software"}, {"daemon", "software"}, {"agent", "software"}, {"update", "software"},
}

// ruleKind is the kind of problem a part is, hardware when nothing names it.
func ruleKind(kind, name string) string {
	s := strings.ToLower(kind + " " + name)
	for _, r := range ruleKinds {
		if strings.Contains(s, r.word) {
			return r.kind
		}
	}
	return "hardware"
}

// Decide says a laptop needs attention when a part is not ready, of the
// first such part's kind.
func (Rules) Decide(_ context.Context, _ *Report, cur Report) (Verdict, error) {
	for _, p := range cur.Parts {
		if p.Ready {
			continue
		}
		what := strings.TrimSpace(p.Kind + " " + p.Name)
		if p.Note != "" {
			what += ": " + strings.Join(strings.Fields(p.Note), " ")
		}
		return Verdict{Attention: true, Reason: ruleKind(p.Kind, p.Name), Summary: "not ready: " + cut(what, 200), Model: "rules"}, nil
	}
	return Verdict{Model: "rules"}, nil
}

// Foresee takes a laptop's own warning as it is: it needs attention, of the
// kind of the part it names.
func (Rules) Foresee(_ context.Context, _, _ string, w Warning) (Verdict, error) {
	return Verdict{Attention: true, Reason: ruleKind(w.Kind, w.Part), Summary: "forecast: " + cut(strings.Join(strings.Fields(w.Message), " "), 200), Model: "rules"}, nil
}
