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
	// personLineMax bounds what waits for one person's spot.
	personLineMax = 256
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
	g.synced = 0 // the core hears how it stands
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
			m.owner, m.told, m.owed, m.whole, m.asked = "", nil, false, 0, 0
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

// askPersonLocked puts j last in the line of its owner's spot, stamped so that
// what the spot is told is in order, and says whether there was room.
func (g *Gate) askPersonLocked(j judged) bool {
	j.at = g.opts.Now()
	line, going := g.lines[j.owner]
	if len(line) >= personLineMax {
		g.Unjudged.Add(1)
		return false
	}
	if !going {
		select {
		case g.judge <- judged{owner: j.owner}: // a worker for the line
		default:
			g.Unjudged.Add(1)
			return false
		}
	}
	g.lines[j.owner] = append(line, j)
	return true
}

// personLine tells the spot of owner what stands in its line. One goroutine at a
// time has a line. While the spot is at work or the core is away the line waits
// as it is, and goes on with what it stopped at.
func (g *Gate) personLine(ctx context.Context, owner string) {
	for ctx.Err() == nil {
		g.mu.Lock()
		line := g.lines[owner]
		if len(line) == 0 {
			delete(g.lines, owner)
			g.mu.Unlock()
			return
		}
		j := line[0]
		g.mu.Unlock()
		wait := g.person(ctx, &j)
		g.mu.Lock()
		if wait > 0 {
			g.lines[owner][0] = j
		} else {
			g.lines[owner] = g.lines[owner][1:]
		}
		g.mu.Unlock()
		if wait > 0 {
			time.AfterFunc(wait, func() { g.personLine(ctx, owner) })
			return
		}
	}
}

// partTopic names a part as the topic of its events.
func partTopic(p Part) string { return cut(strings.TrimSpace(p.Kind+" "+p.Name), 100) }

func laptopSubject(host string) string { return cut("laptop "+host, 100) }

