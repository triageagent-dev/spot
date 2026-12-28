package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/triageagent-dev/spot/internal/events"
)

// ownerSpot is the spot of a person as the core's route shows it.
type ownerSpot struct {
	got []string
	out events.Outcome
	err error
}

func (o *ownerSpot) take(_ context.Context, owner, _ string, e events.Event) (events.Outcome, error) {
	if o.err != nil {
		return events.Outcome{}, o.err
	}
	line := owner + "|" + e.Subject + "|" + e.Topic + "|" + e.Text
	if e.Problem {
		line += "|problem"
	}
	o.got = append(o.got, line)
	out := o.out
	if e.Report {
		out.Report = &events.Report{Subject: e.Subject, Topic: e.Topic, Problem: e.Problem}
	}
	return out, nil
}

func (o *ownerSpot) took() string {
	s := strings.Join(o.got, "\n")
	o.got = nil
	return s
}

func work(g *Gate) {
	for len(g.judge) > 0 {
		switch j := <-g.judge; {
		case j.owner != "":
			g.personLine(context.Background(), j.owner)
		case j.warn != nil:
			g.foresee(context.Background(), j)
		default:
			g.decide(context.Background(), j)
		}
	}
}

// again goes on with every line that waits, as the end of its wait does.
func again(g *Gate) {
	for owner := range g.lines {
		g.personLine(context.Background(), owner)
	}
}

func TestGate_AnOwnersSpotIsToldInPlaceOfTheModel(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	spot, model := &ownerSpot{out: events.Outcome{Do: events.Know}}, &yes{}
	var told []State
	opts := GateOptions{Now: func() time.Time { return now }, Decide: model, Person: spot.take, File: filepath.Join(t.TempDir(), "f"),
		Send: func(p *Payload) bool { told = append(told, p.Changed...); return true }}
	g := NewGate(opts)
	turn := func(r Report) []State {
		told = nil
		g.Observe(r)
		work(g)
		g.flushChanged()
		return told
	}
	g.setOwner("lap", "github:ann")
	r := laptop("lap", true)
	r.Description = "Some Book"
	if it := turn(r); len(it) != 0 {
		t.Fatalf("a well laptop reached those who look after it: %+v", it)
	}
	if got := spot.took(); got != "github:ann|laptop lap|connection|The person's laptop lap (Some Book) is connected: you hear of what changes on it." {
		t.Fatalf("the first event: %q", got)
	}
	turn(r)
	if got := spot.took(); got != "" {
		t.Fatalf("the same state was told again: %q", got)
	}
	it := turn(laptop("lap", false))
	if got := spot.took(); got != "github:ann|laptop lap|volume disk0|1 GB free of 476 GB|problem" {
		t.Fatalf("a problem: %q", got)
	}
	if len(it) != 1 || it[0].Verdict == nil || !it[0].Verdict.Attention || it[0].Verdict.Model == "the owner's spot" {
		t.Fatalf("those who look after it: %+v", it)
	}
	// What the spot was told outlives this run.
	g.save()
	g = NewGate(opts)
	g.setOwner("lap", "github:ann")
	it = turn(laptop("lap", true))
	if got := spot.took(); got != "github:ann|laptop lap|volume disk0|ready again" {
		t.Fatalf("the end of it: %q", got)
	}
	if len(it) != 1 || !it[0].Recovered {
		t.Fatalf("those who look after it, at the end: %+v", it)
	}
	// A new owner hears of the laptop, although nothing changed on it.
	g.setOwner("lap", "github:bob")
	turn(laptop("lap", true))
	if got := spot.took(); !strings.HasPrefix(got, "github:bob|laptop lap|connection|") {
		t.Fatalf("a new owner: %q", got)
	}
	// A warning: the spot's word goes with it.
	spot.out = events.Outcome{Do: events.Know, Likely: 0.1}
	told = nil
	g.Warn("lap", Warning{Kind: "volume", Part: "disk0", Reason: "r", Message: "full in 9 days"})
	work(g)
	g.flushChanged()
	if got := spot.took(); !strings.Contains(got, "|volume disk0|A forecast, every part is ready now: full in 9 days") {
		t.Fatalf("a warning: %q", got)
	}
	if len(told) != 1 || told[0].Forecast == nil || (told[0].Verdict != nil && told[0].Verdict.Model == "the owner's spot") {
		t.Fatalf("a warning, to those who look after it: %+v", told)
	}
	if model.asked == 0 {
		t.Fatal("what those who look after it hear was not judged here")
	}
}

