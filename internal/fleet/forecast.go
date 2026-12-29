package fleet

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/triageagent-dev/spot/internal/decide"
)

// Warning is what a laptop says of itself ahead of a part failing: the
// laptop follows its own readings day by day and warns when their trend
// reaches a limit. A warning does not take a part down, so the report of
// the parts does not carry it.
type Warning struct {
	Part    string `json:"part,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

// WarningsOf reads the warnings of one export's resource.
func WarningsOf(rl *logspb.ResourceLogs) []Warning {
	var out []Warning
	for _, sl := range rl.GetScopeLogs() {
		for _, r := range sl.GetLogRecords() {
			msg := cut(strings.TrimSpace(r.GetBody().GetStringValue()), MaxNote)
			if msg == "" || len(out) >= MaxParts {
				continue
			}
			a := attrs(r.GetAttributes())
			out = append(out, Warning{Part: cut(a[attrPart], MaxName), Kind: cut(a[attrKind], MaxName), Reason: cut(a[attrReason], MaxName), Message: msg})
		}
	}
	return out
}

// Foreseer judges a laptop's warning of itself: whether a person will have
// to act, and what it is about.
type Foreseer interface {
	Foresee(ctx context.Context, host, description string, w Warning) (Verdict, error)
}

// fore is all an instance keeps of a laptop's warning.
type fore struct {
	key uint64 // which part and reason
	// reason is what the laptop gave as the reason, as it gave it (cut to
	// MaxName): it is the laptop's free text and takes no place in Gate.kinds.
	reason string
	// said is what it warned of in its own words, one for each thing (a program
	// that crashes, another one), the newest last, at most maxSaid.
	said []string
	at   int64 // when it was last told, unix seconds
	// calm is the decision model's word that this warning needs no person:
	// the laptop is listed ready while it stands.
	calm bool
}

// maxSaid bounds the sentences kept of one warning.
const maxSaid = 5

// text is the warning for a person: the laptop's words, else its reason.
func (f fore) text() string { return cmp.Or(strings.Join(f.said, "; "), f.reason) }

// saidNow is said with msg in it. A sentence about the same thing, which its
// first word names, takes the place of the last one: its numbers moved on.
func saidNow(said []string, msg string) []string {
	about, _, _ := strings.Cut(msg, " ")
	out := slices.DeleteFunc(slices.Clone(said), func(s string) bool {
		had, _, _ := strings.Cut(s, " ")
		return had == about
	})
	out = append(out, msg)
	return out[max(0, len(out)-maxSaid):]
}

// forecastHolds is how long a warning stands without the laptop repeating
// it; a laptop repeats one that still holds once a day.
const forecastHolds = 72 * time.Hour

func warningKey(w Warning) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(w.Kind + "/" + w.Part + "/" + w.Reason))
	return h.Sum64()
}

// Warn takes one warning of a laptop. The same warning is told to the core
// once in Whole; a laptop a part of which is already not ready is not also
// forecast.
func (g *Gate) Warn(host string, w Warning) {
	if host == "" || w.Message == "" {
		return
	}
	now := g.opts.Now()
	key := warningKey(w)
	g.Warnings.Add(1)
	g.mu.Lock()
	if m, known := g.marks[host]; known && m.bad {
		g.mu.Unlock()
		return
	}
	old, had := g.fores[host]
	if !had && !g.roomLocked(false) {
		g.mu.Unlock()
		return
	}
	same := had && old.key == key
	next := fore{key: key, reason: w.Reason, at: now.Unix(), calm: same && old.calm, said: []string{w.Message}}
	if same {
		next.said = saidNow(old.said, w.Message)
	}
	g.fores[host] = next
	g.dirty = true
	if same && now.Unix()-old.at < int64(g.opts.Whole/time.Second) {
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	g.Forecasts.Add(1)
	j := judged{cur: Report{Host: host, At: now}, warn: &w}
	g.mu.Lock()
	j.owner = g.ownerLocked(host)
	asked := j.owner != "" && g.askPersonLocked(j)
	g.mu.Unlock()
	if asked {
		return
	}
	j.owner = ""
	if _, ok := g.opts.Decide.(Foreseer); ok {
		select {
		case g.judge <- j:
			return
		default:
			g.Unjudged.Add(1)
		}
	}
	g.mu.Lock()
	g.changed = append(g.changed, State{Host: host, At: now, Forecast: &w})
	g.mu.Unlock()
}

// foresee asks the decision model about a warning and queues it for the core.
func (g *Gate) foresee(ctx context.Context, j judged) *Verdict {
	f, ok := g.opts.Decide.(Foreseer)
	if !ok {
		g.mu.Lock()
		g.changed = append(g.changed, State{Host: j.cur.Host, At: j.cur.At, Forecast: j.warn})
		g.mu.Unlock()
		return nil
	}
	if !g.mayDecide() {
		g.Capped.Add(1)
		g.mu.Lock()
		g.changed = append(g.changed, State{Host: j.cur.Host, At: j.cur.At, Forecast: j.warn})
		g.mu.Unlock()
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	v, err := f.Foresee(c, j.cur.Host, j.cur.Description, *j.warn)
	cancel()
	g.metered()
	var verdict *Verdict
	if err != nil {
		g.DecideErrors.Add(1)
		g.lastDecideError.Store(err.Error())
	} else {
		g.Decisions.Add(1)
		verdict = &v
	}
	g.mu.Lock()
	if f, ok := g.fores[j.cur.Host]; ok && f.key == warningKey(*j.warn) {
		// A fresh verdict replaces the last one. When none came back (the model
		// did not answer, a cap or the core's hold stopped the question, the queue
		// was full) the last one stands: a failure of a moment does not raise a
		// warning the model had cleared.
		if verdict != nil {
			f.calm = !verdict.Attention
		}
		g.fores[j.cur.Host] = f
		g.dirty = true
	}
	g.changed = append(g.changed, State{Host: j.cur.Host, At: j.cur.At, Forecast: j.warn, Verdict: verdict})
	g.mu.Unlock()
	return verdict
}

// Foresee implements Foreseer.
func (d *DecisionModel) Foresee(ctx context.Context, host, description string, w Warning) (Verdict, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Computer %s.\nEvery part of it is ready now. The computer follows its own readings day by day and warns of one of them.\n", host)
	b.WriteString(quoteRule)
	b.WriteString(quoteOpen + "\n")
	if description != "" {
		fmt.Fprintf(&b, "Description: %s\n", quoted(description))
	}
	fmt.Fprintf(&b, "- %s %s: %s\n", quoted(w.Kind), quoted(w.Part), quoted(w.Message))
	b.WriteString(quoteClose + "\n")
	yes, reason, err := d.Ask(ctx, b.String(), decide.Question{
		Text: "If nobody acts, will this computer need a person's attention because of what it warns of?",
		Yes:  "The reading moves steadily toward a limit the warning names, and the part will be full, worn out or failing when it gets there.",
		No:   "The warning names no limit that will be reached, or what it describes clears by itself.",
	}, decisionKinds)
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Attention: yes >= 0.5, Reason: reason, Model: d.Name}
	v.Summary = fmt.Sprintf("will need attention: %.0f%% likely", yes*100)
	if reason != "" {
		v.Summary += ", about " + reason
	}
	return v, nil
}
