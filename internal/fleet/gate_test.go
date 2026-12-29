package fleet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func laptop(host string, diskReady bool) Report {
	note := "212 GB free of 476 GB"
	if !diskReady {
		note = "1 GB free of 476 GB"
	}
	return Report{Host: host, At: time.Unix(1766000000, 0), Parts: []Part{
		{Name: "battery", Kind: "battery", Ready: true, Note: "91% of design capacity"},
		{Name: "disk0", Kind: "volume", Ready: diskReady, Note: note},
	}}
}

type yes struct{ asked int }

func (y *yes) Decide(context.Context, *Report, Report) (Verdict, error) {
	y.asked++
	return Verdict{Attention: true, Reason: "storage", Summary: "needs attention: 97% likely, about storage"}, nil
}

// A laptop is worth an event when it needs attention and when it is well
// again, and nothing in between: the same state reported again sends none,
// and neither does a laptop that is well at first sight.
func TestGate_OnlyAChangeThatMattersBecomesAnEvent(t *testing.T) {
	var got []event
	intake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer placeholder" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var e event
		_ = json.Unmarshal(raw, &e)
		got = append(got, e)
	}))
	defer intake.Close()
	ev := &Events{URL: intake.URL + "/events/laptops/", Bearer: "placeholder", Client: intake.Client()}
	model := &yes{}
	file := filepath.Join(t.TempDir(), "laptops.json")
	newGate := func() *Gate {
		return NewGate(GateOptions{Decide: model, File: file, Send: func(p *Payload) bool { return ev.Send(context.Background(), p) }})
	}
	g := newGate()
	turn := func(r Report) {
		g.Observe(r)
		for len(g.judge) > 0 {
			g.decide(context.Background(), <-g.judge)
		}
		g.flushChanged()
	}

	turn(laptop("lap-1", true))
	turn(laptop("lap-1", true))
	if len(got) != 0 || model.asked != 0 {
		t.Fatalf("a well laptop sent %d events and asked the model %d times", len(got), model.asked)
	}
	turn(laptop("lap-1", false))
	turn(laptop("lap-1", false))
	if len(got) != 1 || got[0].Type != "computer-storage" || got[0].Severity != "warning" || got[0].Source != "lap-1" || model.asked != 1 {
		t.Fatalf("a failed disk gave %+v (model asked %d), want one storage warning for lap-1", got, model.asked)
	}

	// The spot is suspended and runs again: it knows the laptop's state from
	// its own file and does not send the same event twice.
	g.save()
	g = newGate()
	turn(laptop("lap-1", false))
	if len(got) != 1 {
		t.Fatalf("after a restart the same state sent an event again: %+v", got)
	}
	turn(laptop("lap-1", true))
	if len(got) != 2 || got[1].Type != "computer-well-again" || got[1].Severity != "info" {
		t.Fatalf("a recovery gave %+v, want one recovered event", got)
	}
}

// An event the intake did not take is offered again, alone.
func TestGate_KeepsWhatTheIntakeDidNotTake(t *testing.T) {
	up := false
	var sent []string
	g := NewGate(GateOptions{Send: func(p *Payload) bool {
		if !up {
			return false
		}
		for _, c := range p.Changed {
			sent = append(sent, c.Host)
		}
		return true
	}})
	g.Observe(laptop("lap-a", false))
	g.Observe(laptop("lap-b", false))
	g.flushChanged()
	up = true
	g.flushChanged()
	if len(sent) != 2 {
		t.Fatalf("sent %v, want both laptops once", sent)
	}
}

