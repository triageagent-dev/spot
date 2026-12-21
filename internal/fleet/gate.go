package fleet

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"log/slog"
)

const (
	// gateChangedEvery and gateHeardEvery are how often an instance tells
	// the core the computers that changed and the ones it only heard from.
	gateChangedEvery = 2 * time.Second
	gateHeardEvery   = time.Minute
	// gateStateEvery is the least time between two tellings of the group's
	// state after changes: it is a snapshot, and the intake limits how fast
	// the sources of a workspace may send, all its spots together.
	gateStateEvery = 15 * time.Second
	// gateChangedPerFrame is one: a computer whose event the intake did not
	// take is offered again alone, and none is sent twice.
	gateChangedPerFrame = 1
	// gatePending bounds what waits for the core while it is away. A
	// computer past it is forgotten here, so its next report is told whole.
	gatePending = 20000
	// DefaultWhole is how often a computer whose state did not change is
	// still told whole: its readings are what a forecast is made from.
	DefaultWhole = 6 * time.Hour
	// gateDeciders is how many changes are judged at once, gateQueue how
	// many may wait; one past it goes to the core without a verdict.
	gateDeciders = 8
	gateQueue    = 2000
)

// Decider judges a computer's change of state: prev is nil at first sight.
type Decider interface {
	Decide(ctx context.Context, prev *Report, cur Report) (Verdict, error)
}

// GateOptions configures a Gate.
type GateOptions struct {
	// Send hands one telling to the core and says whether it was taken.
	Send func(*Payload) bool
	// Decide judges a change; nil sends changes without a verdict.
	Decide Decider
	// Task, when set, hands a piece of work (a laptop that changed or warns)
	// to the core, which makes a task actor of its own for it: pieces run
	// side by side on the platform and not as a list in this process. An
	// error (the core makes no tasks, or its cap is reached) leaves the
	// piece to Decide.
	Task func(ctx context.Context, title, goal string) error
	// Whole is how often an unchanged computer is told whole.
	Whole time.Duration
	// State, when set, is told what needs attention now: after a turn that
	// sent a change, and every minute.
	State func(Attention)
	// File, when set, keeps the marks across runs of the spot.
	File string
	Now  func() time.Time
	Log  *slog.Logger
}

// mark is all an instance keeps of a computer.
type mark struct {
	state uint64 // Report.Mark of the last report told whole
	whole int64  // when it was last told whole, unix seconds
	bad   bool   // a part was not ready in it
	why   uint8  // which kind of part was not ready: its place in Gate.kinds, 0 for none
	since int64  // since when a part has not been ready, unix seconds
}

// Attention is what needs attention among the computers of an instance: how
// many of how many, what kind of part is not ready on how many of them, how
// many turned so within the last hour, and the computers themselves, the one
// that turned last first.
type Attention struct {
	Of   int
	Need int
	// Forecast is how many laptops warn of themselves while every part is
	// still ready.
	Forecast int
	ByKind   map[string]int
	New      int
	Names    []string
}

// attentionNew is how long a computer that needs attention counts as new.
const attentionNew = time.Hour

// maxKinds bounds the kinds of part an instance tells apart.
const maxKinds = 64

// Gate is what an instance of a gateway of many computers does with a
// report: compare its state with the last one, tell the core when it differs
// (with the decision model's verdict on the change), and otherwise only that
// the computer reported. It keeps sixteen bytes and the name of a computer,
// never its report, and shares nothing with the other instances: the core
// tells each the state it was told by another.
type Gate struct {
	opts GateOptions

	mu      sync.Mutex
	marks   map[string]mark
	kinds   []string // the kinds of part seen not ready; a mark names one by its place here
	changed []State
	fores   map[string]fore // the laptops that warned of themselves
	// looked holds the kinds of problem a task actor was started for and
	// that some laptop still has: one look for a kind, not one for a laptop.
	looked map[string]bool
	judge  chan judged
	dirty  bool // the marks changed since they were last written to File
	// toldState is when the group's state was last told; only Start's own
	// goroutine reads and writes it.
	toldState time.Time

	// Counters, for the log and the tests.
	Reports, Changes, Decisions, DecideErrors, Unjudged atomic.Int64
	// Tasks is how many kinds of problem were handed to a task actor.
	Tasks atomic.Int64
	// Warnings is how many warnings laptops gave, Forecasts how many were
	// told to the core; Foreseen is how many laptops turned not ready after
	// a warning, Unforeseen how many with none.
	Warnings, Forecasts, Foreseen, Unforeseen atomic.Int64
	// lastDecideError is why the decision model last did not answer.
	lastDecideError atomic.Value
}

