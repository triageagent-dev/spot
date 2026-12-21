package fleet

import (
	"fmt"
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
	now = now.Add(time.Hour)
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
