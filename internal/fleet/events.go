package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Events sends what the laptop function finds to an event intake: one event
// for a laptop that needs attention and one when it is well again, in the
// format any monitor posts (type, message, severity, source). A laptop that
// reports the same state, or is well and was well, sends nothing. The intake
// knows nothing of laptops; it gets events of a source named after the
// laptop.
type Events struct {
	// URL is the intake for this source, for example
	// https://events.example.com/events/laptops/.
	URL string
	// Bearer, when set, is sent as the bearer: the placeholder the egress
	// replaces with the source's token.
	Bearer string
	Client *http.Client
	// PersonClient sends the events for one person: their spot is woken and
	// decides before the answer comes, which takes longer than an intake does.
	PersonClient *http.Client
	// Group, when set, is the service these laptops are in the workspace's
	// graph: every event has it as its source and names the laptop in its
	// message, and State reports the group's state. Empty sends each event
	// with the laptop as its source and reports no state.
	Group string
	// Reporter names this sender in the state it reports, so several spots
	// may speak for one group.
	Reporter string
	// DegradedShare is the share of the laptops reporting that must need
	// attention before State reports the group degraded; under it the group
	// is ready, and each laptop that needs attention is still its own event.
	// 0 or less degrades the group for one laptop.
	DegradedShare float64
}

// stateNames is how many laptops a group's state names; the rest are counted.
const stateNames = 8