type judged struct {
	prev   *Report
	cur    Report
	mark   uint64
	wasBad bool
	warn   *Warning // set when a warning is judged and not a change
	first  bool     // the laptop was not known before this report
}

// NewGate returns a Gate; Start runs it.
func NewGate(o GateOptions) *Gate {
	if o.Whole <= 0 {
		o.Whole = DefaultWhole
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	g := &Gate{opts: o, marks: map[string]mark{}, fores: map[string]fore{}, looked: map[string]bool{}, judge: make(chan judged, gateQueue)}
	g.load()
	return g
}

// Len is how many computers the instance knows.
func (g *Gate) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.marks)
}

// NeedAttention is what needs attention among the computers the instance
// knows.
func (g *Gate) NeedAttention() Attention {
	g.mu.Lock()
	defer g.mu.Unlock()
	a := Attention{Of: len(g.marks), ByKind: map[string]int{}}
	has := map[string]bool{} // the kinds of problem some laptop has now
	fresh := g.opts.Now().Add(-attentionNew).Unix()
	type one struct {
		host  string
		since int64
	}
	var bad []one
	for host, m := range g.marks {
		if !m.bad {
			continue
		}
		bad = append(bad, one{host, m.since})
		a.ByKind[g.kindName(m.why)]++
		has[problemNotReady+g.kindName(m.why)] = true
		if m.since >= fresh {
			a.New++
		}
	}
	sort.Slice(bad, func(i, j int) bool {
		if bad[i].since != bad[j].since {
			return bad[i].since > bad[j].since
		}
		return bad[i].host < bad[j].host
	})
	a.Need = len(bad)
	holds := g.opts.Now().Add(-forecastHolds).Unix()
	for host, f := range g.fores {
		if f.at < holds {
			delete(g.fores, host)
			continue
		}
		a.Forecast++
		has[problemForecast+g.kindName(f.why)] = true
	}
	for k := range g.looked {
		if !has[k] {
			delete(g.looked, k)
		}
	}
	for _, b := range bad {
		a.Names = append(a.Names, b.host)
	}
	return a
}

// kindOf is the place in kinds of the kind of r's first part that is not
// ready, 0 when every part is ready. A part with no kind counts by its name.
// The caller holds the lock.
func (g *Gate) kindOf(r Report) uint8 {
	for _, p := range r.Parts {
		if p.Ready {
			continue
		}
		k := p.Kind
		if k == "" {
			k = p.Name
		}
		return g.kindPlace(k)
	}
	return 0
}

// kindPlace is k's place in kinds, added when it is new; past maxKinds a new
// kind shares the last place. The caller holds the lock.
func (g *Gate) kindPlace(k string) uint8 {
	if k == "" {
		return 0
	}
	for i, have := range g.kinds {
		if have == k {
			return uint8(i + 1)
		}
	}
	if len(g.kinds) < maxKinds {
		g.kinds = append(g.kinds, k)
	}
	return uint8(len(g.kinds))
}

func (g *Gate) kindName(why uint8) string {
	if why == 0 || int(why) > len(g.kinds) {
		return ""
	}
	return g.kinds[why-1]
}

func (g *Gate) tellState() {
	g.toldState = g.opts.Now()
	if g.opts.State != nil {
		g.opts.State(g.NeedAttention())
	}
}

func markText(v uint64) string { return strconv.FormatUint(v, 16) }

func state(r Report, m uint64, v *Verdict, wasBad bool) State {
	c := State{Host: r.Host, Description: r.Description, Build: r.Build, At: r.At, Mark: markText(m), Verdict: v, Recovered: wasBad && healthy(r)}
	for _, p := range r.Parts {
		c.Parts = append(c.Parts, StatePart(p))
	}
	return c
}

func healthy(r Report) bool {
	for _, p := range r.Parts {
		if !p.Ready {
			return false
		}
	}
	return true
}

