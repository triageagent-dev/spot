package fleet

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/triageagent-dev/spot/internal/events"
)

// Every laptop is looked after here. A person who has a spot of their own may
// take theirs over (handover.go): that spot is then told what changes on it and
// decides about it; here is kept the view of all laptops, and what the spot
// reports goes to those who look after them. The core keeps whose each laptop
// is. A laptop that is given back, or whose person has no spot any more, is
// judged here again.

const (
	// personTries and personRetry are for a spot that is at work or a core that
	// is away; after the last try the laptop is judged here.
	personTries = 5
	personRetry = 30 * time.Second
	// personModel names who judged, where the decision model's name stands.
	personModel = "the owner's spot"
	// connection is the topic of the first event about a laptop.
	connection = "connection"
)

// ErrNoSpot is the answer for a person who has no spot that takes events.
var ErrNoSpot = errors.New("this person has no spot that takes events")

// setOwner keeps that a person took the laptop over.
func (g *Gate) setOwner(host, owner string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.owners[host] = owner
	g.taken++
}

// Taken is what SetOwners is given, read before the core is asked for its list.
func (g *Gate) Taken() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.taken
}

// SetOwners takes the core's list of whose each laptop is. One read while a
// laptop was taken over may not have it yet and is left for the next.
func (g *Gate) SetOwners(owners map[string]string, taken uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if taken != g.taken {
		return
	}
	g.owners = make(map[string]string, len(owners))
	for host, owner := range owners {
		g.owners[host] = owner
	}
	for host, m := range g.marks {
		if m.owner != "" && g.owners[host] == "" {
			// Given back: it is told whole at its next report, and is judged here.
			m.owner, m.told, m.whole, m.asked = "", nil, 0, 0
			g.marks[host] = m
			g.dirty = true
		}
	}
}

func (g *Gate) ownerLocked(host string) string {
	if g.opts.Person == nil {
		return ""
	}
	return g.owners[host]
}

// askPersonLocked queues j for the owner's spot and says whether there was room.
func (g *Gate) askPersonLocked(j judged) bool {
	select {
	case g.judge <- j:
		return true
	default:
		g.Unjudged.Add(1)
		return false
	}
}

// partTopic names a part as the topic of its events.
func partTopic(p Part) string { return cut(strings.TrimSpace(p.Kind+" "+p.Name), 100) }

func laptopSubject(host string) string { return cut("laptop "+host, 100) }

// personEvents are the events a change is for the owner's spot: the laptop
// itself when the spot does not know it, each part that is not ready, and each
// that was told and is ready again. now is the parts not ready.
func personEvents(j judged, m mark) (out []events.Event, now []string) {
	r := j.cur
	e := func(topic, text string, problem bool) {
		out = append(out, events.Event{ID: fmt.Sprintf("%s-%d-%d", markText(j.mark), r.At.Unix(), len(out)),
			Subject: laptopSubject(r.Host), Topic: topic, Text: cut(text, 900), Problem: problem, Report: topic != connection, At: r.At})
	}
	told := m.told
	if m.owner != j.owner {
		told = nil
		about := strings.Join(slices.DeleteFunc([]string{r.Description, r.Build}, func(s string) bool { return s == "" }), ", ")
		if about != "" {
			about = " (" + about + ")"
		}
		e(connection, "The person's laptop "+r.Host+about+" is connected: you hear of what changes on it.", false)
	}
	for _, p := range r.Parts {
		if p.Ready {
			continue
		}
		topic := partTopic(p)
		if slices.Contains(now, topic) {
			continue
		}
		now = append(now, topic)
		text := strings.Join(strings.Fields(p.Note), " ")
		if text == "" {
			text = "not ready"
		}
		e(topic, text, true)
	}
	for _, topic := range told {
		if !slices.Contains(now, topic) {
			e(topic, "ready again", false)
		}
	}
	return out, now
}

