package fleet

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A laptop whose change was not kept (the core was away past gatePending)
// stays known with what the decision model was asked, and is told whole at its
// next report without the model being asked again.
func TestGate_TrimmingWhatWaitsKeepsTheLaptopKnown(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	model := &yes{}
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Decide: model, Send: func(*Payload) bool { return false }})
	g.Observe(laptop("first", false))
	g.decide(context.Background(), <-g.judge)
	if model.asked != 1 {
		t.Fatalf("asked %d times", model.asked)
	}
	for i := 0; len(g.changed) < gatePending+1; i++ {
		g.mu.Lock()
		g.changed = append(g.changed, State{Host: fmt.Sprintf("filler-%d", i)})
		g.mu.Unlock()
	}
	g.flushChanged() // the core does not take it: what is over gatePending goes
	g.mu.Lock()
	m, known := g.marks["first"]
	asked, kept := m.asked, len(g.changed)
	g.mu.Unlock()
	if !known || asked == 0 || kept != gatePending {
		t.Fatalf("after the trim known=%v asked=%d kept=%d", known, asked, kept)
	}
	g.mu.Lock()
	g.changed = nil
	g.mu.Unlock()
	now = now.Add(time.Minute)
	g.Observe(laptop("first", false))
	if model.asked != 1 || len(g.judge) != 0 {
		t.Fatalf("the model was asked again about a known laptop (%d)", model.asked)
	}
	if len(g.changed) != 1 || g.changed[0].Host != "first" {
		t.Fatalf("the laptop was not told again whole: %+v", g.changed)
	}
}

// An instance keeps at most MaxComputers: a computer it does not know is not
// taken while it is full, one it knows still is, and room is made by
// forgetting the silent.
func TestGate_AFullInstanceTakesNoNewComputer(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }, MaxComputers: 3, ForgetAfter: time.Hour})
	for i := range 3 {
		g.Observe(laptop(fmt.Sprintf("lap-%d", i), true))
	}
	g.Observe(laptop("extra", true))
	if g.Len() != 3 || g.Dropped.Load() != 1 {
		t.Fatalf("known=%d dropped=%d, want 3 and 1", g.Len(), g.Dropped.Load())
	}
	g.Observe(laptop("lap-1", false))
	if a := g.NeedAttention(); a.Need != 1 {
		t.Fatalf("a known laptop was not taken: %+v", a)
	}
	// Warnings of unknown computers are bounded the same way.
	for i := range 5 {
		g.Warn(fmt.Sprintf("w-%d", i), Warning{Part: "p", Kind: "k", Message: "m"})
	}
	if len(g.fores) != 3 {
		t.Fatalf("%d warnings kept, want 3", len(g.fores))
	}
	// The silent are forgotten to make room.
	now = now.Add(2*liveWindow + time.Minute)
	g.Observe(laptop("late", true))
	if _, ok := g.marks["late"]; !ok || g.Len() != 1 {
		t.Fatalf("no room was made: known=%d", g.Len())
	}
}

// A kind of part past maxKinds is not told as another kind: it has no place
// and is counted.
func TestGate_AKindPastTheBoundIsNotTakenForAnother(t *testing.T) {
	g := NewGate(GateOptions{})
	for i := range maxKinds + 5 {
		g.Observe(Report{Host: fmt.Sprintf("lap-%d", i), At: time.Now(), Parts: []Part{{Name: "p", Kind: fmt.Sprintf("kind-%d", i), Ready: false}}})
	}
	a := g.NeedAttention()
	if a.ByKind["kind-"+fmt.Sprint(maxKinds-1)] != 1 {
		t.Fatalf("the last kind with a place: %v", a.ByKind)
	}
	if a.ByKind[""] != 5 || g.KindsOverflow.Load() != 5 {
		t.Fatalf("by kind %v, overflow %d: want 5 laptops of no kind", a.ByKind, g.KindsOverflow.Load())
	}
}
