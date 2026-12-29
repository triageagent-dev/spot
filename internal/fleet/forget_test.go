package fleet

import (
	"strings"
	"testing"
	"time"
)

// TestGate_CountsReportingLaptopsAndForgetsSilentOnes: a laptop that stopped
// reporting leaves the count of those reporting at once, is told as silent,
// and is forgotten after ForgetAfter; one that keeps reporting the same state
// stays counted although it is told whole only every 6h.
func TestGate_CountsReportingLaptopsAndForgetsSilentOnes(t *testing.T) {
	now := time.Now()
	g := NewGate(GateOptions{Now: func() time.Time { return now }, ForgetAfter: 13 * time.Hour})
	rep := func(host string, ready bool) {
		g.Observe(Report{Host: host, At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: ready}}})
	}
	rep("on", true)
	rep("off", false)
	rep("old", true)

	now = now.Add(liveWindow + time.Minute)
	rep("on", true) // unchanged: not told whole, but heard of
	a := g.NeedAttention()
	if a.Of != 1 || a.Need != 0 || a.Silent != 2 {
		t.Fatalf("past the live window, one reports: got of=%d need=%d silent=%d", a.Of, a.Need, a.Silent)
	}

	now = now.Add(13 * time.Hour)
	rep("on", true)
	a = g.NeedAttention()
	if a.Of != 1 || a.Silent != 0 || g.Len() != 1 || g.Forgotten.Load() != 2 {
		t.Fatalf("past ForgetAfter: got of=%d silent=%d known=%d forgotten=%d", a.Of, a.Silent, g.Len(), g.Forgotten.Load())
	}
}

// TestGate_ForgetAfterIsNeverUnderTwiceTheLiveWindow: a laptop is not
// forgotten before it could have turned silent.
func TestGate_ForgetAfterIsNeverUnderTwiceTheLiveWindow(t *testing.T) {
	g := NewGate(GateOptions{ForgetAfter: time.Minute})
	if g.opts.ForgetAfter != 2*liveWindow {
		t.Fatalf("ForgetAfter = %v, want %v", g.opts.ForgetAfter, 2*liveWindow)
	}
}

// TestGate_ForgetsBySilenceNotByTheLastWholeReport: a laptop that keeps
// reporting the same state is not forgotten although it was last told whole
// long ago; one that stopped is, also after a restart from File.
func TestGate_ForgetsBySilenceNotByTheLastWholeReport(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	file := t.TempDir() + "/laptops.json"
	opts := GateOptions{Now: func() time.Time { return now }, ForgetAfter: 30 * time.Minute, File: file}
	g := NewGate(opts)
	rep := func(g *Gate, host string) {
		g.Observe(Report{Host: host, At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	}
	rep(g, "steady")
	rep(g, "gone")
	for i := 0; i < 50; i++ {
		now = now.Add(10 * time.Minute)
		rep(g, "steady")
	}
	g.save()
	g = NewGate(opts)
	a := g.NeedAttention()
	if a.Of != 1 || a.Silent != 0 || g.Len() != 1 || g.Forgotten.Load() != 1 {
		t.Fatalf("after a restart: of=%d silent=%d known=%d forgotten=%d", a.Of, a.Silent, g.Len(), g.Forgotten.Load())
	}
}

// TestGate_LookupListsTheFewReporting: a question that names no laptop lists
// those reporting when they are few.
func TestGate_LookupListsTheFewReporting(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }})
	g.Observe(Report{Host: "beta-win", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	g.Observe(Report{Host: "alpha-mac", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	if got := g.Lookup("which laptops report now?"); !strings.Contains(got, "Reporting now: alpha-mac, beta-win.") {
		t.Fatalf("lookup: %s", got)
	}
}

// TestGate_ChangedNumbersAreToldSoon: a spot sleeps soon after a report, so a
// laptop that comes is told of within seconds and not at the minute.
func TestGate_ChangedNumbersAreToldSoon(t *testing.T) {
	told := make(chan Attention, 8)
	g := NewGate(GateOptions{State: func(a Attention) { told <- a }})
	go func() { _ = g.Start(t.Context()) }()
	g.Observe(Report{Host: "lap", At: time.Now(), Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	select {
	case a := <-told:
		if a.Of != 1 {
			t.Fatalf("told %d reporting, want 1", a.Of)
		}
	case <-time.After(gateNumbersEvery + 2*gateChangedEvery):
		t.Fatal("the laptop that came was not told of")
	}
}

// A run of the spot that knows no laptop says so once: what an earlier run said
// of one that is gone ends there.
func TestGate_ANewRunWithNoLaptopTellsItsState(t *testing.T) {
	told := make(chan Attention, 1)
	g := NewGate(GateOptions{State: func(a Attention) { told <- a }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = g.Start(ctx) }()
	select {
	case a := <-told:
		if a.Of != 0 || a.Need != 0 {
			t.Fatalf("told %+v", a)
		}
	case <-time.After(2*gateChangedEvery + time.Second):
		t.Fatal("a run with no laptop said nothing")
	}
}
