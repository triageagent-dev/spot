package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestGate_ListPutsAttentionFirstAndPages: the laptops that need attention
// come first, then those that warn, then those that report, then the silent
// ones; a query narrows by name; pages follow on.
func TestGate_ListPutsAttentionFirstAndPages(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }})
	rep := func(host string, ready bool) {
		g.Observe(Report{Host: host, At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: ready}}})
	}
	rep("old-1", true)
	now = now.Add(liveWindow + time.Minute)
	for i := 0; i < 5; i++ {
		rep(fmt.Sprintf("ok-%d", i), true)
	}
	rep("bad-1", false)

	p := g.List("", "", 0, 3)
	if p.Known != 7 || p.Reporting != 6 || p.Need != 1 || p.Silent != 1 || p.Matched != 7 || len(p.Rows) != 3 {
		t.Fatalf("page: %+v", p)
	}
	if p.Rows[0].Host != "bad-1" || p.Rows[0].State != "attention" || p.Rows[0].Kind != "volume" || p.Rows[1].Host != "ok-0" {
		t.Fatalf("order: %+v", p.Rows)
	}
	if r := string(g.List("bad-1", "", 0, 1).Rows[0].Report); !strings.Contains(r, `"name":"disk0","kind":"volume","ready":false`) {
		t.Fatalf("the laptop's report: %s", r)
	}
	if r := p.Rows[0].Report; r != nil {
		t.Fatalf("a row of the list carries its report: %s", r)
	}
	last := g.List("", "", 6, 3)
	if len(last.Rows) != 1 || last.Rows[0].Host != "old-1" || last.Rows[0].State != "silent" {
		t.Fatalf("last page: %+v", last.Rows)
	}
	if q := g.List("OK-3", "", 0, 0); q.Matched != 1 || q.Rows[0].Host != "ok-3" {
		t.Fatalf("query: %+v", q)
	}
	if s := g.List("", "silent", 0, 0); s.Matched != 1 || s.Rows[0].Host != "old-1" || s.Known != 7 || s.Need != 1 {
		t.Fatalf("silent only: %+v", s)
	}
	if s := g.List("ok", "attention", 0, 0); s.Matched != 0 || len(s.Rows) != 0 {
		t.Fatalf("name and state: %+v", s)
	}
	if s := g.List("", "sideways", 0, 0); s.Matched != 7 {
		t.Fatalf("an unknown state filters nothing: %+v", s)
	}
}

// calm is a decision model that finds a warning harmless.
type calm struct{ yes }

func (*calm) Foresee(context.Context, string, string, Warning) (Verdict, error) {
	return Verdict{Attention: false, Summary: "a past gap, nothing to do"}, nil
}