// The group's state follows its laptops: degraded with their names while one
// needs attention, ready when none does, and every event has the group as
// its source.
func TestEvents_AGroupReportsItsState(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		paths, bodies = append(paths, r.URL.Path), append(bodies, b)
		mu.Unlock()
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Client: srv.Client(), Group: "office-laptops", Reporter: "spot-1"}
	bad := State{Host: "lap-7", At: time.Now(), Parts: []StatePart{{Kind: "volume", Name: "disk0", Note: "1 GB free", Ready: false}}}
	if !e.Send(context.Background(), &Payload{Changed: []State{bad}}) {
		t.Fatal("the event was not taken")
	}
	if err := e.State(context.Background(), Attention{Of: 3, Need: 1, ByKind: map[string]int{"volume": 1}, New: 1, Names: []string{"lap-7"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.State(context.Background(), Attention{Of: 3}); err != nil {
		t.Fatal(err)
	}
	if err := e.State(context.Background(), Attention{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 4 || paths[0] != "/events/laptops/" || paths[1] != "/events/status/" || paths[2] != "/events/status/" {
		t.Fatalf("paths = %v", paths)
	}
	if bodies[0]["source"] != "office-laptops" || !strings.HasPrefix(bodies[0]["message"].(string), "lap-7") {
		t.Fatalf("event = %v", bodies[0])
	}
	deg := bodies[1]["degraded"].([]any)
	if len(deg) != 1 || deg[0].(map[string]any)["service"] != "office-laptops" || deg[0].(map[string]any)["status"] != "2/3 1 of 3 laptops need attention, all on and reporting · volume 1 · 1 new in the last hour · latest: lap-7" ||
		bodies[1]["reporter"] != "spot-1" || bodies[1]["declare"] != true {
		t.Fatalf("state = %v", bodies[1])
	}
	if len(bodies[2]["degraded"].([]any)) != 0 || bodies[2]["scope"].([]any)[0] != "office-laptops" {
		t.Fatalf("recovered state = %v", bodies[2])
	}
	// With the last laptop gone, revoked say, nothing said of it is left.
	if len(bodies[3]["degraded"].([]any)) != 0 || bodies[3]["declare"] != false {
		t.Fatalf("state with no laptop = %v", bodies[3])
	}
}

// What needs attention is told with its kinds, how much of it is new and
// which turned last; the numbers of the hello come from the same.
func TestGate_AttentionSaysWhatKindHowNewAndWhichTurnedLast(t *testing.T) {
	now := time.Unix(1766000000, 0)
	g := NewGate(GateOptions{Now: func() time.Time { return now }})
	bad := func(host, kind string) Report {
		return Report{Host: host, At: now, Parts: []Part{{Name: "p", Kind: kind, Ready: false}, {Name: "cpu", Kind: "CPU", Ready: true}}}
	}
	g.Observe(bad("lap-old", "Volume"))
	now = now.Add(3 * time.Hour)
	g.Observe(bad("lap-b", "Volume"))
	now = now.Add(time.Minute)
	g.Observe(bad("lap-a", "Battery"))
	g.Observe(Report{Host: "lap-well", At: now, Parts: []Part{{Name: "cpu", Kind: "CPU", Ready: true}}})
	// The same fault told again is not new again.
	now = now.Add(time.Minute)
	r := bad("lap-old", "Volume")
	r.Parts[0].Note = "less free"
	g.Observe(r)

	a := g.NeedAttention()
	if a.Of != 4 || a.Need != 3 || a.ByKind["Volume"] != 2 || a.ByKind["Battery"] != 1 || a.New != 2 {
		t.Fatalf("attention = %+v", a)
	}
	if len(a.Names) != 3 || a.Names[0] != "lap-a" || a.Names[1] != "lap-b" || a.Names[2] != "lap-old" {
		t.Fatalf("names, the one that turned last first: %v", a.Names)
	}
	if got := attentionLine(a); got != "3 of 4 laptops need attention, all on and reporting · Volume 2, Battery 1 · 2 new in the last hour · latest: lap-a (Battery p not ready), lap-b (Volume p not ready), lap-old (Volume p not ready)" {
		t.Fatalf("line = %q", got)
	}
	c := Counts(a, g, 7)
	if c["laptops"] != 4 || c["need-attention"] != 3 || c["new-last-hour"] != 2 || c["attention.volume"] != 2 || c["attention.battery"] != 1 || c["refused"] != 7 || c["reports"] != 5 {
		t.Fatalf("counts = %v", c)
	}
	if len(c) > helloCounts {
		t.Fatalf("%d numbers, a hello takes %d", len(c), helloCounts)
	}
}

func TestEvents_HelloTellsTheNumbers(t *testing.T) {
	var path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Client: srv.Client(), Group: "office-laptops", Reporter: "spot-1"}
	if err := e.Hello(context.Background(), "office-laptops-fleet", "v1", time.Minute, map[string]int64{"laptops": 4}, "4 laptops"); err != nil {
		t.Fatal(err)
	}
	if path != "/events/hello" || body["name"] != "office-laptops-fleet" || body["kind"] != "push" || body["intervalSeconds"] != float64(60) ||
		body["counts"].(map[string]any)["laptops"] != float64(4) || body["note"] != "4 laptops" {
		t.Fatalf("hello to %s = %v", path, body)
	}
}

// A laptop that warns of itself while every part is ready is a forecast:
// told once, counted, and counted as foreseen when the part then fails. One
// that fails with no warning is counted as unforeseen.
func TestGate_AWarningIsAForecastAndIsCheckedAgainstWhatHappens(t *testing.T) {
	now := time.Unix(1766000000, 0)
	var sent []State
	g := NewGate(GateOptions{Now: func() time.Time { return now }, Send: func(p *Payload) bool {
		sent = append(sent, p.Changed...)
		return true
	}})
	for _, h := range []string{"lap-1", "lap-2", "lap-3"} {
		g.Observe(laptop(h, true))
	}
	w := Warning{Part: "C:", Kind: "Volume", Reason: "VolumeFillingUp", Message: "volume C: has 31.0 GB free and loses 14.0 GB a week: under 5 GB in about 13 days"}
	g.Warn("lap-1", w)
	g.Warn("lap-1", w) // the same again is not told twice
	g.flushChanged()
	var fc []State
	for _, s := range sent {
		if s.Forecast != nil {
			fc = append(fc, s)
		}
	}
	if len(fc) != 1 || fc[0].Host != "lap-1" {
		t.Fatalf("forecasts told = %+v", fc)
	}
	ev, ok := eventOf(fc[0])
	if !ok || ev.Type != "computer-forecast" || !strings.Contains(ev.Message, "under 5 GB in about 13 days") {
		t.Fatalf("event = %+v", ev)
	}
	if a := g.NeedAttention(); a.Forecast != 1 || a.Need != 0 {
		t.Fatalf("attention = %+v", a)
	}
	now = now.Add(time.Hour)
	g.Observe(laptop("lap-1", false)) // what was warned of happened
	g.Observe(laptop("lap-2", false)) // no warning came before this one
	if g.Foreseen.Load() != 1 || g.Unforeseen.Load() != 1 {
		t.Fatalf("foreseen = %d, unforeseen = %d", g.Foreseen.Load(), g.Unforeseen.Load())
	}
	if a := g.NeedAttention(); a.Forecast != 0 || a.Need != 2 {
		t.Fatalf("attention after = %+v", a)
	}
}

// sees is a decision model that also judges a warning.
type sees struct{ yes }

func (*sees) Foresee(context.Context, string, string, Warning) (Verdict, error) {
	return Verdict{Attention: true, Reason: "storage", Summary: "will need attention: 90% likely, about storage"}, nil
}

// A few laptops that need attention among many leave the group ready; each is
// still its own event. At DegradedShare the group is degraded.
func TestEvents_AGroupIsDegradedOnlyFromItsShare(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Client: srv.Client(), Group: "office-laptops", Reporter: "spot-1", DegradedShare: 0.1}
	for _, need := range []int{400, 1000} {
		if err := e.State(context.Background(), Attention{Of: 10000, Need: need, ByKind: map[string]int{"volume": need}}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if n := len(bodies[0]["degraded"].([]any)); n != 0 {
		t.Fatalf("4%% need attention: the group must be ready, got %v", bodies[0])
	}
	if n := len(bodies[1]["degraded"].([]any)); n != 1 {
		t.Fatalf("10%% need attention: the group must be degraded, got %v", bodies[1])
	}
}

// A group whose every laptop needs attention is not told as 0 of N, which the
// intake reads as down, and the line has the laptop's own words on its disk.
func TestEvents_EveryLaptopNeedsAttentionIsNotDown(t *testing.T) {
	var status string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var b struct {
			Degraded []struct{ Status string }
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if len(b.Degraded) == 1 {
			status = b.Degraded[0].Status
		}
	}))
	defer srv.Close()
	g := NewGate(GateOptions{})
	g.Observe(Report{Host: "lap-1", Parts: []Part{
		{Name: "Data", Kind: "Volume", Note: "volume Data has 2.1 GB free (0.4%)"}, {Name: "cpu", Kind: "CPU", Ready: true}}})
	e := &Events{URL: srv.URL + "/events/laptops/", Client: srv.Client(), Group: "laptops", Reporter: "spot-1"}
	if err := e.State(context.Background(), g.NeedAttention()); err != nil {
		t.Fatal(err)
	}
	want := "1 of 1 laptops need attention, all on and reporting · Volume 1 · 1 new in the last hour · latest: lap-1 (volume Data has 2.1 GB free (0.4%))"
	if status != want {
		t.Fatalf("status = %q", status)
	}
}

// A spot that sleeps between reports tells the group's state when a report
// comes, not at the minute's tick it does not live to see; with no further
// report it tells nothing more.
func TestGate_AReportTellsTheStateAtOnce(t *testing.T) {
	told := make(chan Attention, 10)
	g := NewGate(GateOptions{State: func(a Attention) { told <- a }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = g.Start(ctx) }()
	defer func() { cancel(); <-done }()
	g.Observe(Report{Host: "lap-1", Parts: []Part{{Name: "Data", Kind: "Volume", Note: "2 GB free"}}})
	select {
	case a := <-told:
		if a.Of != 1 || a.Need != 1 {
			t.Fatalf("attention = %+v", a)
		}
	case <-time.After(3 * gateChangedEvery):
		t.Fatal("the state was not told after a report")
	}
	select {
	case a := <-told:
		t.Fatalf("told again with no report: %+v", a)
	case <-time.After(2 * gateChangedEvery):
	}
}
