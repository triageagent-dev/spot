// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"testing"
	"time"
)

func disk(ready bool, note string) Report {
	return Report{Host: "a", Parts: []Part{{Name: "disk", Kind: "Volume", Ready: ready, Note: note}}}
}

func TestStateIsWhatMatters(t *testing.T) {
	well := disk(true, "41% used")
	if well.state() != disk(true, "57% used").state() {
		t.Error("a reading of a part that is well is no change")
	}
	full := disk(false, "95% used")
	if full.state() == well.state() {
		t.Error("a part that is not ready is a change")
	}
	if full.state() != disk(false, "96% used").state() {
		t.Error("a number that moves is no change")
	}
	if full.state() == disk(false, "read-only").state() {
		t.Error("another trouble of the same part is a change")
	}
	two := well
	two.Parts = append(two.Parts, Part{Name: "swap", Ready: true})
	if two.state() == well.state() {
		t.Error("a new part is a change")
	}
}

// drive looks at the clock every lookEvery for the time given and counts what
// is sent, with the state the function gives for each moment.
func drive(p *pace, from time.Time, long time.Duration, state func(time.Duration) uint64) (sent []time.Duration) {
	for at := time.Duration(0); at <= long; at += lookEvery {
		if now, s := from.Add(at), state(at); p.due(s, now) {
			p.sent(s, now)
			sent = append(sent, at)
		}
	}
	return sent
}

func TestPace(t *testing.T) {
	from := time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)
	well := func(time.Duration) uint64 { return 1 }

	p := pace{every: time.Hour}
	if got := drive(&p, from, 24*time.Hour, well); len(got) != 25 {
		t.Errorf("a day of a computer that is well: %d reports, want the first and 24 health checks", len(got))
	}

	p = pace{every: time.Hour}
	got := drive(&p, from, 40*time.Minute, func(at time.Duration) uint64 {
		if at >= 20*time.Minute {
			return 2
		}
		return 1
	})
	if len(got) != 2 || got[1] != 20*time.Minute {
		t.Errorf("a change after a calm time is sent at once: %v", got)
	}

	// A part that comes and goes every ten seconds for a day.
	p = pace{every: time.Hour}
	flap := func(at time.Duration) uint64 { return 1 + uint64(at/lookEvery)%2 }
	if got = drive(&p, from, 24*time.Hour, flap); len(got) > 90 {
		t.Errorf("a part that comes and goes: %d reports in a day", len(got))
	}
	// The state that stands in the end is the one that was told.
	last := from.Add(24 * time.Hour)
	drive(&p, last, 2*maxHold, func(time.Duration) uint64 { return 7 })
	if p.told != 7 {
		t.Error("the state that stands was not told")
	}
}

func TestPaceSleepAndFailure(t *testing.T) {
	from := time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)
	p := pace{every: time.Hour, shift: 1}
	if !p.due(1, from) {
		t.Fatal("the first report is due")
	}
	p.missed(from)
	if p.due(1, from.Add(10*time.Second)) || !p.due(1, from.Add(retryAfter)) {
		t.Error("a report that did not arrive is tried again after retryAfter")
	}
	p.sent(1, from)
	if p.due(1, from.Add(53*time.Minute)) || !p.due(1, from.Add(54*time.Minute)) {
		t.Error("the health check is moved by up to a tenth of the interval")
	}
	if !p.due(1, from.Add(60*time.Hour)) {
		t.Error("a computer that slept past its health check sends it on waking")
	}
	if !p.due(1, from.Add(-time.Hour)) {
		t.Error("a clock set back must not silence the computer")
	}
}
