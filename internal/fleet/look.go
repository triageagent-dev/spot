package fleet

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultLookAfter is how long a kind of problem waits from its first
	// laptop until a task actor looks into it.
	DefaultLookAfter = 2 * time.Minute
	// lookCases is how many laptops a task is told in their own words, and
	// lookWords how much of each; the rest are counted.
	lookCases = 12
	lookWords = 220
	// maxTaskGoal is the longest goal the core takes for a task.
	maxTaskGoal = 3800
)

// openKind is a kind of problem laptops have that a task actor has not
// looked into yet: when its first case came, how many came, and the first of
// them in the laptops' own words.
type openKind struct {
	warn  bool   // laptops warn of it; otherwise a part is not ready
	what  string // the reason laptops warn for, or the kind of part
	first time.Time
	n     int
	cases []string
}

// lookInto notes j as a case of its kind of problem, when the verdict says a
// person is needed. Each laptop is judged by the decision model; a task actor
// looks at the kind, once the kind had LookAfter to show how many have it
// (startLooks).
func (g *Gate) lookInto(j judged, v *Verdict) {
	// A laptop seen for the first time by this spot is no news of the laptop:
	// after a restart every laptop is.
	if g.opts.Task == nil || j.first || v == nil || !v.Attention {
		return
	}
	now := g.opts.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	kind := g.problemOf(j)
	o := g.open[kind]
	if o == nil {
		if at, ok := g.looked[kind]; ok && now.Unix()-at < int64(g.opts.TaskEvery/time.Second) {
			return
		}
		o = &openKind{warn: j.warn != nil, what: strings.TrimPrefix(strings.TrimPrefix(kind, problemForecast), problemNotReady), first: now}
		g.open[kind] = o
	}
	o.n++
	if len(o.cases) < lookCases {
		o.cases = append(o.cases, caseOf(j, *v))
	}
}

// caseOf is one laptop of a kind of problem in a line: its name, from its
// certificate, and what it says of itself.
func caseOf(j judged, v Verdict) string {
	var words []string
	if j.warn != nil {
		words = append(words, strings.TrimSpace(quoted(j.warn.Kind)+" "+quoted(j.warn.Part))+": "+quoted(j.warn.Message))
	} else {
		for _, p := range j.cur.Parts {
			if !p.Ready {
				words = append(words, strings.TrimSpace(quoted(p.Kind)+" "+quoted(p.Name))+": "+quoted(p.Note))
			}
		}
	}
	return j.cur.Host + ". " + cut(strings.Join(words, "; "), lookWords)
}

// startLooks starts a task actor for each kind of problem that waited
// LookAfter, within the day's number and one for a kind in TaskEvery. Only
// Start's goroutine calls it.
func (g *Gate) startLooks(ctx context.Context) {
	if g.opts.Task == nil {
		return
	}
	now := g.opts.Now()
	type look struct {
		kind        string
		o           *openKind
		title, goal string
	}
	var due []look
	g.mu.Lock()
	g.rollDay(now)
	kinds := make([]string, 0, len(g.open))
	for k := range g.open {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		o := g.open[k]
		if now.Sub(o.first) < g.opts.LookAfter {
			continue
		}
		if at, ok := g.looked[k]; ok && now.Unix()-at < int64(g.opts.TaskEvery/time.Second) {
			continue // asked for and not started: taskRetry has not passed
		}
		if g.spend.tasks >= g.opts.TasksPerDay {
			// The day's number is used: the kind is not kept for tomorrow, its
			// laptops are told to the core one by one as ever.
			delete(g.open, k)
			continue
		}
		have := 0
		for _, m := range g.marks {
			if !o.warn && m.bad && g.kindName(m.why) == o.what {
				have++
			}
		}
		for _, f := range g.fores {
			if o.warn && g.kindName(f.why) == o.what {
				have++
			}
		}
		l := look{kind: k, o: o}
		l.title, l.goal = taskOf(*o, have, len(g.marks))
		due = append(due, l)
		delete(g.open, k)
		g.looked[k] = now.Unix()
		g.spend.tasks++
		g.dirty = true
	}
	g.mu.Unlock()
	for _, l := range due {
		err := error(nil)
		if g.opts.MayTask != nil {
			err = g.opts.MayTask()
		}
		if err == nil {
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			err = g.opts.Task(c, l.title, l.goal)
			cancel()
		}
		if err != nil {
			g.lastDecideError.Store("task: " + err.Error())
			// None was started: the kind stays open and is asked for again once
			// taskRetry has passed, not at every turn.
			g.mu.Lock()
			g.looked[l.kind] = now.Add(taskRetry - g.opts.TaskEvery).Unix()
			g.spend.tasks--
			if g.open[l.kind] == nil {
				g.open[l.kind] = l.o
			}
			g.mu.Unlock()
			continue
		}
		g.Tasks.Add(1)
	}
}

// taskOf is a kind of problem as a task: a title and the whole instruction,
// since the actor that runs it starts with nothing but the goal. have is how
// many laptops have the problem now, of how many the spot knows.
func taskOf(o openKind, have, of int) (title, goal string) {
	var b strings.Builder
	what := quoted(o.what)
	if what == "" {
		what = "other"
	}
	if o.warn {
		title = cut(fmt.Sprintf("%d laptops warn: %s", max(have, o.n), what), MaxName)
		fmt.Fprintf(&b, "%d of the %d laptops of this workspace warn of themselves while every part is still ready, for the reason %s. Each follows its own readings day by day and says when their trend reaches a limit. ", have, of, what)
	} else {
		title = cut(fmt.Sprintf("%d laptops not ready: %s", max(have, o.n), what), MaxName)
		fmt.Fprintf(&b, "%d of the %d laptops of this workspace have a part of the kind %s that is not ready. ", have, of, what)
	}
	fmt.Fprintf(&b, "The first of them said so at %s; %d did since, and the decision model judged each of those as needing a person.\n", o.first.UTC().Format(time.RFC3339), o.n)
	b.WriteString(quoteRule)
	b.WriteString(quoteOpen + "\n")
	for _, c := range o.cases {
		b.WriteString("- " + c + "\n")
	}
	b.WriteString(quoteClose + "\n")
	if o.n > len(o.cases) {
		fmt.Fprintf(&b, "and %d more.\n", o.n-len(o.cases))
	}
	b.WriteString("Each laptop is told to the workspace as it reports; your work is the kind of problem, as one statement for the people who look after these laptops. " +
		"Look in the workspace's memory for what is known about this sign: whether it happened before, what the laptops have in common and what ended it. " +
		"Leave your result as the note of this task: the problem in one sentence, how many laptops and which, by when it matters (the earliest time the laptops name), what a person should do, and how sure you are. " +
		"Change nothing and message nobody.")
	return title, cut(b.String(), maxTaskGoal)
}
