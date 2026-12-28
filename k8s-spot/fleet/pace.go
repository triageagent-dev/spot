// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"hash/fnv"
	"time"
)

const (
	// calmAfter is how long a state has to stand before the next change is
	// sent at once again.
	calmAfter = 10 * time.Minute
	// firstHold and maxHold bound the wait of a state that comes and goes: it
	// doubles with every change, and what is sent then is the state that stands.
	firstHold = 15 * time.Second
	maxHold   = 30 * time.Minute
)

// state names what a report says that matters: which parts there are, which
// are ready, what the computer says of those that are not, and the versions.
// A reading of a part that is well (how full a disk is) is not in it. Digits
// are left out of the words of a part that is not ready, so a number that
// moves is no news.
func (r Report) state() uint64 {
	h := fnv.New64a()
	put := func(s string) { _, _ = h.Write([]byte(s)); _, _ = h.Write([]byte{0}) }
	put(r.Description)
	put(r.Build)
	put(r.SpotVersion)
	for _, p := range r.Parts { // in the order of their names
		put(p.Kind)
		put(p.Name)
		if p.Ready {
			put("ready")
			continue
		}
		words := make([]byte, 0, len(p.Note))
		for i := range len(p.Note) {
			if c := p.Note[i]; c < '0' || c > '9' {
				words = append(words, c)
			}
		}
		put("not ready")
		put(string(words))
	}
	return h.Sum64()
}

// pace decides when a computer reports: at once when its state changed, later
// and later while the state comes and goes, and otherwise only the health check.
type pace struct {
	// every is the time between two health checks; shift, 0 to 1, moves this
	// computer's own by up to a tenth, so a fleet switched on at one hour does
	// not report at one minute.
	every time.Duration
	shift float64

	told  uint64 // the state that arrived last
	heard bool   // whether any did
	at    time.Time
	hold  time.Duration
	retry time.Time
}

// due says whether a report with this state is to be sent now.
func (p *pace) due(state uint64, now time.Time) bool {
	now = now.Round(0) // the wall clock: the other one stands still in sleep
	if now.Before(p.retry) && p.retry.Sub(now) <= retryAfter {
		return false
	}
	if !p.heard {
		return true
	}
	since := now.Sub(p.at)
	if since < 0 {
		return true // the clock was set back
	}
	if state != p.told {
		return since >= p.hold
	}
	return since >= p.every-time.Duration(p.shift*float64(p.every)/10)
}

// sent keeps that a report with this state arrived.
func (p *pace) sent(state uint64, now time.Time) {
	now = now.Round(0)
	switch {
	case !p.heard || now.Sub(p.at) >= max(calmAfter, 2*p.hold):
		p.hold = 0
	case state != p.told:
		p.hold = min(max(2*p.hold, firstHold), maxHold)
	}
	p.told, p.heard, p.at, p.retry = state, true, now, time.Time{}
}

// missed keeps that a report did not arrive.
func (p *pace) missed(now time.Time) { p.retry = now.Round(0).Add(retryAfter) }
