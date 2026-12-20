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
	// Whole is how often an unchanged computer is told whole.
	Whole time.Duration
	// State, when set, is told which computers need attention now, of how
	// many: after a turn that sent a change, and every minute.
	State func(needAttention []string, of int)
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
}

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
	changed []State
	judge   chan judged
	dirty   bool // the marks changed since they were last written to File

	// Counters, for the log and the tests.
	Reports, Changes, Decisions, DecideErrors, Unjudged atomic.Int64
	// lastDecideError is why the decision model last did not answer.
	lastDecideError atomic.Value
}

type judged struct {
	prev   *Report
	cur    Report
	mark   uint64
	wasBad bool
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
	g := &Gate{opts: o, marks: map[string]mark{}, judge: make(chan judged, gateQueue)}
	g.load()
	return g
}

// Len is how many computers the instance knows.
func (g *Gate) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.marks)
}

// NeedAttention is the computers whose last report had a part not ready,
// sorted, and how many computers the instance knows.
func (g *Gate) NeedAttention() ([]string, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for host, m := range g.marks {
		if m.bad {
			out = append(out, host)
		}
	}
	sort.Strings(out)
	return out, len(g.marks)
}

func (g *Gate) tellState() {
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
	g.marks[r.Host] = mark{state: m, whole: now.Unix(), bad: !healthy(r)}
	g.dirty = true
	// A verdict is asked when a part is not ready and that state is new. A
	// computer whose parts are all ready again needs no judging.
	ask := g.opts.Decide != nil && !healthy(r) && (!known || old.state != m)
	if !ask {
		g.changed = append(g.changed, state(r, m, nil, wasBad))
		g.mu.Unlock()
		g.Changes.Add(1)
		return
	}
	g.mu.Unlock()
	g.Changes.Add(1)
	select {
	case g.judge <- judged{cur: r, mark: m, wasBad: wasBad}:
	default:
		g.Unjudged.Add(1)
		g.mu.Lock()
		g.changed = append(g.changed, state(r, m, nil, wasBad))
		g.mu.Unlock()
	}
}

func (g *Gate) decide(ctx context.Context, j judged) {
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
	if sent {
		g.tellState()
	}
	if len(out) == 0 {
		return
	}
	g.mu.Lock()
	g.changed = append(out, g.changed...)
	if over := len(g.changed) - gatePending; over > 0 {
		for _, c := range g.changed[:over] {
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
		out[h] = savedMark{State: m.state, Whole: m.whole, Bad: m.bad}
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
		g.marks[h] = mark{state: m.State, whole: m.Whole, bad: m.Bad}
	}
}

// savedMark is a mark as File holds it.
type savedMark struct {
	State uint64 `json:"s"`
	Whole int64  `json:"w"`
	Bad   bool   `json:"b,omitempty"`
}

// Start runs the gate until ctx ends.
func (g *Gate) Start(ctx context.Context) error {
	var wg sync.WaitGroup
	if g.opts.Decide != nil {
		for range gateDeciders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case j := <-g.judge:
						g.decide(ctx, j)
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
				"decisions", g.Decisions.Load(), "decideErrors", g.DecideErrors.Load(), "unjudged", g.Unjudged.Load(), "lastDecideError", g.lastDecideError.Load())
		}
	}
}