// State reports the present state of the group to the intake's status
// route: degraded with what needs attention once DegradedShare of the
// laptops reporting need it, else ready. The line says how
// many of how many, which kind of part on how many of them, how many turned
// so within the last hour and which turned last. It is a snapshot for this
// group only, and declares the group as a service the first time. With no
// laptop left the group is ready: what was said of the last one is over. An intake
// without that route is not an error worth a retry.
func (e *Events) State(ctx context.Context, a Attention) error {
	if e.Group == "" {
		return nil
	}
	u, err := url.Parse(e.URL)
	if err != nil {
		return err
	}
	u.Path, u.RawQuery = "/events/status/", ""
	body := map[string]any{"reporter": e.Reporter, "scope": []string{e.Group}, "declare": a.Of > 0, "degraded": []any{}}
	if a.Need > 0 && float64(a.Need) >= e.DegradedShare*float64(a.Of) {
		// Ready of total first, which the intake reads the share of the group
		// that is well from, then what needs attention in words. With none of
		// them well the count is left out: the intake reads 0 of N as a group
		// that is down, and every laptop counted here is on and reporting.
		status := attentionLine(a)
		if well := a.Of - a.Need; well > 0 {
			status = fmt.Sprintf("%d/%d %s", well, a.Of, status)
		}
		body["degraded"] = []any{map[string]string{"service": e.Group, "status": status}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if a.Of == 0 {
		_ = e.send(ctx, u.String(), raw) // refused where no laptop ever was: nothing is to be cleared
		return nil
	}
	return e.send(ctx, u.String(), raw)
}

// attentionLine is a in one line.
func attentionLine(a Attention) string {
	parts := []string{fmt.Sprintf("%d of %d laptops need attention, all on and reporting", a.Need, a.Of)}
	kinds := make([]string, 0, len(a.ByKind))
	for k := range a.ByKind {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool {
		if a.ByKind[kinds[i]] != a.ByKind[kinds[j]] {
			return a.ByKind[kinds[i]] > a.ByKind[kinds[j]]
		}
		return kinds[i] < kinds[j]
	})
	var by []string
	for _, k := range kinds {
		name := k
		if name == "" {
			name = "other"
		}
		by = append(by, fmt.Sprintf("%s %d", name, a.ByKind[k]))
	}
	if len(by) > 0 {
		parts = append(parts, strings.Join(by, ", "))
	}
	parts = append(parts, fmt.Sprintf("%d new in the last hour", a.New))
	if a.Silent > 0 {
		parts = append(parts, fmt.Sprintf("%d more silent", a.Silent))
	}
	if a.Forecast > 0 {
		parts = append(parts, fmt.Sprintf("%d more warn of a part that will fail", a.Forecast))
	}
	if len(a.Names) > 0 {
		shown, words := append([]string(nil), a.Names...), ""
		for i := range shown {
			if i < len(a.Notes) && a.Notes[i] != "" && i < stateNames {
				shown[i] += " (" + a.Notes[i] + ")"
			}
		}
		if len(shown) > stateNames {
			shown, words = shown[:stateNames], fmt.Sprintf(" and %d more", len(a.Names)-stateNames)
		}
		parts = append(parts, "latest: "+strings.Join(shown, ", ")+words)
	}
	return strings.Join(parts, " · ")
}

// Hello tells the intake that this source is alive, with the numbers of its
// work: the route every event source announces itself on. An intake without
// it is not an error worth a retry.
func (e *Events) Hello(ctx context.Context, name, version string, every time.Duration, counts map[string]int64, note string) error {
	u, err := url.Parse(e.URL)
	if err != nil {
		return err
	}
	u.Path, u.RawQuery = "/events/hello", ""
	raw, err := json.Marshal(map[string]any{"name": name, "kind": "push", "runtime": "spot", "version": version,
		"intervalSeconds": int64(every / time.Second), "counts": counts, "note": note})
	if err != nil {
		return err
	}
	return e.send(ctx, u.String(), raw)
}

// eventWellAgain is the type of the event for a laptop whose parts are all
// ready again.
const eventWellAgain = "computer-well-again"

// event is the body of one post.
type event struct {
	Type     string         `json:"type"`
	Message  string         `json:"message"`
	Severity string         `json:"severity"`
	Source   string         `json:"source"`
	Raw      map[string]any `json:"raw,omitempty"`
}

// eventOf is the event a changed laptop is worth, ok false when it is worth
// none.
func eventOf(c State) (event, bool) {
	if f := c.Forecast; f != nil {
		raw := map[string]any{"host": c.Host, "forecast": f, "at": c.At.UTC().Format(time.RFC3339)}
		e := event{Type: "computer-forecast", Severity: "warning", Source: c.Host, Raw: raw}
		if c.Verdict != nil {
			raw["verdict"] = c.Verdict
			if c.Verdict.Reason != "" {
				e.Type = "computer-forecast-" + c.Verdict.Reason
			}
			if !c.Verdict.Attention {
				e.Severity = "info"
			}
		}
		e.Message = c.Host + ". Forecast: every part is ready now. " + strings.TrimSpace(f.Kind+" "+f.Part) + ": " + strings.Join(strings.Fields(f.Message), " ")
		if c.Verdict != nil && c.Verdict.Summary != "" {
			e.Message += ". Decision: " + c.Verdict.Summary
		}
		return e, true
	}
	var wrong, words []string
	for _, p := range c.Parts {
		if p.Ready {
			continue
		}
		wrong = append(wrong, p.Kind+" "+p.Name)
		if p.Note != "" {
			words = append(words, p.Kind+" "+p.Name+": "+strings.Join(strings.Fields(p.Note), " "))
		}
	}
	sort.Strings(wrong)
	sort.Strings(words)
	attention := len(wrong) > 0 || (c.Verdict != nil && c.Verdict.Attention)
	raw := map[string]any{"host": c.Host, "parts": c.Parts, "at": c.At.UTC().Format(time.RFC3339)}
	if c.Description != "" {
		raw["description"] = c.Description
	}
	if c.Build != "" {
		raw["build"] = c.Build
	}
	if c.Verdict != nil {
		raw["verdict"] = c.Verdict
	}
	switch {
	case attention:
		e := event{Type: "computer-state", Severity: "warning", Source: c.Host, Raw: raw}
		if c.Verdict != nil {
			if c.Verdict.Reason != "" {
				e.Type = "computer-" + c.Verdict.Reason
			}
			if !c.Verdict.Attention {
				// Not ready, and the model says it clears by itself.
				e.Severity = "info"
			}
		}
		e.Message = c.Host
		if len(words) > 0 {
			e.Message += ". " + strings.Join(words, ". ")
		} else if len(wrong) > 0 {
			e.Message += ". Not ready: " + strings.Join(wrong, ", ")
		}
		if c.Verdict != nil && c.Verdict.Summary != "" {
			e.Message += ". Decision: " + c.Verdict.Summary
		}
		return e, true
	case c.Recovered:
		// One laptop is well again, which is not the group recovered: the type
		// must not say "recovered" or "ready", words the intake reads as the
		// source's own recovery and closes the group's issue for. The group's
		// state is told by State.
		return event{Type: eventWellAgain, Severity: "info", Source: c.Host, Raw: raw,
			Message: c.Host + ". Every part is ready again."}, true
	}
	return event{}, false
}

// Send posts the events of one turn and says whether the intake took them
// all; a laptop's event that was not taken is offered again.
func (e *Events) Send(ctx context.Context, p *Payload) bool {
	for _, c := range p.Changed {
		ev, ok := eventOf(c)
		if !ok {
			continue
		}
		if e.Group != "" {
			ev.Source = e.Group
		}
		if err := e.post(ctx, ev); err != nil {
			return false
		}
	}
	return true
}

func (e *Events) post(ctx context.Context, ev event) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return e.send(ctx, e.URL, body)
}

func (e *Events) send(ctx context.Context, to string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+e.Bearer)
	}
	resp, err := e.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the intake answered %d: %s", resp.StatusCode, cut(strings.TrimSpace(string(raw)), 200))
	}
	return nil
}

