package fleet

import (
	"time"
)

// What the laptop function may spend in a day when nothing else is set.
const (
	// DefaultDecisionTokensPerDay is the spot's own cap on the decision model.
	DefaultDecisionTokensPerDay = 1_000_000
)

// Usage is what calls of the decision model cost.
type Usage struct {
	Model                string
	Calls, Input, Output int64
}

func (u Usage) tokens() int64 { return u.Input + u.Output }

// Meter is a Decider that counts what its calls cost, since it was made.
type Meter interface {
	Used() Usage
}

// spend is what the gate spent in a UTC day and what of it the core does not
// know yet. The gate's lock guards it.
type spend struct {
	day    string // the UTC day tokens are of
	tokens int64  // tokens the decision model was asked with
	read   Usage  // the meter at its last reading
	owed   Usage  // what the core was not told yet
	held   bool   // the core holds further calls of the decision model today
}

// rollDay starts the day's counts anew when the UTC day changed. The caller
// holds the lock.
func (g *Gate) rollDay(now time.Time) {
	day := now.UTC().Format(time.DateOnly)
	if g.spend.day == day {
		return
	}
	g.spend.day, g.spend.tokens, g.spend.held = day, 0, false
	g.dirty = true
}

// mayDecide reports whether the decision model may be asked now: the spot's
// own cap for the day is not reached and the core does not hold the calls.
func (g *Gate) mayDecide() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mayDecideLocked()
}

// mayDecideLocked is mayDecide for a caller that holds the lock.
func (g *Gate) mayDecideLocked() bool {
	g.rollDay(g.opts.Now())
	if g.spend.held {
		return false
	}
	return g.opts.DecisionTokensPerDay <= 0 || g.spend.tokens < g.opts.DecisionTokensPerDay
}

// metered reads what the decision model's calls cost since the last reading
// and adds it to the day and to what the core is owed.
func (g *Gate) metered() {
	m, ok := g.opts.Decide.(Meter)
	if !ok {
		return
	}
	u := m.Used()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rollDay(g.opts.Now())
	d := Usage{Model: u.Model, Calls: u.Calls - g.spend.read.Calls, Input: u.Input - g.spend.read.Input, Output: u.Output - g.spend.read.Output}
	g.spend.read = u
	if d.Calls <= 0 && d.tokens() <= 0 {
		return
	}
	g.spend.tokens += d.tokens()
	g.spend.owed.Model = u.Model
	g.spend.owed.Calls += d.Calls
	g.spend.owed.Input += d.Input
	g.spend.owed.Output += d.Output
	g.dirty = true
}

// DecisionTokens is how many tokens the decision model was asked with today.
func (g *Gate) DecisionTokens() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rollDay(g.opts.Now())
	return g.spend.tokens
}

// DecisionsHeld reports whether a cap holds the decision model back now.
func (g *Gate) DecisionsHeld() bool { return !g.mayDecide() }

// tellUsage tells the core what the decision model cost since it was last
// told. It is asked with nothing to tell as well: the answer carries the
// spot's budget and whether the core holds the calls, which a raised
// allowance changes. Only Start's goroutine calls it.
func (g *Gate) tellUsage() {
	if g.opts.Usage == nil {
		return
	}
	g.mu.Lock()
	u := g.spend.owed
	g.spend.owed = Usage{}
	g.dirty = g.dirty || u != (Usage{})
	g.mu.Unlock()
	now, err := g.opts.Usage(u)
	g.mu.Lock()
	defer g.mu.Unlock()
	// The hold is of a day: the day is the current one before it is set.
	g.rollDay(g.opts.Now())
	if err != nil {
		// Not taken: offered again with what was spent since.
		if g.spend.owed.Model == "" {
			g.spend.owed.Model = u.Model
		}
		g.spend.owed.Calls += u.Calls
		g.spend.owed.Input += u.Input
		g.spend.owed.Output += u.Output
		g.dirty = true
		return
	}
	if now != g.spend.held {
		g.spend.held = now
		g.dirty = true
		g.opts.Log.Info("laptops: the core's allowance for the decision model", "held", now)
	}
}
