package fleet

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"log/slog"

	"github.com/triageagent-dev/spot/internal/events"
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
	// gateNumbersEvery is the same for the numbers of it, when they changed:
	// shorter than a spot stays awake after a report, so none is left untold.
	gateNumbersEvery = 5 * time.Second
	// gateChangedPerFrame is one: a computer whose event the intake did not
	// take is offered again alone, and none is sent twice.
	gateChangedPerFrame = 1
	// gatePending bounds what waits for the core while it is away. A
	// computer past it is told whole again at its next report.
	gatePending = 20000
	// DefaultWhole is how often a computer whose state did not change is
	// still told whole: its readings are what a forecast is made from.
	DefaultWhole = 6 * time.Hour
	// DefaultForgetAfter is how long a computer that is not heard of is still
	// counted: a laptop off for a holiday stays, one that left the fleet (or
	// was simulated) goes.
	DefaultForgetAfter = 14 * 24 * time.Hour
	// gateDeciders is how many changes are judged at once, gateQueue how
	// many may wait; one past it goes to the core without a verdict.
	gateDeciders = 8
	gateQueue    = 2000
	// gateJudgeEvery is the least time between two questions to the decision
	// model about one laptop: a laptop whose parts come and go is told to the
	// core at every change, and judged once in this time.
	gateJudgeEvery = time.Hour
	// DefaultMaxComputers is the most computers (and the most warnings of
	// computers) an instance keeps. Past it a computer it does not know is not
	// taken until some are forgotten.
	DefaultMaxComputers = 250_000
	// gateMakeRoomEvery is the least time between two sweeps for room that a
	// full instance makes.
	gateMakeRoomEvery = time.Minute
	// maxReports is how many laptops an instance keeps the last report of, and
	// maxKept the most bytes of one: past either a laptop is listed without it.
	maxReports = 50_000
	maxKept    = 8 << 10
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
	// DecisionTokensPerDay is the most tokens the decision model is asked
	// with in a UTC day; past it a change goes to the core without a verdict.
	// 0 is no cap of the spot's own: the core's allowance still holds.
	DecisionTokensPerDay int64
	// Person, when set, hands an event to the own spot of the person who took
	// the laptop over,
	// which decides about it in place of Decide. ErrNoSpot is its answer for a
	// person without one: then the laptop is judged here, as one with no owner.
	Person func(ctx context.Context, owner, host string, e events.Event) (events.Outcome, error)
	// Owners, when set, tells the core how the laptops stand that people took over
	// and answers whose each laptop is. It is called when one of them changed and
	// once a minute while reports come. ErrNoSpot is a core that hands none over.
	Owners func(ctx context.Context, mine map[string]Owned) (map[string]string, error)
	// Usage, when set, is told once a minute what the calls of the decision
	// model cost since it was last told, and answers whether the core holds
	// further calls (the workspace's allowance for the day is used up). What
	// it could not take is offered again.
	Usage func(Usage) (held bool, err error)
	// Whole is how often an unchanged computer is told whole.
	Whole time.Duration
	// ForgetAfter is how long a computer may stay silent before it is
	// forgotten: no longer counted, its state dropped. 0 for
	// DefaultForgetAfter; never less than twice liveWindow. A laptop that
	// reports again after it was forgotten is counted again at once.
	ForgetAfter time.Duration
	// State, when set, is told what needs attention now: after a turn that
	// sent a change, and every minute.
	State func(Attention)
	// MaxComputers bounds the computers the instance keeps, and the warnings
	// of computers; 0 for DefaultMaxComputers. A full instance forgets the
	// silent ones, and when none is left does not take a computer it does not
	// know (Dropped counts them).
	MaxComputers int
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
	note  string // what the laptop said of the parts not ready, when it was last told whole
	since int64  // since when a part has not been ready, unix seconds
	asked int64  // when the decision model was last asked about it, unix seconds
	seen  int64  // when it last reported, unix seconds
	// owner is the person whose spot knows this laptop, and told the parts it
	// was last told are not ready (person.go).
	owner string
	told  []string
	// owed says the owner's spot reported something of this laptop that those
	// who look after it were not told yet.
	owed bool
}

