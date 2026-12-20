package fleet

import (
	"context"
	"hash/fnv"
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
	// gateChangedPerFrame bounds the whole computers of one frame.
	gateChangedPerFrame = 200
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
	// gateSyncTurns is how many turns of gateChangedEvery pass between two
	// questions to the core for what the other spots told it.
	gateSyncTurns = 5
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
	Now   func() time.Time
	Log   *slog.Logger
}

// mark is all an instance keeps of a computer.
type mark struct {
	state uint64 // Report.Mark of the last report told whole
	whole int64  // when it was last told whole, unix seconds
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
	heard   map[string]Heard
	judge   chan judged

	// Counters, for the log and the tests.
	Reports, Changes, Decisions, DecideErrors, Unjudged atomic.Int64
	// lastDecideError is why the decision model last did not answer.
	lastDecideError atomic.Value
}

type judged struct {
	prev *Report
	cur  Report
	mark uint64
}

// NewGate returns a Gate; Start runs it.
func NewGate(o GateOptions) *Gate {
	if o.Whole <= 0 {
		o.Whole = DefaultWhole
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Gate{opts: o, marks: map[string]mark{}, heard: map[string]Heard{}, judge: make(chan judged, gateQueue)}
}

// Len is how many computers the instance knows.
func (g *Gate) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.marks)
}

func markText(v uint64) string { return strconv.FormatUint(v, 16) }

// spread is a moment within the last Whole that is the computer's own, so
// the whole tellings of a fleet do not come at once.
func (g *Gate) spread(host string, now time.Time) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	return now.Unix() - int64(h.Sum32())%int64(g.opts.Whole/time.Second)
}

func state(r Report, m uint64, v *Verdict) State {
	c := State{Host: r.Host, Description: r.Description, Build: r.Build, At: r.At, Mark: markText(m), Verdict: v}
	for _, p := range r.Parts {
		c.Parts = append(c.Parts, StatePart{Name: p.Name, Kind: p.Kind, Ready: p.Ready, Note: p.Note})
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
		g.heard[r.Host] = Heard{Host: r.Host, At: r.At.Unix(), Mark: markText(m)}
		g.mu.Unlock()
		return
	}
	g.marks[r.Host] = mark{state: m, whole: now.Unix()}
	delete(g.heard, r.Host)
	// A verdict is asked when the state changed, or at first sight of a
	// computer with a part that is not ready. A computer told whole only for
	// its readings is not judged again.
	ask := g.opts.Decide != nil && ((known && old.state != m) || (!known && !healthy(r)))
	if !ask {
		g.changed = append(g.changed, state(r, m, nil))
		g.mu.Unlock()
		g.Changes.Add(1)
		return
	}
	g.mu.Unlock()
	g.Changes.Add(1)
	select {
	case g.judge <- judged{cur: r, mark: m}:
	default:
		g.Unjudged.Add(1)
		g.mu.Lock()
		g.changed = append(g.changed, state(r, m, nil))
		g.mu.Unlock()
	}
}

// FromCore takes the states the core holds: all of them at the hello (last
// marks the end), and afterwards each one another instance told. An empty
// mark means the core holds nothing of the computer.
func (g *Gate) FromCore(computers []State) {
	now := g.opts.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range computers {
		if c.Host == "" {
			continue
		}
		v, err := strconv.ParseUint(c.Mark, 16, 64)
		if c.Mark == "" || err != nil {
			delete(g.marks, c.Host)
			continue
		}
		old, known := g.marks[c.Host]
		switch {
		case !known:
			g.marks[c.Host] = mark{state: v, whole: g.spread(c.Host, now)}
		case old.state != v:
			g.marks[c.Host] = mark{state: v, whole: now.Unix()}
		}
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
	g.changed = append(g.changed, state(j.cur, j.mark, verdict))
	g.mu.Unlock()
}

// flushChanged tells the core the computers that changed. What the core does
// not take is kept for the next turn, up to gatePending.
func (g *Gate) flushChanged() {
	g.mu.Lock()
	out := g.changed
	g.changed = nil
	g.mu.Unlock()
	for len(out) > 0 {
		n := min(len(out), gateChangedPerFrame)
		if g.opts.Send == nil || !g.opts.Send(&Payload{Changed: out[:n]}) {
			break
		}
		out = out[n:]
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

// flushHeard tells the core which computers reported unchanged.
func (g *Gate) flushHeard() {
	g.mu.Lock()
	heard := make([]Heard, 0, len(g.heard))
	for _, h := range g.heard {
		heard = append(heard, h)
	}
	g.heard = map[string]Heard{}
	g.mu.Unlock()
	sort.Slice(heard, func(i, j int) bool { return heard[i].Host < heard[j].Host })
	for len(heard) > 0 {
		n := min(len(heard), HeardPerFrame)
		if g.opts.Send == nil || !g.opts.Send(&Payload{Heard: heard[:n]}) {
			return // the next minute tells who reports then
		}
		heard = heard[n:]
	}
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
	n := 0
	changed, heard := time.NewTicker(gateChangedEvery), time.NewTicker(gateHeardEvery)
	defer changed.Stop()
	defer heard.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-changed.C:
			g.flushChanged()
			if n++; n%gateSyncTurns == 0 && g.opts.Send != nil {
				// Nothing to tell: the answer still carries what the others told.
				g.opts.Send(&Payload{})
			}
		case <-heard.C:
			g.flushHeard()
			g.opts.Log.Info("laptops: a minute of this instance", "computers", g.Len(), "reports", g.Reports.Load(), "changes", g.Changes.Load(),
				"decisions", g.Decisions.Load(), "decideErrors", g.DecideErrors.Load(), "unjudged", g.Unjudged.Load(), "lastDecideError", g.lastDecideError.Load())
		}
	}
}
