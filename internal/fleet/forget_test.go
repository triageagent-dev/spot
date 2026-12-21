package fleet

import (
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

	now = now.Add(time.Hour)
	rep("on", true) // unchanged: not told whole, but heard of
	a := g.NeedAttention()
	if a.Of != 1 || a.Need != 0 || a.Silent != 2 {
		t.Fatalf("an hour on, one reports: got of=%d need=%d silent=%d", a.Of, a.Need, a.Silent)
	}

	now = now.Add(13 * time.Hour)
	rep("on", true)
	a = g.NeedAttention()
	if a.Of != 1 || a.Silent != 0 || g.Len() != 1 || g.Forgotten.Load() != 2 {
		t.Fatalf("past ForgetAfter: got of=%d silent=%d known=%d forgotten=%d", a.Of, a.Silent, g.Len(), g.Forgotten.Load())
	}
}

// TestGate_ForgetAfterIsNeverUnderTwiceWhole: a laptop told whole only every
// Whole is not forgotten between two of its whole reports.
func TestGate_ForgetAfterIsNeverUnderTwiceWhole(t *testing.T) {
	g := NewGate(GateOptions{ForgetAfter: time.Minute})
	if g.opts.ForgetAfter != 2*DefaultWhole {
		t.Fatalf("ForgetAfter = %v, want %v", g.opts.ForgetAfter, 2*DefaultWhole)
	}
}
