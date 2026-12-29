package fleet

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// The bounds of one page of List.
const (
	listDefault = 50
	listMax     = 200
)

// LaptopRow is one laptop as List shows it. State is "attention" (a part is
// not ready), "warning" (every part ready, but it warned of one that the
// decision model did not find harmless), "ready" or "silent" (not heard of within the live window).
type LaptopRow struct {
	Host     string `json:"host"`
	State    string `json:"state"`
	Kind     string `json:"kind,omitempty"`  // the kind of part not ready, or warned of
	Note     string `json:"note,omitempty"`  // what is wrong, or warned of, in the laptop's words
	Since    string `json:"since,omitempty"` // since when a part is not ready, RFC 3339
	LastSeen string `json:"lastSeen"`        // its last report, RFC 3339
	// Report is what it last reported (Report), only when the query is its whole
	// name: the core takes no answer longer than 64 KiB.
	Report json.RawMessage `json:"report,omitempty"`
}

// LaptopPage is one page of the laptops the instance knows: the counts of all
// of them, how many match the query, and the rows from Offset on.
type LaptopPage struct {
	Known     int `json:"known"`
	Reporting int `json:"reporting"`
	Need      int `json:"needAttention"`
	Silent    int `json:"silent"`
	// Warning is how many that report warn of a part while every part is ready.
	Warning int         `json:"warning"`
	Matched int         `json:"matched"`
	Offset  int         `json:"offset"`
	Rows    []LaptopRow `json:"rows"`
}

// stateRank orders the rows: what needs attention first, then warnings, then
// the laptops that report, then the silent ones.
var stateRank = map[string]int{"attention": 0, "warning": 1, "ready": 2, "silent": 3}

// List is one page of the laptops the instance knows whose name holds q
// (case aside; all of them for an empty q) and, when state is one of
// attention, warning, ready or silent, that are in that state: those that need attention first,
// the one that turned last first, then those that warn, those that report and
// the silent ones, the one heard of last first. It works the same for three
// laptops and for fifty thousand.
func (g *Gate) List(q, state string, offset, limit int) LaptopPage {
	if limit <= 0 {
		limit = listDefault
	}
	limit = min(limit, listMax)
	offset = max(offset, 0)
	q = strings.ToLower(strings.TrimSpace(q))
	if _, known := stateRank[state]; !known {
		state = ""
	}

	g.mu.Lock()
	g.forgetSilentLocked()
	now := g.opts.Now()
	live := now.Add(-liveWindow).Unix()
	holds := now.Add(-forecastHolds).Unix()
	page := LaptopPage{Known: len(g.marks), Offset: offset}
	type row struct {
		LaptopRow
		since, seen int64
	}
	var rows []row
	for host, m := range g.marks {
		seen := max(m.seen, m.whole)
		r := row{LaptopRow: LaptopRow{Host: host, LastSeen: time.Unix(seen, 0).UTC().Format(time.RFC3339)}, seen: seen}
		f, warned := g.fores[host]
		switch {
		case seen < live:
			r.State = "silent"
			page.Silent++
		case m.bad:
			r.State, r.Kind, r.Note, r.since = "attention", cmp.Or(g.kindName(m.why), "part"), m.note, m.since
			r.Since = time.Unix(m.since, 0).UTC().Format(time.RFC3339)
			page.Reporting++
			page.Need++
		case warned && f.at >= holds && !f.calm:
			r.State, r.Kind, r.Note = "warning", cmp.Or(f.reason, "part"), strings.Join(f.said, "; ")
			page.Reporting++
			page.Warning++
		default:
			r.State = "ready"
			page.Reporting++
		}
		if (state == "" || r.State == state) && (q == "" || strings.Contains(strings.ToLower(host), q)) {
			if q == strings.ToLower(host) {
				r.Report = g.reports[host]
			}
			rows = append(rows, r)
		}
	}
	g.mu.Unlock()

	page.Matched = len(rows)
	slices.SortFunc(rows, func(a, b row) int {
		if c := cmp.Compare(stateRank[a.State], stateRank[b.State]); c != 0 {
			return c
		}
		if c := cmp.Compare(b.since, a.since); c != 0 {
			return c
		}
		if a.State == "silent" {
			if c := cmp.Compare(b.seen, a.seen); c != 0 {
				return c
			}
		}
		return strings.Compare(a.Host, b.Host)
	})
	page.Rows = []LaptopRow{}
	for i := offset; i < len(rows) && i < offset+limit; i++ {
		page.Rows = append(page.Rows, rows[i].LaptopRow)
	}
	return page
}