func TestGate_ALaptopIsJudgedHereWithoutAnOwnersSpot(t *testing.T) {
	spot, model := &ownerSpot{err: ErrNoSpot}, &yes{}
	var told []State
	g := NewGate(GateOptions{Decide: model, Person: spot.take, Send: func(p *Payload) bool { told = append(told, p.Changed...); return true }})
	g.setOwner("lap", "github:ann")
	g.Observe(laptop("lap", false))
	work(g)
	g.Observe(laptop("free", false)) // nobody's
	work(g)
	g.flushChanged()
	if model.asked != 2 || len(told) != 2 {
		t.Fatalf("asked %d, told %+v", model.asked, told)
	}

	// A spot at work is asked again later and not lost; after the last try the
	// laptop is judged here.
	spot.err = errors.New("at work")
	g.setOwner("two", "github:ann")
	g.Observe(laptop("two", false))
	work(g)
	if model.asked != 2 {
		t.Fatal("judged here at the first failure")
	}
	g.lines["github:ann"][0].tries = personTries - 1
	again(g)
	if model.asked != 3 || len(g.lines) != 0 {
		t.Fatalf("not judged here after the last try: %d, %v", model.asked, g.lines)
	}
	// A change that another one has overtaken is not told.
	g.setOwner("three", "github:ann")
	g.Observe(laptop("three", false))
	work(g)
	spot.err = nil
	g.Observe(laptop("three", true))
	again(g)
	if got := spot.took(); strings.Contains(got, "problem") || strings.Count(got, "\n") != 0 {
		t.Fatalf("an overtaken change: %q", got)
	}
}

func TestEvents_Person(t *testing.T) {
	code, body := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Person string       `json:"person"`
			Device string       `json:"device"`
			Event  events.Event `json:"event"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		body = r.URL.Path + "|" + r.Header.Get("Authorization") + "|" + in.Person + "|" + in.Device + "|" + in.Event.Topic
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"do":"tell"}`))
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Bearer: "p", PersonClient: srv.Client()}
	out, err := e.Person(t.Context(), "github:ann", "lap", events.Event{Subject: "s", Topic: "disk", Text: "t"})
	if err != nil || out.Do != events.Tell || body != "/events/person|Bearer p|github:ann|lap|disk" {
		t.Fatalf("%+v %v %q", out, err, body)
	}
	for c, none := range map[int]bool{404: true, 403: true, 400: true, 405: true, 503: false, 429: false} {
		code = c
		if _, err := e.Person(t.Context(), "github:ann", "lap", events.Event{}); err == nil || errors.Is(err, ErrNoSpot) != none {
			t.Errorf("%d: %v", c, err)
		}
	}
}