// person tells the owner's spot of a change or a warning, and the core what the
// spot reports.
func (g *Gate) person(ctx context.Context, j judged) {
	host := j.cur.Host
	g.mu.Lock()
	m, known := g.marks[host]
	g.mu.Unlock()
	if j.warn == nil && (!known || m.state != j.mark) {
		return // it changed since: that change is told, with what this one was
	}
	var evs []events.Event
	var now []string
	if w := j.warn; w != nil {
		evs = []events.Event{{Subject: laptopSubject(host), Topic: cmp.Or(partTopic(Part{Kind: w.Kind, Name: w.Part}), cut(strings.TrimSpace(w.Reason), 100), "computer"),
			Text: cut("A forecast, every part is ready now: "+strings.Join(strings.Fields(w.Message), " "), 900), At: j.cur.At}}
	} else {
		evs, now = personEvents(j, m)
	}
	reported, likely, dropped := false, 0.0, true
	for _, e := range evs {
		c, cancel := context.WithTimeout(ctx, time.Minute)
		out, err := g.opts.Person(c, j.owner, host, e)
		cancel()
		if err != nil {
			g.notTold(ctx, j, err)
			return
		}
		reported = reported || out.Report != nil
		likely = max(likely, out.Likely)
		dropped = dropped && out.Do == events.Drop
	}
	g.Persons.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	if j.warn != nil {
		if dropped {
			return
		}
		v := &Verdict{Attention: likely >= 0.5, Reason: ruleKind(j.warn.Kind, j.warn.Part), Model: personModel}
		if f, ok := g.fores[host]; ok && f.key == warningKey(*j.warn) {
			f.calm = !v.Attention
			g.fores[host] = f
			g.dirty = true
		}
		g.changed = append(g.changed, State{Host: host, At: j.cur.At, Forecast: j.warn, Verdict: v})
		return
	}
	if m, ok := g.marks[host]; ok {
		m.owner, m.told = j.owner, now
		g.marks[host] = m
		g.dirty = true
	}
	if !reported {
		return
	}
	var v *Verdict
	if len(now) > 0 {
		v = &Verdict{Attention: true, Model: personModel}
		for _, p := range j.cur.Parts {
			if !p.Ready {
				v.Reason = ruleKind(p.Kind, p.Name)
				break
			}
		}
	}
	g.changed = append(g.changed, state(j.cur, j.mark, v, j.wasBad))
}

// notTold is what becomes of j when the owner's spot did not take it: tried
// again later, and judged here when the person has no spot or the tries are used up.
func (g *Gate) notTold(ctx context.Context, j judged, why error) {
	if j.tries++; !errors.Is(why, ErrNoSpot) && j.tries < personTries {
		time.AfterFunc(time.Duration(j.tries)*personRetry, func() {
			if ctx.Err() == nil {
				g.mu.Lock()
				defer g.mu.Unlock()
				g.askPersonLocked(j)
			}
		})
		return
	}
	if !errors.Is(why, ErrNoSpot) {
		g.opts.Log.Warn("laptops: an owner's spot was not told; the laptop is judged here", "computer", j.cur.Host, "err", why)
	}
	j.owner = ""
	if j.warn != nil {
		g.foresee(ctx, j)
		return
	}
	now := g.opts.Now().Unix()
	g.mu.Lock()
	m, ok := g.marks[j.cur.Host]
	ask := ok && g.opts.Decide != nil && !healthy(j.cur) && now-m.asked >= int64(gateJudgeEvery/time.Second)
	if ask {
		m.asked = now
		g.marks[j.cur.Host] = m
	} else {
		g.changed = append(g.changed, state(j.cur, j.mark, nil, j.wasBad))
	}
	g.mu.Unlock()
	if ask {
		g.decide(ctx, j)
	}
}

// Person hands an event about the laptop host to the spot of the person with the
// subject owner, over the core's route for events that are for one person.
func (e *Events) Person(ctx context.Context, owner, host string, ev events.Event) (events.Outcome, error) {
	var out events.Outcome
	return out, e.people(ctx, e.PersonClient, http.MethodPost, "/events/person", map[string]any{"person": owner, "device": host, "event": ev}, &out)
}

// Owners is whose each laptop is that a person took over.
func (e *Events) Owners(ctx context.Context) (map[string]string, error) {
	var out struct {
		Devices map[string]string `json:"devices"`
	}
	return out.Devices, e.people(ctx, e.Client, http.MethodGet, "/events/person/devices", nil, &out)
}

// Take gives the laptop host to the person whose pass it showed, and answers
// their subject.
func (e *Events) Take(ctx context.Context, host, pass string) (string, error) {
	var out struct {
		Person string `json:"person"`
	}
	err := e.people(ctx, e.Client, http.MethodPost, "/events/person/devices", map[string]string{"device": host, "pass": pass}, &out)
	if err == nil && out.Person == "" {
		err = errors.New("the core named nobody for the pass")
	}
	return out.Person, err
}

// people sends one request about people to the core and reads its answer into out.
func (e *Events) people(ctx context.Context, client *http.Client, method, path string, in, out any) error {
	u, err := url.Parse(e.URL)
	if err != nil {
		return err
	}
	u.Path, u.RawQuery = path, ""
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+e.Bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return json.Unmarshal(raw, out)
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		// No spot, a pass that is not good, or a core that knows none of this:
		// asking again changes nothing.
		return fmt.Errorf("%w (%d)", ErrNoSpot, resp.StatusCode)
	}
	return fmt.Errorf("a request about a person was answered %d", resp.StatusCode)
}