// Attention is what needs attention among the computers of an instance: how
// many of how many, what kind of part is not ready on how many of them, how
// many turned so within the last hour, and the computers themselves, the one
// that turned last first.
type Attention struct {
	// Of is the computers reporting now (heard of within liveWindow), Need
	// those of them with a part not ready. Silent is the computers known but
	// not heard of lately, until they are forgotten (ForgetAfter).
	Of     int
	Need   int
	Silent int
	// Forecast is how many laptops warn of themselves while every part is
	// still ready.
	Forecast int
	ByKind   map[string]int
	New      int
	Names    []string
	// Notes is, for each of Names, what the laptop itself said is wrong (""
	// when not known), so a reader need not guess which disk it is.
	Notes []string
}

// attentionNew is how long a computer that needs attention counts as new.
const attentionNew = time.Hour

// liveWindow is how long a computer counts as reporting now after its last
// report: a laptop that is well sends one health check an hour while it is on
// (the laptop's DefaultInterval), and one of them may be lost.
const liveWindow = 2*time.Hour + 10*time.Minute

// maxKinds bounds the kinds of part an instance tells apart.
const maxKinds = 64

// Gate is what an instance of a gateway of many computers does with a
// report: compare its state with the last one, tell the core when it differs
// (with the decision model's verdict on the change), and otherwise only that
// the computer reported. It keeps a mark and the last report of a computer, the
// report in memory only, and shares nothing with the other instances: the core
// tells each the state it was told by another.
type Gate struct {
	opts GateOptions
	// BeforeList, when set, is called before a page of the laptops is given:
	// the core asks for one when a laptop was revoked.
	BeforeList func(ctx context.Context)

	mu      sync.Mutex
	marks   map[string]mark
	reports map[string]json.RawMessage // the last report of a laptop, for its page (keepReportLocked)
	kinds   []string                   // the kinds of part seen not ready; a mark names one by its place here
	changed []State
	fores   map[string]fore   // the laptops that warned of themselves
	owners  map[string]string // whose a laptop is, as the core says (person.go)
	// lines is what each person's spot is still to be told, the oldest first, and
	// has a person while a worker or a wait has their line: a spot takes one event
	// at a time, and in the order things happened (person.go).
	lines map[string][]judged
	taken uint64 // counts the laptops taken over while this runs
	// synced is when the core was last asked whose the laptops are, unix seconds,
	// and syncWait how long that stands; 0 asks again at once.
	synced, syncWait int64
	spend            spend
	judge            chan judged
	dirty            bool // the marks changed since they were last written to File
	// roomMade is when a full instance last swept for room.
	roomMade time.Time
	// toldState is when the group's state was last told; only Start's own
	// goroutine reads and writes it.
	toldState   time.Time
	toldNumbers [3]int

	// Counters, for the log and the tests.
	Reports, Changes, Decisions, DecideErrors, Unjudged atomic.Int64
	// Forgotten counts the computers dropped for being silent (ForgetAfter).
	Forgotten atomic.Int64
	// Dropped counts the reports and warnings of computers not taken because
	// the instance was full (MaxComputers).
	Dropped atomic.Int64
	// KindsOverflow counts the kinds of part seen past maxKinds, which are not
	// told apart.
	KindsOverflow atomic.Int64
	// Capped is how many changes and warnings went to the core without a
	// verdict because a cap held the question back: the day's tokens, the
	// core's allowance, or one question a laptop in gateJudgeEvery.
	Capped atomic.Int64
	// Warnings is how many warnings laptops gave, Forecasts how many were
	// told to the core; Foreseen is how many laptops turned not ready after
	// a warning, Unforeseen how many with none.
	Warnings, Forecasts, Foreseen, Unforeseen atomic.Int64
	// Persons is how many changes and warnings went to an owner's spot.
	Persons atomic.Int64
	// lastDecideError is why the decision model last did not answer.
	lastDecideError atomic.Value
}

type judged struct {
	prev   *Report
	cur    Report
	mark   uint64
	wasBad bool
	warn   *Warning // set when a warning is judged and not a change
	// asked is when the model was asked about the laptop before this change
	// stamped it, given back when a cap or the core's hold keeps the question.
	asked int64
	// owner is set when the owner's spot is asked first, tries how often it was.
	owner string
	tries int
	// fresh says the state is new, or due to be told whole again: without it the
	// report is only for an owner's spot that does not know the laptop.
	fresh bool
	// at is when it was queued, by this instance's clock: the laptop's own may be
	// another. What the owner's spot is told is put in order by it.
	at time.Time
	// evs is what the owner's spot is told, made once, and done how many it took,
	// so a try after a failure goes on where the last one ended.
	evs  []events.Event
	done int
	kept bool // the spot did not drop all of them
}