func TestGate_ALaptopGivenBackIsJudgedHereAgain(t *testing.T) {
	spot, model := &ownerSpot{out: events.Outcome{Do: events.Know}}, &yes{}
	var told []State
	opts := GateOptions{Decide: model, Person: spot.take, File: filepath.Join(t.TempDir(), "f"),
		Send: func(p *Payload) bool { told = append(told, p.Changed...); return true }}
	g := NewGate(opts)
	before := g.Taken()
	g.setOwner("lap", "github:ann")
	g.SetOwners(nil, before) // read before the laptop was taken over
	g.Observe(laptop("lap", false))
	work(g)
	if model.asked > 1 || spot.took() == "" {
		t.Fatal("an old list took the laptop back")
	}
	// A new run knows it before the core gives the list.
	g.save()
	g = NewGate(opts)
	g.Observe(laptop("lap", true))
	work(g)
	if spot.took() == "" {
		t.Fatal("the new run did not tell the owner's spot")
	}
	g.SetOwners(map[string]string{"other": "github:bob"}, g.Taken())
	g.flushChanged()
	told, model.asked = nil, 0
	g.Observe(laptop("lap", false))
	work(g)
	g.flushChanged()
	if got := spot.took(); got != "" || model.asked != 1 || len(told) != 1 {
		t.Fatalf("given back: %q, asked %d, told %+v", got, model.asked, told)
	}
	// Taken over again, the spot is told of the laptop again.
	g.SetOwners(map[string]string{"lap": "github:ann"}, g.Taken())
	g.Observe(laptop("lap", false))
	work(g)
	if got := spot.took(); !strings.Contains(got, "|connection|") || !strings.Contains(got, "|problem") {
		t.Fatalf("taken over again: %q", got)
	}
}

