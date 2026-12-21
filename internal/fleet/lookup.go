package fleet

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

// lookupMax bounds the laptops one answer names.
const lookupMax = 8

// lookupList is how many laptops may report at most for an answer that names
// none to list them all.
const lookupList = 20

// Lookup answers a question about laptops by name from what the gate keeps,
// with no model: every word of text that names a laptop it knows (whole, or
// the start of a name, case aside) gets one line, its state, since when, when
// it last reported and its warning, under one line on the group. A question
// that names none says so and names the laptops it knows that come closest.
func (g *Gate) Lookup(text string) string {
	a := g.NeedAttention()
	head := fmt.Sprintf("%d laptops reporting now, %d of them need attention, %d silent.", a.Of, a.Need, a.Silent)

	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.opts.Now()
	words := lookupWords(text)
	var hosts []string
	seen := map[string]bool{}
	for _, w := range words {
		for _, h := range g.matchLocked(w) {
			if !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
	}
	if len(hosts) == 0 {
		line := head + " No laptop I know is named in the question."
		if near := g.nearLocked(words); len(near) > 0 {
			line += " Names that come closest: " + strings.Join(near, ", ") + "."
		}
		if live := g.reportingLocked(now); len(live) > 0 && len(live) <= lookupList {
			line += " Reporting now: " + strings.Join(live, ", ") + "."
		}
		return line
	}
	more := ""
	if len(hosts) > lookupMax {
		more = fmt.Sprintf(" And %d more that match.", len(hosts)-lookupMax)
		hosts = hosts[:lookupMax]
	}
	lines := []string{head}
	for _, h := range hosts {
		lines = append(lines, g.describeLocked(h, now))
	}
	return strings.Join(lines, "\n") + more
}

// lookupWords are the words of text that could be a laptop's name: letters,
// digits, dot, dash and underscore, three characters or more, lower case.
func lookupWords(text string) []string {
	f := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.'
	})
	var out []string
	for _, w := range f {
		w = strings.ToLower(strings.Trim(w, ".-_"))
		if len([]rune(w)) >= 3 {
			out = append(out, w)
		}
	}
	return out
}

// matchLocked is the laptops named w: the one whose name is w, else those
// whose name starts with w followed by a dash or dot, sorted. The caller holds
// the lock.
func (g *Gate) matchLocked(w string) []string {
	var exact, starts []string
	for h := range g.marks {
		l := strings.ToLower(h)
		switch {
		case l == w:
			exact = append(exact, h)
		case strings.HasPrefix(l, w+"-") || strings.HasPrefix(l, w+"."):
			starts = append(starts, h)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	sort.Strings(starts)
	return starts
}

// nearLocked is up to five known names that share the most leading characters
// with a word of the question, at least three. The caller holds the lock.
func (g *Gate) nearLocked(words []string) []string {
	type near struct {
		host string
		n    int
	}
	var best []near
	for h := range g.marks {
		l := strings.ToLower(h)
		n := 0
		for _, w := range words {
			n = max(n, commonPrefix(l, w))
		}
		if n >= 3 {
			best = append(best, near{h, n})
		}
	}
	sort.Slice(best, func(i, j int) bool {
		if best[i].n != best[j].n {
			return best[i].n > best[j].n
		}
		return best[i].host < best[j].host
	})
	var out []string
	for i := 0; i < len(best) && i < 5; i++ {
		out = append(out, best[i].host)
	}
	return out
}

func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// describeLocked is one laptop's line. The caller holds the lock.
func (g *Gate) describeLocked(h string, now time.Time) string {
	m := g.marks[h]
	last := time.Unix(max(m.seen, m.whole), 0)
	var b strings.Builder
	b.WriteString(h + ": ")
	if now.Sub(last) > liveWindow {
		fmt.Fprintf(&b, "silent, last report %s ago (%s)", ago(now.Sub(last)), last.UTC().Format("2006-01-02 15:04 UTC"))
	} else {
		fmt.Fprintf(&b, "reporting, last report %s ago", ago(now.Sub(last)))
	}
	if m.bad {
		kind := g.kindName(m.why)
		if kind == "" {
			kind = "a part"
		}
		fmt.Fprintf(&b, "; %s not ready since %s", kind, time.Unix(m.since, 0).UTC().Format("2006-01-02 15:04 UTC"))
	} else {
		b.WriteString("; every part ready")
	}
	if f, ok := g.fores[h]; ok && !f.calm && now.Unix()-f.at < int64(forecastHolds/time.Second) {
		kind := g.kindName(f.why)
		if kind == "" {
			kind = "a part"
		}
		fmt.Fprintf(&b, "; it warns of %s (told %s ago)", kind, ago(now.Sub(time.Unix(f.at, 0))))
	} else {
		b.WriteString("; no warning")
	}
	return b.String() + "."
}

// ago is d in the largest whole unit that fits.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}

// reportingLocked is the laptops heard of within liveWindow, sorted. The
// caller holds the lock.
func (g *Gate) reportingLocked(now time.Time) []string {
	live := now.Add(-liveWindow).Unix()
	var out []string
	for h, m := range g.marks {
		if max(m.seen, m.whole) >= live {
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}