// NewGate returns a Gate; Start runs it.
func NewGate(o GateOptions) *Gate {
	if o.Whole <= 0 {
		o.Whole = DefaultWhole
	}
	if o.ForgetAfter <= 0 {
		o.ForgetAfter = DefaultForgetAfter
	}
	if o.ForgetAfter < 2*liveWindow {
		o.ForgetAfter = 2 * liveWindow
	}
	if o.MaxComputers <= 0 {
		o.MaxComputers = DefaultMaxComputers
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	g := &Gate{opts: o, marks: map[string]mark{}, reports: map[string]json.RawMessage{}, fores: map[string]fore{}, owners: map[string]string{}, lines: map[string][]judged{}, judge: make(chan judged, gateQueue)}
	g.load()
	// Nothing was told yet, not even that there is no laptop: what an earlier run
	// said of one that is gone stands until this one speaks.
	g.toldNumbers = [3]int{-1}
	return g
}

// Len is how many computers the instance knows.
func (g *Gate) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.marks)
}

// forgetSilentLocked drops the computers not heard of for ForgetAfter, and
// their warnings. The caller holds the lock.
func (g *Gate) forgetSilentLocked() {
	gone := g.opts.Now().Add(-g.opts.ForgetAfter).Unix()
	for host, m := range g.marks {
		if max(m.seen, m.whole) < gone {
			g.forgetLocked(host)
		}
	}
}

func (g *Gate) forgetLocked(host string) {
	delete(g.marks, host)
	delete(g.reports, host)
	delete(g.fores, host)
	delete(g.owners, host)
	g.Forgotten.Add(1)
	g.dirty = true
}

// Forget drops the computers of hosts: they were revoked and report no more.
func (g *Gate) Forget(hosts []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, host := range hosts {
		if _, known := g.marks[host]; known {
			g.forgetLocked(host)
		}
	}
}

// roomLocked reports whether the instance may keep one more computer (when
// marks) or one more warning (otherwise). A full instance forgets the silent
// computers and the warnings that no longer hold, at most once in
// gateMakeRoomEvery, and is full again if that frees nothing. The caller
// holds the lock.
func (g *Gate) roomLocked(marks bool) bool {
	size := func() int {
		if marks {
			return len(g.marks)
		}
		return len(g.fores)
	}
	if size() < g.opts.MaxComputers {
		return true
	}
	now := g.opts.Now()
	if now.Sub(g.roomMade) >= gateMakeRoomEvery {
		g.roomMade = now
		g.forgetSilentLocked()
		holds := now.Add(-forecastHolds).Unix()
		for host, f := range g.fores {
			if f.at < holds {
				delete(g.fores, host)
				g.dirty = true
			}
		}
	}
	if size() < g.opts.MaxComputers {
		return true
	}
	g.Dropped.Add(1)
	return false
}