// Observe takes one report of a computer.
func (g *Gate) Observe(r Report) {
	if r.Host == "" {
		return
	}
	now := g.opts.Now()
	if r.At.IsZero() {
		r.At = now
	}
	g.Reports.Add(1)
	m := r.Mark()
	g.mu.Lock()
	old, known := g.marks[r.Host]
	if known && old.state == m && now.Unix()-old.whole < int64(g.opts.Whole/time.Second) {
		g.mu.Unlock()
		return
	}
	wasBad := known && old.bad
	next := mark{state: m, whole: now.Unix(), bad: !healthy(r)}
	if next.bad {
		next.why, next.since = g.kindOf(r), now.Unix()
		if wasBad && old.since != 0 {
			next.since = old.since
		}
	}
	g.marks[r.Host] = next
	g.dirty = true
	if next.bad && known && !old.bad {
		// It turned not ready: was it warned of?
		if _, warned := g.fores[r.Host]; warned {
			g.Foreseen.Add(1)
		} else {
			g.Unforeseen.Add(1)
		}
	}
	if next.bad {
		delete(g.fores, r.Host)
	}
	// A verdict is asked when a part is not ready and that state is new. A
	// computer whose parts are all ready again needs no judging.
	ask := (g.opts.Decide != nil || g.opts.Task != nil) && !healthy(r) && (!known || old.state != m)
	if !ask {
		g.changed = append(g.changed, state(r, m, nil, wasBad))
		g.mu.Unlock()
		g.Changes.Add(1)
		return
	}
	g.mu.Unlock()
	g.Changes.Add(1)
	select {
	case g.judge <- judged{cur: r, mark: m, wasBad: wasBad, first: !known}:
	default:
		g.Unjudged.Add(1)
		g.mu.Lock()
		g.changed = append(g.changed, state(r, m, nil, wasBad))
		g.mu.Unlock()
	}
}

// The kinds of problem a task actor looks into: a kind of part that is not
// ready, or a reason laptops warn of themselves for.
const (
	problemNotReady = "not-ready/"
	problemForecast = "forecast/"
)

// problemOf is the kind of problem j is a case of. The caller holds the lock.
func (g *Gate) problemOf(j judged) string {
	if j.warn != nil {
		return problemForecast + g.kindName(g.kindPlace(j.warn.Reason))
	}
	return problemNotReady + g.kindName(g.kindOf(j.cur))
}

// lookInto starts a task actor for the kind of problem j is a case of, when
// the verdict says a person is needed and no task actor was started for that
// kind while laptops have it. Each laptop is judged by the decision model;
// a task actor looks at the kind with what the workspace knows.
func (g *Gate) lookInto(ctx context.Context, j judged, v *Verdict) {
	// A laptop seen for the first time by this spot is no news of the laptop:
	// after a restart every laptop is.
	if g.opts.Task == nil || j.first || v == nil || !v.Attention {
		return
	}
	g.mu.Lock()
	kind := g.problemOf(j)
	if g.looked[kind] {
		g.mu.Unlock()
		return
	}
	g.looked[kind] = true
	g.mu.Unlock()
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	title, goal := taskOf(j, *v)
	if err := g.opts.Task(c, title, goal); err != nil {
		g.lastDecideError.Store("task: " + err.Error())
		g.mu.Lock()
		delete(g.looked, kind)
		g.mu.Unlock()
		return
	}
	g.Tasks.Add(1)
}

