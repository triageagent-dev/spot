package fleet

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"
)

func laptop(host string, diskReady bool, free string) Report {
	return Report{Host: host, Description: "ThinkPad", At: time.Unix(1_800_000_000, 0), Parts: []Part{
		{Name: "C:", Kind: "Volume", Ready: diskReady, Note: free + " free"},
		{Name: "battery", Kind: "Battery", Ready: true, Note: "holds 90% of its design capacity"},
		{Name: "memory", Kind: "Memory", Ready: true, Note: "61% in use"},
	}}
}

type fixedDecider struct {
	mu    sync.Mutex
	asked []string
}

func (d *fixedDecider) Decide(_ context.Context, _ *Report, cur Report) (Verdict, error) {
	d.mu.Lock()
	d.asked = append(d.asked, cur.Host)
	d.mu.Unlock()
	return Verdict{Attention: !healthy(cur), Reason: "storage"}, nil
}

// A laptop is told whole at first sight, then only named while its state
// stays; a reading that moves is not a change. When a part stops being ready
// the decision model is asked once and the core told with its verdict. A mark
// the core sends from another instance is taken as told.
func TestGate_OnlyAChangeOfStateIsTold(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var sent []*Payload
	dec := &fixedDecider{}
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Decide: dec, Log: slog.New(slog.DiscardHandler),
		Send: func(p *Payload) bool { sent = append(sent, p); return true }})

	g.Observe(laptop("lap-a", true, "200 GB"))
	g.flushChanged()
	if len(sent) != 1 || len(sent[0].Changed) != 1 || sent[0].Changed[0].Verdict != nil || len(sent[0].Changed[0].Parts) != 3 {
		t.Fatalf("first sight: %+v", sent)
	}
	g.Observe(laptop("lap-a", true, "150 GB"))
	g.flushChanged()
	g.flushHeard()
	if len(sent) != 2 || len(sent[1].Heard) != 1 || sent[1].Heard[0].Host != "lap-a" || sent[1].Heard[0].Mark != sent[0].Changed[0].Mark {
		t.Fatalf("an unchanged laptop: %+v", sent[1:])
	}
	if len(dec.asked) != 0 {
		t.Fatalf("the model was asked about a healthy laptop: %v", dec.asked)
	}

	g.Observe(laptop("lap-a", false, "2 GB"))
	g.decide(context.Background(), <-g.judge)
	g.flushChanged()
	if len(sent) != 3 || sent[2].Changed[0].Verdict == nil || !sent[2].Changed[0].Verdict.Attention {
		t.Fatalf("a change: %+v", sent[2:])
	}
	g.Observe(laptop("lap-a", false, "1 GB"))
	if len(g.judge) != 0 {
		t.Error("the model is asked again while the state stays")
	}

	// Another instance told the core lap-b; this one hears its mark and does
	// not tell it again. An empty mark makes the next report a whole one.
	b := laptop("lap-b", true, "300 GB")
	g.FromCore([]State{{Host: "lap-b", Mark: markText(b.Mark())}})
	g.Observe(b)
	g.flushChanged()
	if len(sent) != 3 {
		t.Fatalf("a laptop another instance told is told again: %+v", sent[3:])
	}
	g.FromCore([]State{{Host: "lap-b"}})
	g.Observe(b)
	g.flushChanged()
	if len(sent) != 4 || sent[3].Changed[0].Host != "lap-b" {
		t.Fatalf("a laptop the core does not hold is not told: %+v", sent[3:])
	}

	// After DefaultWhole it is told whole once more, for its readings.
	now = now.Add(DefaultWhole + time.Minute)
	g.Observe(b)
	g.flushChanged()
	if len(sent) != 5 || sent[4].Changed[0].Verdict != nil {
		t.Fatalf("the whole telling: %+v", sent[4:])
	}
}

// While the core is away what changed is kept and told when it is back.
func TestGate_KeepsWhatTheCoreDidNotTake(t *testing.T) {
	up := false
	var got int
	g := NewGate(GateOptions{Log: slog.New(slog.DiscardHandler), Send: func(p *Payload) bool { got += len(p.Changed); return up }})
	g.Observe(laptop("lap-a", true, "1"))
	g.flushChanged()
	up, got = true, 0
	g.flushChanged()
	if got != 1 {
		t.Fatalf("told %d", got)
	}
}

// What fifty thousand laptops cost an instance.
func TestGate_FiftyThousandLaptops(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates")
	}
	var before, after runtime.MemStats
	g := NewGate(GateOptions{Log: slog.New(slog.DiscardHandler), Send: func(*Payload) bool { return true }})
	runtime.GC()
	runtime.ReadMemStats(&before)
	for round := 0; round < 3; round++ {
		for i := 0; i < 50000; i++ {
			g.Observe(laptop(fmt.Sprintf("load-%05d", i), true, "200 GB"))
		}
		g.flushChanged()
		g.flushHeard()
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("%d laptops, %.0f bytes each, %.1f MB in all", g.Len(), float64(after.HeapAlloc-before.HeapAlloc)/50000, float64(after.HeapAlloc-before.HeapAlloc)/1e6)
	runtime.KeepAlive(g)
}