func TestEvents_TakeAndOwners(t *testing.T) {
	code, got := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Device, Pass string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = r.Method + " " + r.URL.Path + " " + in.Device + " " + in.Pass
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"person":"github:ann","devices":{"lap":"github:ann"}}`))
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Client: srv.Client()}
	who, err := e.Take(t.Context(), "lap", "p")
	if err != nil || who != "github:ann" || got != "POST /events/person/devices/take lap p" {
		t.Fatalf("%q %v %q", who, err, got)
	}
	all, err := e.Owners(t.Context(), map[string]Owned{"lap": {State: "ready"}})
	if err != nil || all["lap"] != "github:ann" || got != "POST /events/person/devices  " {
		t.Fatalf("%v %v %q", all, err, got)
	}
	code = http.StatusBadRequest
	if _, err := e.Take(t.Context(), "lap", "p"); !errors.Is(err, ErrNoSpot) {
		t.Fatal(err)
	}
	code = http.StatusServiceUnavailable
	if _, err := e.Take(t.Context(), "lap", "p"); err == nil || errors.Is(err, ErrNoSpot) {
		t.Fatal(err)
	}
}

// twoDown is a laptop with two parts not ready.
func twoDown(host string) Report {
	r := laptop(host, false)
	for i := range r.Parts {
		if r.Parts[i].Name == "battery" {
			r.Parts[i].Ready, r.Parts[i].Note = false, "worn"
		}
	}
	return r
}

// A spot that took one event of a report and is at work for the next one goes on
// from there, and what it reported of the first is not lost.
func TestGate_AReportOfSeveralEventsGoesOnWhereItStopped(t *testing.T) {
	var told []State
	var got []string
	busy := false
	g := NewGate(GateOptions{Decide: &yes{}, Send: func(p *Payload) bool { told = append(told, p.Changed...); return true },
		Person: func(_ context.Context, _, _ string, e events.Event) (events.Outcome, error) {
			if busy {
				return events.Outcome{}, errors.New("at work")
			}
			got = append(got, e.ID+" "+e.Topic)
			if len(got) == 2 { // the connection and the first problem, which starts a turn
				busy = true
				return events.Outcome{Do: events.Tell, Report: &events.Report{Problem: true}}, nil
			}
			return events.Outcome{Do: events.Know}, nil
		}})
	g.setOwner("lap", "github:ann")
	g.Observe(twoDown("lap"))
	work(g)
	if len(got) != 2 || len(g.marks["lap"].told) != 1 || !g.marks["lap"].owed {
		t.Fatalf("%q, mark %+v", got, g.marks["lap"])
	}
	busy = false
	again(g)
	g.flushChanged()
	if len(got) != 3 || !strings.HasSuffix(got[2], "volume disk0") || len(told) != 1 || !told[0].Verdict.Attention || g.marks["lap"].owed {
		t.Fatalf("%q, told %+v", got, told)
	}
}

// What was reported of a state that was overtaken goes with the one that stands.
func TestGate_WhatIsOwedGoesWithTheNextState(t *testing.T) {
	var told []State
	var g *Gate
	first := true
	g = NewGate(GateOptions{Send: func(p *Payload) bool { told = append(told, p.Changed...); return true },
		Person: func(_ context.Context, _, _ string, e events.Event) (events.Outcome, error) {
			if e.Problem && first {
				first = false
				g.Observe(twoDown("lap")) // while the first is told
				return events.Outcome{Do: events.Know, Report: &events.Report{Problem: true}}, nil
			}
			return events.Outcome{Do: events.Know}, nil
		}})
	g.setOwner("lap", "github:ann")
	g.Observe(laptop("lap", false))
	work(g)
	g.flushChanged()
	if len(told) != 1 || len(told[0].Parts) != 2 {
		t.Fatalf("%+v", told)
	}
}

// The laptop's clock is behind: a problem after a forecast is not taken for an
// older word. All a spot is told is stamped by one clock.
func TestGate_WhatASpotIsToldIsStampedByOneClock(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 500, time.UTC)
	var at []time.Time
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Person: func(_ context.Context, _, _ string, e events.Event) (events.Outcome, error) {
		at = append(at, e.At)
		return events.Outcome{Do: events.Know}, nil
	}})
	g.setOwner("lap", "github:ann")
	g.Warn("lap", Warning{Kind: "volume", Part: "disk0", Reason: "r", Message: "full soon"})
	work(g)
	now = now.Add(time.Second)
	r := laptop("lap", false)
	r.At = now.Add(-time.Hour)
	g.Observe(r)
	work(g)
	for i := 1; i < len(at); i++ {
		if at[i].Before(at[i-1]) {
			t.Fatalf("%v", at)
		}
	}
	if len(at) != 3 {
		t.Fatalf("%v", at)
	}
}

// A person who wants quiet, or a spot with no model, does not make a forecast
// harmless to those who look after the laptops.
func TestGate_AForecastTheSpotDidNotJudgeIsJudgedHere(t *testing.T) {
	var told []State
	g := NewGate(GateOptions{Decide: &yes{}, Person: (&ownerSpot{out: events.Outcome{Do: events.Know}}).take,
		Send: func(p *Payload) bool { told = append(told, p.Changed...); return true }})
	g.setOwner("lap", "github:ann")
	g.Warn("lap", Warning{Kind: "volume", Part: "disk0", Reason: "r", Message: "full soon"})
	work(g)
	g.flushChanged()
	if len(told) != 1 || told[0].Forecast == nil || (told[0].Verdict != nil && !told[0].Verdict.Attention) || g.fores["lap"].calm {
		t.Fatalf("%+v", told)
	}
}

// A laptop whose person's spot is off says nothing new at every health check.
func TestGate_AnOwnerWhoseSpotIsOffCostsNothing(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	model := &yes{}
	var told []State
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Decide: model, Person: (&ownerSpot{err: ErrNoSpot}).take,
		Send: func(p *Payload) bool { told = append(told, p.Changed...); return true }})
	g.setOwner("lap", "github:ann")
	for range 5 {
		g.Observe(laptop("lap", false))
		work(g)
		g.flushChanged()
		now = now.Add(time.Hour)
	}
	if model.asked != 1 || len(told) != 1 {
		t.Fatalf("asked %d, told %d times", model.asked, len(told))
	}
	now = now.Add(DefaultWhole)
	g.Observe(laptop("lap", false))
	work(g)
	g.flushChanged()
	if len(told) != 2 {
		t.Fatalf("not told whole when due: %d", len(told))
	}
}

func TestGate_TheCoreHearsHowThePeoplesLaptopsStand(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	var said []map[string]Owned
	owners, fail := map[string]string{"lap": "github:ann"}, error(nil)
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Person: (&ownerSpot{}).take,
		Owners: func(_ context.Context, m map[string]Owned) (map[string]string, error) {
			said = append(said, m)
			return owners, fail
		}})
	sync := func() int { n := len(said); g.syncOwners(t.Context()); return len(said) - n }
	g.Observe(laptop("lap", true))
	g.Observe(laptop("free", false))
	if sync() != 1 || len(said[0]) != 0 || g.owners["lap"] != "github:ann" {
		t.Fatalf("%+v %v", said, g.owners)
	}
	if sync() != 0 {
		t.Fatal("asked again at once")
	}
	now = now.Add(time.Second)
	g.Observe(laptop("lap", false))
	if sync() != 1 || said[1]["lap"].State != "attention" || said[1]["lap"].Note == "" || said[1]["lap"].Since == 0 || len(said[1]) != 1 {
		t.Fatalf("a change: %+v", said)
	}
	now, fail = now.Add(2*time.Minute), errors.New("away")
	if sync() != 1 || g.owners["lap"] == "" {
		t.Fatal("a list that could not be read took the laptop back")
	}
	now, fail = now.Add(2*time.Minute), ErrNoSpot
	if sync() != 1 || len(g.owners) != 0 {
		t.Fatal("a core that hands none over")
	}
	now = now.Add(2 * time.Minute)
	if sync() != 0 {
		t.Fatal("asked such a core every minute")
	}
}

// A spot at work for one event hears the next one after it, never before: what is
// new would make what waits an old word.
func TestGate_AOneSpotHearsInOrder(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	var got []events.Event
	var g *Gate
	busy, at := true, 0
	g = NewGate(GateOptions{Now: func() time.Time { now = now.Add(time.Millisecond); return now },
		Person: func(_ context.Context, _, _ string, e events.Event) (events.Outcome, error) {
			if at++; busy {
				return events.Outcome{}, errors.New("at work")
			}
			got = append(got, e)
			return events.Outcome{Do: events.Know}, nil
		}})
	g.setOwner("one", "github:ann")
	g.setOwner("two", "github:ann")
	g.Observe(laptop("one", false))
	work(g)
	g.Warn("two", Warning{Kind: "volume", Part: "disk0", Reason: "r", Message: "full soon"})
	g.Observe(laptop("two", false))
	work(g)
	if at != 1 {
		t.Fatalf("a spot at work was asked %d times", at)
	}
	busy = false
	again(g)
	for i := 1; i < len(got); i++ {
		if got[i].At.Before(got[i-1].At) {
			t.Fatalf("out of order: %+v", got)
		}
	}
	if len(got) != 5 || got[0].Subject != "laptop one" || got[4].Subject != "laptop two" || !got[4].Problem || len(g.lines) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Run with -race: many laptops of one person at once, one event at a time.
func TestGate_OneSpotHasOneWorker(t *testing.T) {
	var in, most, n atomic.Int64
	g := NewGate(GateOptions{Person: func(context.Context, string, string, events.Event) (events.Outcome, error) {
		most.Store(max(most.Load(), in.Add(1)))
		time.Sleep(time.Millisecond)
		in.Add(-1)
		n.Add(1)
		return events.Outcome{Do: events.Know}, nil
	}})
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = g.Start(ctx) }()
	for i := range 40 {
		host := fmt.Sprintf("lap-%d", i)
		g.setOwner(host, "github:ann")
		g.Observe(laptop(host, true))
	}
	for i := 0; n.Load() < 40 && i < 500; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	if n.Load() != 40 || most.Load() != 1 {
		t.Fatalf("%d events, %d at once", n.Load(), most.Load())
	}
}
