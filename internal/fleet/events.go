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
	// Group, when set, is the service these laptops are in the workspace's
	// graph: every event has it as its source and names the laptop in its
	// message, and State reports the group's state. Empty sends each event
	// with the laptop as its source and reports no state.
	Group string
	// Reporter names this sender in the state it reports, so several spots
	// may speak for one group.
	Reporter string
}

// stateNames is how many laptops a group's state names; the rest are counted.
const stateNames = 8

// State reports the present state of the group to the intake's status
// route: degraded with the laptops that need attention, or ready. It is a
// snapshot for this group only, and declares the group as a service the
// first time. An intake without that route is not an error worth a retry.
func (e *Events) State(ctx context.Context, needAttention []string, of int) error {
	if e.Group == "" || of == 0 {
		return nil
	}
	u, err := url.Parse(e.URL)
	if err != nil {
		return err
	}
	u.Path, u.RawQuery = "/events/status/", ""
	body := map[string]any{"reporter": e.Reporter, "scope": []string{e.Group}, "declare": true, "degraded": []any{}}
	if n := len(needAttention); n > 0 {
		shown := needAttention
		words := ""
		if n > stateNames {
			shown, words = needAttention[:stateNames], fmt.Sprintf(" and %d more", n-stateNames)
		}
		body["degraded"] = []any{map[string]string{"service": e.Group,
			"status": fmt.Sprintf("%d of %d laptops need attention: %s%s", n, of, strings.Join(shown, ", "), words)}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return e.send(ctx, u.String(), raw)
}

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
		return event{Type: "computer-recovered", Severity: "info", Source: c.Host, Raw: raw,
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