func (g *Gate) decide(ctx context.Context, j judged) *Verdict {
	if g.opts.Decide == nil {
		g.mu.Lock()
		g.changed = append(g.changed, state(j.cur, j.mark, nil, j.wasBad))
		g.mu.Unlock()
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	v, err := g.opts.Decide.Decide(c, j.prev, j.cur)
	cancel()
	var verdict *Verdict
	if err != nil {
		g.DecideErrors.Add(1)
		g.lastDecideError.Store(err.Error())
		g.opts.Log.Debug("laptops: the decision model did not answer; the change goes to the core without a verdict", "computer", j.cur.Host, "error", err.Error())
	} else {
		g.Decisions.Add(1)
		verdict = &v
	}
	g.mu.Lock()
	g.changed = append(g.changed, state(j.cur, j.mark, verdict, j.wasBad))
	g.mu.Unlock()
	return verdict
}

// flushChanged tells the core the computers that changed. What the core does
// not take is kept for the next turn, up to gatePending.
func (g *Gate) flushChanged() {
	g.mu.Lock()
	out := g.changed
	g.changed = nil
	g.mu.Unlock()
	sent := false
	for len(out) > 0 {
		n := min(len(out), gateChangedPerFrame)
		if g.opts.Send == nil || !g.opts.Send(&Payload{Changed: out[:n]}) {
			break
		}
		out = out[n:]
		sent = true
	}
	if sent && g.opts.Now().Sub(g.toldState) >= gateStateEvery {
		g.tellState()
	}
	if len(out) == 0 {
		return
	}
	g.mu.Lock()
	g.changed = append(out, g.changed...)
	if over := len(g.changed) - gatePending; over > 0 {
		for _, c := range g.changed[:over] {
			if c.Forecast != nil {
				delete(g.fores, c.Host)
				continue
			}
			delete(g.marks, c.Host)
		}
		g.changed = g.changed[over:]
	}
	g.mu.Unlock()
}

// save writes the marks to File when they changed, so a spot that was
// suspended does not take every laptop for a new one when it runs again.
func (g *Gate) save() {
	if g.opts.File == "" {
		return
	}
	g.mu.Lock()
	if !g.dirty {
		g.mu.Unlock()
		return
	}
	out := make(map[string]savedMark, len(g.marks))
	for h, m := range g.marks {
		out[h] = savedMark{State: m.state, Whole: m.whole, Bad: m.bad, Kind: g.kindName(m.why), Since: m.since}
	}
	g.dirty = false
	g.mu.Unlock()
	raw, err := json.Marshal(out)
	if err == nil {
		tmp := g.opts.File + ".tmp"
		if err = os.WriteFile(tmp, raw, 0o600); err == nil {
			err = os.Rename(tmp, g.opts.File)
		}
	}
	if err != nil {
		g.opts.Log.Warn("laptops: the marks were not written", "err", err)
		g.mu.Lock()
		g.dirty = true
		g.mu.Unlock()
	}
}

// load reads the marks an earlier run wrote.
func (g *Gate) load() {
	if g.opts.File == "" {
		return
	}
	raw, err := os.ReadFile(g.opts.File)
	if err != nil {
		return
	}
	var in map[string]savedMark
	if json.Unmarshal(raw, &in) != nil {
		return
	}
	for h, m := range in {
		g.marks[h] = mark{state: m.State, whole: m.Whole, bad: m.Bad, why: g.kindPlace(m.Kind), since: m.Since}
	}
}

// savedMark is a mark as File holds it.
type savedMark struct {
	State uint64 `json:"s"`
	Whole int64  `json:"w"`
	Bad   bool   `json:"b,omitempty"`
	Kind  string `json:"k,omitempty"`
	Since int64  `json:"n,omitempty"`
}

// Start runs the gate until ctx ends.
func (g *Gate) Start(ctx context.Context) error {
	var wg sync.WaitGroup
	if g.opts.Decide != nil || g.opts.Task != nil {
		for range gateDeciders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case j := <-g.judge:
						var v *Verdict
						if j.warn != nil {
							v = g.foresee(ctx, j)
						} else {
							v = g.decide(ctx, j)
						}
						g.lookInto(ctx, j, v)
					}
				}
			}()
		}
	}
	changed, minute := time.NewTicker(gateChangedEvery), time.NewTicker(gateHeardEvery)
	defer changed.Stop()
	defer minute.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			g.save()
			return nil
		case <-changed.C:
			g.flushChanged()
		case <-minute.C:
			g.save()
			g.tellState()
			g.opts.Log.Info("laptops: a minute of this instance", "computers", g.Len(), "reports", g.Reports.Load(), "changes", g.Changes.Load(),
				"decisions", g.Decisions.Load(), "decideErrors", g.DecideErrors.Load(), "unjudged", g.Unjudged.Load(), "tasks", g.Tasks.Load(), "warnings", g.Warnings.Load(), "forecasts", g.Forecasts.Load(),
				"foreseen", g.Foreseen.Load(), "unforeseen", g.Unforeseen.Load(), "lastDecideError", g.lastDecideError.Load())
		}
	}
}