// personEvents are the events a change is for the owner's spot: the laptop
// itself when the spot does not know it, each part that is not ready, and each
// that was told and is ready again.
func personEvents(j judged, m mark) (out []events.Event) {
	r := j.cur
	e := func(topic, text string, problem bool) {
		out = append(out, events.Event{ID: fmt.Sprintf("%s-%d-%d", markText(j.mark), j.at.UnixNano(), len(out)),
			Subject: laptopSubject(r.Host), Topic: topic, Text: cut(text, 900), Problem: problem, Report: topic != connection, At: j.at})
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
	var now []string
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
	return out
}

// person tells the owner's spot of a change or a warning, and those who look
// after the laptops what the spot reports. It answers how long to wait before
// the rest of j is tried again, 0 when j is done with.
func (g *Gate) person(ctx context.Context, j *judged) (wait time.Duration) {
	host := j.cur.Host
	g.mu.Lock()
	m, known := g.marks[host]
	g.mu.Unlock()
	if j.warn == nil && (!known || m.state != j.mark) {
		return 0 // it changed since: that change is told, with what this one was
	}
	if j.evs == nil {
		if w := j.warn; w != nil {
			j.evs = []events.Event{{ID: fmt.Sprintf("w%s-%d", markText(warningKey(*w)), j.at.UnixNano()), Subject: laptopSubject(host),
				Topic: cmp.Or(partTopic(Part{Kind: w.Kind, Name: w.Part}), cut(strings.TrimSpace(w.Reason), 100), "computer"),
				Text:  cut("A forecast, every part is ready now: "+strings.Join(strings.Fields(w.Message), " "), 900), At: j.at}}
		} else {
			j.evs = personEvents(*j, m)
		}
	}
	for ; j.done < len(j.evs); j.done++ {
		e := j.evs[j.done]
		c, cancel := context.WithTimeout(ctx, time.Minute)
		out, err := g.opts.Person(c, j.owner, host, e)
		cancel()
		if err != nil {
			return g.notTold(ctx, j, err)
		}
		j.tries = 0
		j.kept = j.kept || out.Do != events.Drop
		if j.warn == nil {
			g.personTook(*j, e, out)
		}
	}
	g.Persons.Add(1)
	// What the spot said is of its person: whether they have to hear of it now.
	// Whether somebody has to act is judged here, as for every laptop.
	if j.warn == nil || j.kept {
		g.judgeHere(ctx, *j, false)
	}
	return 0
}

// personTook keeps that the owner's spot took one event: what it knows of the
// laptop, and whether that has to be reported.
func (g *Gate) personTook(j judged, e events.Event, out events.Outcome) {
	g.mu.Lock()
	defer g.mu.Unlock()
	m, ok := g.marks[j.cur.Host]
	if !ok || g.owners[j.cur.Host] != j.owner {
		return // given back meanwhile
	}
	if m.owner != j.owner {
		m.owner, m.told = j.owner, nil
	}
	// A new list: a copy of the mark may hold the old one.
	told := slices.DeleteFunc(slices.Clone(m.told), func(t string) bool { return t == e.Topic })
	if e.Problem {
		told = append(told, e.Topic)
	}
	m.told, m.owed = told, m.owed || out.Report != nil
	g.marks[j.cur.Host] = m
	g.dirty = true
}

// notTold is what becomes of j when the owner's spot did not take it: tried
// again after the wait it answers, and judged here alone when the person has no
// spot or the tries are used up.
func (g *Gate) notTold(ctx context.Context, j *judged, why error) (wait time.Duration) {
	if j.tries++; !errors.Is(why, ErrNoSpot) && j.tries < personTries {
		return time.Duration(j.tries) * personRetry
	}
	if !errors.Is(why, ErrNoSpot) {
		g.opts.Log.Warn("laptops: an owner's spot was not told; the laptop is judged here", "computer", j.cur.Host, "err", why)
	}
	g.judgeHere(ctx, *j, j.fresh)
	return 0
}

// judgeHere tells those who look after the laptops of j, judged as any laptop
// is: a warning, and a state that the owner's spot reported or that is news.
func (g *Gate) judgeHere(ctx context.Context, j judged, news bool) {
	j.owner = ""
	if j.warn != nil {
		g.foresee(ctx, j)
		return
	}
	now := g.opts.Now().Unix()
	g.mu.Lock()
	m, ok := g.marks[j.cur.Host]
	if !ok || m.state != j.mark || (!news && !m.owed) {
		// Overtaken: what is owed goes with the state that stands. Or nothing they
		// do not know.
		g.mu.Unlock()
		return
	}
	m.owed = false
	j.asked = m.asked
	ask := g.opts.Decide != nil && !healthy(j.cur) && now-m.asked >= int64(gateJudgeEvery/time.Second)
	if ask {
		m.asked = now
	} else {
		g.changed = append(g.changed, state(j.cur, j.mark, nil, j.wasBad))
	}
	g.marks[j.cur.Host] = m
	g.dirty = true
	g.mu.Unlock()
	if ask {
		g.decide(ctx, j)
	}
}

// Owned is how a laptop stands that a person took over, as they see it.
type Owned struct {
	State string `json:"state"` // attention, warning or ready
	// Note is what the laptop says of its parts that are not ready, or the kind
	// of part when that is not known.
	Note  string `json:"note,omitempty"`
	Since int64  `json:"since,omitempty"` // unix seconds
	Seen  int64  `json:"seen"`            // when it last reported
}

// ownedLocked is how each laptop stands that a person took over.
func (g *Gate) ownedLocked() map[string]Owned {
	holds := g.opts.Now().Add(-forecastHolds).Unix()
	out := map[string]Owned{}
	for host, owner := range g.owners {
		m, known := g.marks[host]
		if !known || owner == "" {
			continue
		}
		o := Owned{State: "ready", Seen: max(m.seen, m.whole)}
		if f, warned := g.fores[host]; m.bad {
			o.State, o.Note, o.Since = "attention", cmp.Or(m.note, g.kindName(m.why)), m.since
		} else if warned && f.at >= holds && !f.calm {
			o.State, o.Note = "warning", f.text()
		}
		out[host] = o
	}
	return out
}

const (
	ownersEvery = 60  // seconds between two lists while reports come
	ownersNever = 600 // from a core that hands none over
)

// syncOwners tells the core how the laptops of people stand and takes whose
// each is, when that is due. Wall time: the spot sleeps between reports.
func (g *Gate) syncOwners(ctx context.Context) {
	if g.opts.Owners == nil {
		return
	}
	now := g.opts.Now().Unix()
	g.mu.Lock()
	if g.synced != 0 && now-g.synced < g.syncWait {
		g.mu.Unlock()
		return
	}
	g.synced, g.syncWait = now, ownersEvery
	taken, mine := g.taken, g.ownedLocked()
	g.mu.Unlock()
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owners, err := g.opts.Owners(c, mine)
	if errors.Is(err, ErrNoSpot) {
		g.mu.Lock()
		g.syncWait = ownersNever
		g.mu.Unlock()
		owners, err = nil, nil
	}
	if err != nil {
		g.opts.Log.Warn("laptops: whose the laptops are was not read", "err", err) // the last list stands
		return
	}
	g.SetOwners(owners, taken)
}

// Person hands an event about the laptop host to the spot of the person with the
// subject owner, over the core's route for events that are for one person.
func (e *Events) Person(ctx context.Context, owner, host string, ev events.Event) (events.Outcome, error) {
	var out events.Outcome
	client := e.PersonClient
	if client == nil {
		client = e.Client
	}
	return out, e.people(ctx, client, http.MethodPost, "/events/person", map[string]any{"person": owner, "device": host, "event": ev}, &out)
}

// Owners tells the core how the laptops of people stand and answers whose each is.
func (e *Events) Owners(ctx context.Context, mine map[string]Owned) (map[string]string, error) {
	var out struct {
		Devices map[string]string `json:"devices"`
	}
	return out.Devices, e.people(ctx, e.Client, http.MethodPost, "/events/person/devices", map[string]any{"states": mine}, &out)
}

// Take gives the laptop host to the person whose pass it showed, and answers
// their subject.
func (e *Events) Take(ctx context.Context, host, pass string) (string, error) {
	var out struct {
		Person string `json:"person"`
	}
	err := e.people(ctx, e.Client, http.MethodPost, "/events/person/devices/take", map[string]string{"device": host, "pass": pass}, &out)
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
