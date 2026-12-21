package fleet

import (
	"strings"
	"testing"
	"time"
)

// TestGate_LookupNamesALaptopsStateWithoutAModel: a question that names a
// laptop, whole or by the start of its name, gets that laptop's line: whether
// it reports, which kind of part is not ready, and whether it warned.
func TestGate_LookupNamesALaptopsStateWithoutAModel(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }})
	g.Observe(Report{Host: "alpha-mac", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: false}}})
	g.Observe(Report{Host: "beta-win", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	g.Observe(Report{Host: "load-1", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})

	now = now.Add(3 * time.Minute)
	got := g.Lookup("how is Alpha-Mac doing? and beta")
	for _, want := range []string{"3 laptops reporting now, 1 of them need attention", "alpha-mac: reporting, last report 3 min ago; volume not ready since 2026-01-02 10:00 UTC; no warning.", "beta-win: reporting, last report 3 min ago; every part ready; no warning."} {
		if !strings.Contains(got, want) {
			t.Fatalf("lookup lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "load-1") {
		t.Fatalf("lookup names a laptop it was not asked about:\n%s", got)
	}

	now = now.Add(time.Hour)
	if got := g.Lookup("beta-win"); !strings.Contains(got, "beta-win: silent, last report 1 h ago") {
		t.Fatalf("a laptop not heard of for an hour is silent:\n%s", got)
	}
}

// TestGate_LookupOfAnUnknownNameSaysSoAndOffersTheClosest: a name it does not
// know is not guessed at; the closest known names are offered.
func TestGate_LookupOfAnUnknownNameSaysSoAndOffersTheClosest(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }})
	g.Observe(Report{Host: "alpha-laptop", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	got := g.Lookup("is alphabook fine?")
	if !strings.Contains(got, "No laptop I know is named") || !strings.Contains(got, "closest: alpha-laptop") {
		t.Fatalf("unknown name:\n%s", got)
	}
}

// TestAttentionNote_NamesTheFewReporting: with few laptops reporting, the
// note names each with its state; the silent ones are only counted.
func TestAttentionNote_NamesTheFewReporting(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	g := NewGate(GateOptions{Now: func() time.Time { return now }})
	g.Observe(Report{Host: "gone", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	now = now.Add(time.Hour)
	g.Observe(Report{Host: "beta-win", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: false}}})
	g.Observe(Report{Host: "alpha-mac", At: now, Parts: []Part{{Name: "disk0", Kind: "volume", Ready: true}}})
	got := AttentionNote(g.NeedAttention())
	if !strings.HasSuffix(got, ". Reporting: alpha-mac (ready), beta-win (volume not ready)") || strings.Contains(got, "gone (") {
		t.Fatalf("note: %s", got)
	}
}
