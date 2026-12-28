package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
			g.person(context.Background(), j)
		case j.warn != nil:
			g.foresee(context.Background(), j)
		default:
			g.decide(context.Background(), j)
		}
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
	if len(it) != 1 || it[0].Verdict == nil || !it[0].Verdict.Attention || it[0].Verdict.Reason != "storage" {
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
	if len(told) != 1 || told[0].Verdict.Attention {
		t.Fatalf("a warning, to those who look after it: %+v", told)
	}
	if model.asked != 0 {
		t.Fatalf("the decision model was asked here %d times", model.asked)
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
	j := <-g.judge
	g.person(context.Background(), j)
	if model.asked != 2 {
		t.Fatal("judged here at the first failure")
	}
	j.tries = personTries - 1
	g.person(context.Background(), j)
	if model.asked != 3 {
		t.Fatal("not judged here after the last try")
	}
	// A change that another one has overtaken is not told.
	spot.err = nil
	g.Observe(laptop("two", true))
	g.person(context.Background(), j)
	if got := spot.took(); got != "" {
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
	if model.asked != 0 || spot.took() == "" {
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
	told = nil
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
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		got = r.Method + " " + r.URL.Path + " " + in["device"] + " " + in["pass"]
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"person":"github:ann","devices":{"lap":"github:ann"}}`))
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Client: srv.Client()}
	who, err := e.Take(t.Context(), "lap", "p")
	if err != nil || who != "github:ann" || got != "POST /events/person/devices lap p" {
		t.Fatalf("%q %v %q", who, err, got)
	}
	all, err := e.Owners(t.Context())
	if err != nil || all["lap"] != "github:ann" || got != "GET /events/person/devices  " {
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