// TestGate_ListShowsAWarningTheModelFoundHarmlessAsReady: a laptop warns of
// itself; once the decision model says no person needs to act, it is listed
// ready, and a repeat of the same warning keeps it so.
func TestGate_ListShowsAWarningTheModelFoundHarmlessAsReady(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Decide: &calm{}})
	g.Observe(Report{Host: "mac", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	g.Warn("mac", Warning{Part: "link", Kind: "spot", Reason: "SpotCouldNotConnect", Message: "could not reach the core from 18:20 to 18:26"})
	if p := g.List("", "", 0, 0); p.Warning != 1 || p.Rows[0].State != "warning" {
		t.Fatalf("before the verdict: %+v", p)
	}
	g.foresee(context.Background(), <-g.judge)
	if p := g.List("", "", 0, 0); p.Warning != 0 || p.Rows[0].State != "ready" {
		t.Fatalf("after a calm verdict: %+v", p)
	}
	g.Warn("mac", Warning{Part: "link", Kind: "spot", Reason: "SpotCouldNotConnect", Message: "could not reach the core from 18:20 to 18:26"})
	if p := g.List("", "", 0, 0); p.Rows[0].State != "ready" {
		t.Fatalf("a repeat of a calm warning: %+v", p)
	}
}

// flaky finds a warning harmless until it is told to fail or to find it needs
// a person.
type flaky struct {
	yes
	fail, attention bool
}

func (f *flaky) Foresee(context.Context, string, string, Warning) (Verdict, error) {
	if f.fail {
		return Verdict{}, errors.New("the decision model does not answer")
	}
	return Verdict{Attention: f.attention, Summary: "a past gap, nothing to do"}, nil
}

// TestGate_AHarmlessWarningIsReadyEverywhereAndStaysSoUntilAFreshVerdict: the
// count of laptops that warn and the answer about one laptop agree with List;
// a verdict that no question renewed (the model did not answer, a cap or the
// core's hold stopped it, the queue was full) stands, and a fresh one that
// finds the warning serious replaces it.
func TestGate_AHarmlessWarningIsReadyEverywhereAndStaysSoUntilAFreshVerdict(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	model := &flaky{}
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Decide: model})
	g.Observe(Report{Host: "mac", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	w := Warning{Part: "link", Kind: "spot", Reason: "SpotCouldNotConnect", Message: "could not reach the core"}
	g.Warn("mac", w)
	if a := g.NeedAttention(); a.Forecast != 1 {
		t.Fatalf("before the verdict: %+v", a)
	}
	g.foresee(context.Background(), <-g.judge)
	if a := g.NeedAttention(); a.Forecast != 0 {
		t.Fatalf("a warning found harmless still counts: %+v", a)
	}
	if got := g.Lookup("mac"); strings.Contains(got, "it warns of") {
		t.Fatalf("a warning found harmless is told as a warning: %s", got)
	}
	ready := func(why string) {
		t.Helper()
		if p := g.List("", "", 0, 0); p.Warning != 0 || p.Rows[0].State != "ready" {
			t.Fatalf("%s: the verdict did not stand: %+v", why, p)
		}
	}
	again := func() {
		now = now.Add(DefaultWhole + time.Minute)
		g.Observe(Report{Host: "mac", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
		g.Warn("mac", w)
	}

	// The model does not answer.
	model.fail = true
	again()
	g.foresee(context.Background(), <-g.judge)
	ready("the model failed")

	// A cap or the core's hold stops the question.
	g.mu.Lock()
	g.spend.held = true
	g.mu.Unlock()
	again()
	g.foresee(context.Background(), <-g.judge)
	ready("the core holds the calls")
	g.mu.Lock()
	g.spend.held = false
	g.mu.Unlock()

	// The queue is full, so the warning goes to the core unjudged.
	for len(g.judge) < cap(g.judge) {
		g.judge <- judged{}
	}
	again()
	ready("the queue was full")
	for len(g.judge) > 0 {
		<-g.judge
	}

	// A fresh verdict that finds it serious replaces the old one.
	model.fail, model.attention = false, true
	again()
	g.foresee(context.Background(), <-g.judge)
	if p := g.List("", "", 0, 0); p.Warning != 1 || p.Rows[0].State != "warning" {
		t.Fatalf("a fresh verdict was not taken: %+v", p)
	}
	if a := g.NeedAttention(); a.Forecast != 1 {
		t.Fatalf("after the fresh verdict: %+v", a)
	}
}

// What a laptop gives as the reason of a warning is its own text: it takes no
// place in the kinds the instance tells apart, which the laptops' parts need.
func TestGate_AWarningsReasonTakesNoPlaceInTheKinds(t *testing.T) {
	g := NewGate(GateOptions{})
	for i := range 3 * maxKinds {
		g.Warn(fmt.Sprintf("lap-%d", i), Warning{Part: "p", Kind: "k", Reason: fmt.Sprintf("Reason%d", i), Message: "m"})
	}
	if len(g.kinds) != 0 {
		t.Fatalf("%d kinds were taken from reasons", len(g.kinds))
	}
	g.Observe(Report{Host: "late", At: time.Now(), Parts: []Part{{Name: "disk0", Kind: "volume", Ready: false}}})
	if a := g.NeedAttention(); a.ByKind["volume"] != 1 || g.KindsOverflow.Load() != 0 {
		t.Fatalf("a part's kind found no place: %v", a.ByKind)
	}
	for _, msg := range []string{"zed crashed 3 times", "oahd crashed 4 times", "zed crashed 5 times"} {
		g.Warn("lap-crash", Warning{Kind: "Program", Part: "system", Reason: "ProgramCrashes", Message: msg})
	}
	if f := g.fores["lap-crash"]; f.text() != "oahd crashed 4 times; zed crashed 5 times" {
		t.Fatalf("what a laptop warned of: %q", f.text())
	}
	if g.fores["lap-7"].reason != "Reason7" {
		t.Fatalf("the reason was not kept: %+v", g.fores["lap-7"])
	}
}