// ErrNoRevokedList is a core that keeps the list but does not give it to a
// spot yet: a laptop revoked there reports until its certificate runs out.
var ErrNoRevokedList = errors.New("this core does not give the revoked laptops")

// Revoked asks the intake which laptops of this workspace were revoked: their
// certificates still read as valid until they run out, so the server refuses
// them by name. The intake answers for the workspace the token is of.
func (e *Events) Revoked(ctx context.Context) ([]string, error) {
	u, err := url.Parse(e.URL)
	if err != nil {
		return nil, err
	}
	u.Path, u.RawQuery = "/events/devices/revoked", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if e.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+e.Bearer)
	}
	resp, err := e.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	// A core from before the route answers that there is no such path, or that
	// the path it does have takes no GET.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, ErrNoRevokedList
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the revoked laptops were not given: %d", resp.StatusCode)
	}
	var out struct {
		Revoked []string `json:"revoked"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Revoked == nil {
		return nil, errors.New("the revoked laptops do not read")
	}
	return out.Revoked, nil
}

// Counts is the numbers of an instance's work for its hello: the laptops it
// knows, how many need attention and of which kinds, and what it did since
// it started. A hello takes sixteen numbers, so not-judged is every change
// that went without a verdict: the model did not answer, the queue was full,
// or a cap held the question back. decision-tokens is the day's.
func Counts(a Attention, g *Gate, refused int64) map[string]int64 {
	out := map[string]int64{"laptops": int64(a.Of), "need-attention": int64(a.Need), "silent": int64(a.Silent), "new-last-hour": int64(a.New),
		"reports": g.Reports.Load(), "changes": g.Changes.Load(), "decisions": g.Decisions.Load(),
		"not-judged": g.DecideErrors.Load() + g.Unjudged.Load() + g.Capped.Load(), "decision-tokens": g.DecisionTokens(), "refused": refused,
		"forecast": int64(a.Forecast), "forecasts-told": g.Forecasts.Load(), "turned-bad-foreseen": g.Foreseen.Load(), "turned-bad-unforeseen": g.Unforeseen.Load()}
	kinds := make([]string, 0, len(a.ByKind))
	for k := range a.ByKind {
		if k != "" {
			kinds = append(kinds, k)
		}
	}
	sort.Slice(kinds, func(i, j int) bool {
		if a.ByKind[kinds[i]] != a.ByKind[kinds[j]] {
			return a.ByKind[kinds[i]] > a.ByKind[kinds[j]]
		}
		return kinds[i] < kinds[j]
	})
	for _, k := range kinds {
		if len(out) >= helloCounts {
			break
		}
		if key := countKey(k); key != "" {
			out["attention."+key] = int64(a.ByKind[k])
		}
	}
	return out
}

// helloCounts is the most numbers a hello carries; helloKey the longest name
// of one.
const (
	helloCounts = 16
	helloKey    = 40
)

// countKey is k as the name of a number: letters, digits, dot, dash and
// underscore, lower case, empty when nothing of it is left.
func countKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && (r == '-' || r == '_' || r == '.' || r == ' '):
			b.WriteByte('-')
		}
	}
	out := strings.TrimRight(b.String(), "-")
	if len(out) > helloKey-len("attention.") {
		out = out[:helloKey-len("attention.")]
	}
	return out
}

// AttentionNote is a's line for the hello's note.
func AttentionNote(a Attention) string {
	if a.Need == 0 {
		if a.Forecast > 0 {
			return fmt.Sprintf("%d laptops reporting, none needs attention, %d warn of a part that will fail", a.Of, a.Forecast) + silentWords(a)
		}
		return fmt.Sprintf("%d laptops reporting, none needs attention", a.Of) + silentWords(a)
	}
	return attentionLine(Attention{Of: a.Of, Need: a.Need, Silent: a.Silent, ByKind: a.ByKind, New: a.New, Forecast: a.Forecast})
}

// silentWords is the laptops known but not heard of lately, as a note's tail.
func silentWords(a Attention) string {
	if a.Silent == 0 {
		return ""
	}
	return fmt.Sprintf(", %d more silent", a.Silent)
}
