package fleet

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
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
	why uint8  // the reason, by its place in Gate.kinds
	at  int64  // when it was last told, unix seconds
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
	g.fores[host] = fore{key: key, why: g.kindPlace(w.Reason), at: now.Unix()}
	g.dirty = true
	if had && old.key == key && now.Unix()-old.at < int64(g.opts.Whole/time.Second) {
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	g.Forecasts.Add(1)
	j := judged{cur: Report{Host: host, At: now}, warn: &w}
	if _, ok := g.opts.Decide.(Foreseer); ok || g.opts.Task != nil {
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
	yes, reason, err := d.ask(ctx, b.String(), decisionQuestion{Type: "noul",
		Instructions: "If nobody acts, will this computer need a person's attention because of what it warns of?",
		Criteria: map[string]string{
			"true_description":  "The reading moves steadily toward a limit the warning names, and the part will be full, worn out or failing when it gets there.",
			"false_description": "The warning names no limit that will be reached, or what it describes clears by itself.",
		}})
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Attention: yes >= 0.5, Reason: reason, Model: d.Model}
	v.Summary = fmt.Sprintf("will need attention: %.0f%% likely", yes*100)
	if reason != "" {
		v.Summary += ", about " + reason
	}
	return v, nil
}

// maxTaskGoal is the longest goal the core takes for a task.
const maxTaskGoal = 3800

// taskOf is a kind of problem as a task: a title and the whole instruction,
// since the actor that runs it starts with nothing but the goal. j is the
// first laptop that has it and v the decision model's verdict on that laptop.
func taskOf(j judged, v Verdict) (title, goal string) {
	var b strings.Builder
	if j.warn != nil {
		title = cut("Laptops warn: "+quoted(j.warn.Kind+" "+j.warn.Reason), MaxName)
		fmt.Fprintf(&b, "Laptops of this workspace began to warn of themselves while every part is still ready. The first is %s. It follows its own readings day by day and says what stands below.\n%s%s\n- %s %s: %s\n%s\n",
			j.cur.Host, quoteRule, quoteOpen, quoted(j.warn.Kind), quoted(j.warn.Part), quoted(j.warn.Message), quoteClose)
	} else {
		title = "Laptops with a part not ready, first " + j.cur.Host
		b.WriteString("Laptops of this workspace began to report a part that is not ready. The first:\n")
		b.WriteString(reportText(j.prev, j.cur))
	}
	if v.Summary != "" {
		fmt.Fprintf(&b, "The decision model judged this laptop: %s.\n", v.Summary)
	}
	b.WriteString("Each laptop is judged as it reports; your work is the kind of problem. Look in the workspace's memory for the laptops with the same sign and for what is known about it: how many have it, what they have in common, whether it happened before and what ended it. " +
		"Leave your result as the note of this task: the problem, which laptops, by when it matters, what a person should do, and how sure you are. " +
		"Change nothing and message nobody.")
	return title, cut(b.String(), maxTaskGoal)
}