// NeedAttention is what needs attention among the computers the instance
// knows; a computer silent for ForgetAfter is forgotten first.
func (g *Gate) NeedAttention() Attention {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.forgetSilentLocked()
	a := Attention{ByKind: map[string]int{}}
	live := g.opts.Now().Add(-liveWindow).Unix()
	fresh := g.opts.Now().Add(-attentionNew).Unix()
	type one struct {
		host  string
		since int64
		note  string
	}
	var bad []one
	for host, m := range g.marks {
		if max(m.seen, m.whole) < live {
			a.Silent++
			continue
		}
		a.Of++
		if !m.bad {
			continue
		}
		bad = append(bad, one{host, m.since, m.note})
		a.ByKind[g.kindName(m.why)]++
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
			g.dirty = true
			continue
		}
		if m, ok := g.marks[host]; ok && max(m.seen, m.whole) < live {
			continue
		}
		if f.calm {
			// The decision model found it harmless: the laptop counts as ready,
			// as List shows it.
			continue
		}
		a.Forecast++
	}
	for _, b := range bad {
		a.Names, a.Notes = append(a.Names, b.host), append(a.Notes, b.note)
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
// kind has no place (0, counted in KindsOverflow) and shows as "other" and not
// as another kind. The caller holds the lock.
func (g *Gate) kindPlace(k string) uint8 {
	if k == "" {
		return 0
	}
	for i, have := range g.kinds {
		if have == k {
			return uint8(i + 1)
		}
	}
	if len(g.kinds) >= maxKinds {
		g.KindsOverflow.Add(1)
		return 0
	}
	g.kinds = append(g.kinds, k)
	return uint8(len(g.kinds))
}

func (g *Gate) kindName(why uint8) string {
	if why == 0 || int(why) > len(g.kinds) {
		return ""
	}
	return g.kinds[why-1]
}

func (g *Gate) tellState() {
	a := g.NeedAttention()
	g.toldState, g.toldNumbers = g.opts.Now(), a.numbers()
	if g.opts.State != nil {
		g.opts.State(a)
	}
}

// numbers is how many computers report, need attention and are silent.
func (a Attention) numbers() [3]int { return [3]int{a.Of, a.Need, a.Silent} }

func markText(v uint64) string { return strconv.FormatUint(v, 16) }

func state(r Report, m uint64, v *Verdict, wasBad bool) State {
	c := State{Host: r.Host, Description: r.Description, Build: r.Build, At: r.At, Mark: markText(m), Verdict: v, Recovered: wasBad && healthy(r)}
	for _, p := range r.Parts {
		c.Parts = append(c.Parts, StatePart(p))
	}
	return c
}

// maxAttentionNote bounds what a mark keeps of a laptop's own words.
const maxAttentionNote = 160

// noteOf is what r says of its parts that are not ready, in the laptop's own
// words; a part with no note is named.
func noteOf(r Report) string {
	var out []string
	for _, p := range r.Parts {
		if p.Ready {
			continue
		}
		note := strings.Join(strings.Fields(p.Note), " ")
		if note == "" {
			note = strings.TrimSpace(p.Kind+" "+p.Name) + " not ready"
		}
		out = append(out, note)
	}
	return cut(strings.Join(out, "; "), maxAttentionNote)
}

func healthy(r Report) bool {
	for _, p := range r.Parts {
		if !p.Ready {
			return false
		}
	}
	return true
}

// keepReportLocked keeps r as the last report of its laptop. The caller holds
// the lock.
func (g *Gate) keepReportLocked(r Report) {
	delete(g.reports, r.Host)
	if len(g.reports) >= maxReports {
		return
	}
	if raw, err := json.Marshal(r); err == nil && len(raw) <= maxKept {
		g.reports[r.Host] = raw
	}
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
	if !known && !g.roomLocked(true) {
		g.mu.Unlock()
		return
	}
	g.keepReportLocked(r)
	owner := g.ownerLocked(r.Host)
	// An owner's spot is told of a change, and of the laptop itself once.
	fresh := !known || old.state != m || now.Unix()-old.whole >= int64(g.opts.Whole/time.Second)
	owned := owner != "" && (!known || old.state != m || old.owner != owner)
	if !owned && !fresh {
		if now.Unix()-old.seen >= int64(liveWindow/time.Second)/2 {
			// Kept in File now and then, so a run after this one knows who
			// reported lately and forgets the silent ones in time.
			g.dirty = true
		}
		old.seen = now.Unix()
		if old.bad && old.note == "" {
			// Marks read from File have no note.
			old.note = noteOf(r)
		}
		g.marks[r.Host] = old
		g.mu.Unlock()
		return
	}
	wasBad := known && old.bad
	next := mark{state: m, whole: now.Unix(), bad: !healthy(r), asked: old.asked, seen: now.Unix(), owner: old.owner, told: old.told, owed: old.owed}
	if !fresh {
		next.whole = old.whole
	}
	if next.bad {
		next.why, next.since, next.note = g.kindOf(r), now.Unix(), noteOf(r)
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
	if owner != "" && fresh {
		g.synced = 0
	}
	if owned && g.askPersonLocked(judged{cur: r, mark: m, wasBad: wasBad, asked: old.asked, owner: owner, fresh: fresh}) {
		g.mu.Unlock()
		g.Changes.Add(1)
		return
	}
	if !fresh {
		g.mu.Unlock()
		return // there was no room, and nothing is new: the next report tries again
	}
	// A verdict is asked when a part is not ready and that state is new. A
	// computer whose parts are all ready again needs no judging.
	ask := g.opts.Decide != nil && !healthy(r) && (!known || old.state != m)
	if ask && now.Unix()-old.asked < int64(gateJudgeEvery/time.Second) {
		// Its parts come and go: the core is told, the model was asked already.
		ask = false
		g.Capped.Add(1)
	}
	if ask && !g.mayDecideLocked() {
		// A cap or the core's hold keeps the question: the change goes to the core
		// without a verdict, and the laptop is not marked as asked, so the next
		// change after the hold is judged.
		ask = false
		g.Capped.Add(1)
	}
	if ask {
		next.asked = now.Unix()
		g.marks[r.Host] = next
	}
	if !ask {
		g.changed = append(g.changed, state(r, m, nil, wasBad))
		g.mu.Unlock()
		g.Changes.Add(1)
		return
	}
	g.mu.Unlock()
	g.Changes.Add(1)
	select {
	case g.judge <- judged{cur: r, mark: m, wasBad: wasBad, asked: old.asked}:
	default:
		g.Unjudged.Add(1)
		g.mu.Lock()
		g.changed = append(g.changed, state(r, m, nil, wasBad))
		g.mu.Unlock()
	}
}

func (g *Gate) decide(ctx context.Context, j judged) *Verdict {
	if g.opts.Decide == nil {
		g.mu.Lock()
		g.changed = append(g.changed, state(j.cur, j.mark, nil, j.wasBad))
		g.mu.Unlock()
		return nil
	}
	if !g.mayDecide() {
		g.Capped.Add(1)
		g.mu.Lock()
		// The question was not asked: it is not marked as asked.
		if m, ok := g.marks[j.cur.Host]; ok && m.state == j.mark {
			m.asked = j.asked
			g.marks[j.cur.Host] = m
			g.dirty = true
		}
		g.changed = append(g.changed, state(j.cur, j.mark, nil, j.wasBad))
		g.mu.Unlock()
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	v, err := g.opts.Decide.Decide(c, j.prev, j.cur)
	cancel()
	g.metered()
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
			// The computer stays known, with what was asked of the model: it is
			// told whole at its next report, and not judged again.
			if m, ok := g.marks[c.Host]; ok {
				m.whole = 0
				g.marks[c.Host] = m
			}
		}
		g.changed = g.changed[over:]
		g.dirty = true
	}
	g.mu.Unlock()
}

// save writes what the gate knows to File when it changed, so a spot that
// was suspended does not take every laptop for a new one when it runs again,
// does not look into a kind of problem a second time, and does not start the
// day's allowances anew.
func (g *Gate) save() {
	if g.opts.File == "" {
		return
	}
	g.mu.Lock()
	if !g.dirty {
		g.mu.Unlock()
		return
	}
	out := savedGate{V: savedVersion, Marks: make(map[string]savedMark, len(g.marks)), Fores: make(map[string]savedFore, len(g.fores)), Day: g.spend.day, DecisionTokens: g.spend.tokens, Held: g.spend.held}
	if o := g.spend.owed; o != (Usage{}) {
		out.Owed = &savedUsage{Model: o.Model, Calls: o.Calls, Input: o.Input, Output: o.Output}
	}
	for h, m := range g.marks {
		out.Marks[h] = savedMark{State: m.state, Whole: m.whole, Bad: m.bad, Kind: g.kindName(m.why), Since: m.since, Asked: m.asked, Seen: m.seen, Owner: m.owner, Told: m.told, Owed: m.owed}
	}
	for h, f := range g.fores {
		out.Fores[h] = savedFore{Key: f.key, Reason: f.reason, Said: f.said, At: f.at, Calm: f.calm}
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

// load reads what an earlier run wrote: the whole of it, or the marks alone
// as a run before the allowances wrote them.
func (g *Gate) load() {
	if g.opts.File == "" {
		return
	}
	raw, err := os.ReadFile(g.opts.File)
	if err != nil {
		return
	}
	var in savedGate
	if json.Unmarshal(raw, &in) != nil || in.V != savedVersion {
		in = savedGate{}
		if json.Unmarshal(raw, &in.Marks) != nil {
			return
		}
	}
	for h, m := range in.Marks {
		g.marks[h] = mark{state: m.State, whole: m.Whole, bad: m.Bad, why: g.kindPlace(m.Kind), since: m.Since, asked: m.Asked, seen: max(m.Seen, m.Whole), owner: m.Owner, told: m.Told, owed: m.Owed}
		if m.Owner != "" {
			g.owners[h] = m.Owner // until the core gives its list
		}
	}
	for h, f := range in.Fores {
		g.fores[h] = fore{key: f.Key, reason: cut(f.Reason, MaxName), said: f.Said, at: f.At, calm: f.Calm}
	}
	g.spend.day, g.spend.tokens, g.spend.held = in.Day, in.DecisionTokens, in.Held
	if o := in.Owed; o != nil {
		g.spend.owed = Usage{Model: o.Model, Calls: o.Calls, Input: o.Input, Output: o.Output}
	}
}

// savedVersion marks a File that holds more than the marks.
const savedVersion = 2

// savedGate is what File holds.
type savedGate struct {
	V     int                  `json:"v"`
	Marks map[string]savedMark `json:"marks"`
	Fores map[string]savedFore `json:"fores,omitempty"`
	// Day is the UTC day the two counts below are of.
	Day            string `json:"day,omitempty"`
	DecisionTokens int64  `json:"decisionTokens,omitempty"`
	// Held is whether the core held the decision model's calls that day, and
	// Owed what its calls cost that the core was not told yet.
	Held bool        `json:"held,omitempty"`
	Owed *savedUsage `json:"owed,omitempty"`
}

// savedUsage is Usage as File holds it.
type savedUsage struct {
	Model  string `json:"m,omitempty"`
	Calls  int64  `json:"c,omitempty"`
	Input  int64  `json:"i,omitempty"`
	Output int64  `json:"o,omitempty"`
}

// savedMark is a mark as File holds it.
type savedMark struct {
	State uint64   `json:"s"`
	Whole int64    `json:"w"`
	Bad   bool     `json:"b,omitempty"`
	Kind  string   `json:"k,omitempty"`
	Since int64    `json:"n,omitempty"`
	Asked int64    `json:"a,omitempty"`
	Seen  int64    `json:"e,omitempty"`
	Owner string   `json:"o,omitempty"`
	Told  []string `json:"t,omitempty"`
	Owed  bool     `json:"d,omitempty"`
}

// savedFore is a laptop's warning as File holds it.
type savedFore struct {
	Key    uint64   `json:"k"`
	Reason string   `json:"r,omitempty"`
	Said   []string `json:"s,omitempty"`
	At     int64    `json:"a"`
	Calm   bool     `json:"c,omitempty"`
}

// Start runs the gate until ctx ends.
func (g *Gate) Start(ctx context.Context) error {
	// What the core holds back is asked first: a hold kept from an earlier run
	// stands until the core says whether it still does.
	g.tellUsage()
	var wg sync.WaitGroup
	if g.opts.Decide != nil || g.opts.Person != nil {
		for range gateDeciders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case j := <-g.judge:
						switch {
						case j.owner != "":
							g.personLine(ctx, j.owner)
						case j.warn != nil:
							g.foresee(ctx, j)
						default:
							g.decide(ctx, j)
						}
					}
				}
			}()
		}
	}
	// What is due once a minute is also done as soon as a report comes and a
	// minute has passed since: a spot that sleeps between reports is not awake
	// long enough for the minute's ticker. Wall time, in seconds, since the
	// monotonic clock need not run while the spot is a snapshot.
	var last, heard int64
	everyMinute := func() {
		last, heard = g.opts.Now().Unix(), g.Reports.Load()
		g.tellUsage()
		g.save()
		g.tellState()
		g.opts.Log.Info("laptops: a minute of this instance", "computers", g.Len(), "reports", g.Reports.Load(), "changes", g.Changes.Load(),
			"decisions", g.Decisions.Load(), "decideErrors", g.DecideErrors.Load(), "unjudged", g.Unjudged.Load(), "capped", g.Capped.Load(), "decisionTokens", g.DecisionTokens(), "persons", g.Persons.Load(), "warnings", g.Warnings.Load(), "forecasts", g.Forecasts.Load(),
			"foreseen", g.Foreseen.Load(), "unforeseen", g.Unforeseen.Load(), "lastDecideError", g.lastDecideError.Load())
	}
	changed, minute := time.NewTicker(gateChangedEvery), time.NewTicker(gateHeardEvery)
	defer changed.Stop()
	defer minute.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			g.tellUsage()
			g.save()
			return nil
		case <-changed.C:
			g.flushChanged()
			g.syncOwners(ctx)
			if g.Reports.Load() != heard && g.opts.Now().Unix()-last >= int64(gateHeardEvery/time.Second) {
				everyMinute()
				minute.Reset(gateHeardEvery)
			}
			if g.opts.Now().Sub(g.toldState) >= gateNumbersEvery && g.NeedAttention().numbers() != g.toldNumbers {
				g.tellState()
			}
		case <-minute.C:
			everyMinute()
		}
	}
}
