package triggers

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2aclient"
	"github.com/a2aproject/a2a-go/a2aclient/agentcard"
)

const (
	testKey  = "task-1"
	testGoal = "look at the checkout pods and say what is wrong"
	testWS   = "ws-1"
	testTok  = "tok-1"
)

// taskCore is the core as a task actor meets it: it confirms a task for the
// bearers it knows and receives the push notifications the SDK sends.
type taskCore struct {
	srv *httptest.Server

	mu        sync.Mutex
	bearers   map[string]bool // the bearers the core confirms
	goal      string
	workspace string // what the answer names; empty = nothing
	status    int    // a status to answer the confirmation with instead
	confirms  []string
	pushes    []pushed
	reports   int
	// redirect answers every push with a 307 towards this URL, and counts them.
	redirect   string
	redirected int
}

type pushed struct {
	Auth, Token, Path string
	Task              a2a.Task
}

func newTaskCore(t *testing.T) *taskCore {
	t.Helper()
	c := &taskCore{bearers: map[string]bool{testTok: true}, goal: testGoal}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+LinkTasksPath+"/{key}", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		c.confirms = append(c.confirms, tok)
		switch {
		case c.status != 0:
			w.WriteHeader(c.status)
		case !c.bearers[tok]:
			w.WriteHeader(http.StatusUnauthorized)
		case r.PathValue("key") != testKey:
			w.WriteHeader(http.StatusNotFound)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"key": testKey, "goal": c.goal, "title": "Checkout pods", "replyTo": "$req", "workspace": c.workspace})
		}
	})
	mux.HandleFunc("POST "+LinkTasksPath+"/{key}/events", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		to := c.redirect
		if to != "" {
			c.redirected++
		}
		c.mu.Unlock()
		if to != "" {
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
			return
		}
		var task a2a.Task
		if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		c.pushes = append(c.pushes, pushed{r.Header.Get("Authorization"), r.Header.Get("X-A2A-Notification-Token"), r.URL.Path, task})
		c.mu.Unlock()
	})
	mux.HandleFunc(LinkReportPath, func(http.ResponseWriter, *http.Request) {
		c.mu.Lock()
		c.reports++
		c.mu.Unlock()
	})
	c.srv = httptest.NewServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

// ended is the state of the last push when it is a terminal one.
func (c *taskCore) ended() (a2a.TaskState, *pushed) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pushes) == 0 {
		return "", nil
	}
	p := c.pushes[len(c.pushes)-1]
	if !p.Task.Status.State.Terminal() {
		return "", nil
	}
	return p.Task.Status.State, &p
}

func (c *taskCore) waitEnd(t *testing.T) (a2a.TaskState, *pushed) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st, p := c.ended(); st != "" {
			return st, p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the core got no terminal push notification")
	return "", nil
}

// actor is a task actor behind an HTTP server, with a stand-in for the process
// that runs the task: it runs what Wait gives it and ends it as run says.
type actor struct {
	ts   *TaskServer
	srv  *httptest.Server
	core *taskCore

	mu   sync.Mutex
	ran  []Task
	stop chan struct{}
}

func newActor(t *testing.T, core *taskCore, run func(a *actor, task Task) TaskResult) *actor {
	t.Helper()
	ts, err := NewTaskServer(core.srv.URL, testWS, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a := &actor{ts: ts, core: core, stop: make(chan struct{})}
	a.srv = httptest.NewServer(ts.Handler())
	t.Cleanup(a.srv.Close)
	ts.OnStop(func() { close(a.stop) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		task, err := ts.Wait(ctx)
		if err != nil {
			return
		}
		a.mu.Lock()
		a.ran = append(a.ran, task)
		a.mu.Unlock()
		ts.Finish(run(a, task))
	}()
	return a
}

func (a *actor) tasks() []Task {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Task(nil), a.ran...)
}

func okRun(_ *actor, task Task) TaskResult {
	return TaskResult{Memory: "item-7", Line: "the pods are fine: " + task.Key}
}

// client is the core's A2A client of the actor, with the bearer it sends.
func (a *actor) client(t *testing.T, bearer string) *a2aclient.Client {
	t.Helper()
	meta := a2aclient.CallMeta{}
	if bearer != "" {
		meta.Append("Authorization", "Bearer "+bearer)
	}
	c, err := a2aclient.NewFromEndpoints(context.Background(),
		[]a2a.AgentInterface{{URL: a.srv.URL, Transport: a2a.TransportProtocolJSONRPC}},
		a2aclient.WithConfig(a2aclient.Config{Polling: true}),
		a2aclient.WithInterceptors(a2aclient.NewStaticCallMetaInjector(meta)),
	)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// message is the core's one message/send, as the ADR writes it.
func (a *actor) message(goal, workspace, bearer string) *a2a.MessageSendParams {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: goal})
	msg.ContextID = testKey
	msg.Extensions = []string{TaskExtension}
	msg.Metadata = map[string]any{MetaWorkspace: workspace, MetaTaskKey: testKey, MetaTaskTitle: "Checkout pods", MetaReplyTo: "$req"}
	block := false
	return &a2a.MessageSendParams{
		Message: msg,
		Config: &a2a.MessageSendConfig{
			Blocking: &block,
			PushConfig: &a2a.PushConfig{
				URL: a.core.srv.URL + LinkTasksPath + "/" + testKey + "/events", Token: testKey,
				Auth: &a2a.PushAuthInfo{Schemes: []string{"Bearer"}, Credentials: bearer},
			},
		},
	}
}

func send(t *testing.T, c *a2aclient.Client, p *a2a.MessageSendParams) *a2a.Task {
	t.Helper()
	res, err := c.SendMessage(context.Background(), p)
	if err != nil {
		t.Fatalf("message/send: %v", err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("the answer is not a task: %#v", res)
	}
	return task
}

func TestATaskActorServesItsProbeAndItsCard(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	resp, err := http.Get(a.srv.URL + "/readyz")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("readyz: %v %v", resp, err)
	}
	_ = resp.Body.Close()

	resp, err = http.Get(a.srv.URL + "/.well-known/agent-card.json")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("card: %v %v", resp, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var card map[string]any
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	caps, _ := card["capabilities"].(map[string]any)
	exts, _ := caps["extensions"].([]any)
	ext, _ := exts[0].(map[string]any)
	schemes, _ := card["securitySchemes"].(map[string]any)
	bearer, _ := schemes["bearer"].(map[string]any)
	if card["name"] != "spot task" || card["url"] != "/" || card["preferredTransport"] != "JSONRPC" || card["protocolVersion"] != "0.3.0" ||
		caps["pushNotifications"] != true || caps["streaming"] == true ||
		len(exts) != 1 || ext["uri"] != TaskExtension || ext["required"] != true ||
		bearer["type"] != "http" || bearer["scheme"] != "bearer" {
		t.Fatalf("the card: %s", raw)
	}
	// The card names no workspace, spot or core.
	for _, s := range []string{testWS, core.srv.URL, "example"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("the card names %q: %s", s, raw)
		}
	}
	// The card the SDK's own client reads.
	got, err := agentcard.DefaultResolver.Resolve(context.Background(), a.srv.URL)
	if err != nil || got.Name != "spot task" || len(got.Capabilities.Extensions) != 1 || !got.Capabilities.PushNotifications {
		t.Fatalf("the client's card: %+v %v", got, err)
	}
}

func TestATaskTheCoreConfirmsRunsAndEndsCompletedWithItsArtifactInThePush(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	c := a.client(t, testTok)

	first := send(t, c, a.message("  "+testGoal+"\n", testWS, testTok))
	if first.Status.State != a2a.TaskStateSubmitted && first.Status.State != a2a.TaskStateWorking {
		t.Fatalf("the first answer is %q, not submitted or working", first.Status.State)
	}
	state, p := core.waitEnd(t)
	if state != a2a.TaskStateCompleted {
		t.Fatalf("the task ended %q", state)
	}
	if p.Auth != "Bearer "+testTok || p.Token != testKey || p.Path != LinkTasksPath+"/"+testKey+"/events" {
		t.Errorf("the push carries the task token and the key: %+v", p)
	}
	if len(p.Task.Artifacts) != 1 || len(p.Task.Artifacts[0].Parts) != 1 {
		t.Fatalf("artifacts: %+v", p.Task.Artifacts)
	}
	dp, ok := p.Task.Artifacts[0].Parts[0].(a2a.DataPart)
	if !ok {
		dpp, ok2 := p.Task.Artifacts[0].Parts[0].(*a2a.DataPart)
		if !ok2 {
			t.Fatalf("the artifact's part is %#v", p.Task.Artifacts[0].Parts[0])
		}
		dp = *dpp
	}
	if dp.Data["memory"] != "item-7" || dp.Data["line"] != "the pods are fine: "+testKey {
		t.Fatalf("the artifact: %+v", dp.Data)
	}

	got := a.tasks()
	if len(got) != 1 || got[0] != (Task{Key: testKey, Goal: testGoal, Title: "Checkout pods", ReplyTo: "$req", Token: testTok}) {
		t.Fatalf("the task that ran: %+v", got)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	if len(core.confirms) != 1 || core.confirms[0] != testTok {
		t.Errorf("the core was asked %v: once, with the message's bearer", core.confirms)
	}
	if core.reports != 0 {
		t.Error("a task actor sent a wake report")
	}
}

func TestAFailedRunEndsFailedWithTheSameArtifact(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, func(*actor, Task) TaskResult { return TaskResult{Memory: "item-8", Line: "failed: boom", Failed: true} })
	send(t, a.client(t, testTok), a.message(testGoal, testWS, testTok))
	state, p := core.waitEnd(t)
	if state != a2a.TaskStateFailed || len(p.Task.Artifacts) != 1 {
		t.Fatalf("%q %+v", state, p.Task)
	}
}

// A bearer the core refuses is no task: the A2A task ends rejected, nothing runs
// and the actor is still free for the next message.
// sendErr is a message/send the actor must answer with an error: no task is
// made for it, so nothing can be read, run or pushed.
func sendErr(t *testing.T, c *a2aclient.Client, p *a2a.MessageSendParams, want string) {
	t.Helper()
	res, err := c.SendMessage(context.Background(), p)
	if err == nil {
		t.Fatalf("message/send was taken: %#v", res)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("message/send: %v, want %q", err, want)
	}
}

// A message the core does not confirm is answered with an error before the SDK
// records a task: nothing is run, nothing is pushed, and the actor is free for
// the real one.
func TestABearerTheCoreRefusesIsAnsweredWithAnErrorAndNothingRuns(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		core := newTaskCore(t)
		core.status = status
		a := newActor(t, core, okRun)
		sendErr(t, a.client(t, "not-the-token"), a.message(testGoal, testWS, "not-the-token"), "unauthenticated")
		core.mu.Lock()
		if len(core.pushes) != 0 || len(a.tasks()) != 0 {
			t.Fatalf("%d: pushed %d, ran %v", status, len(core.pushes), a.tasks())
		}
		core.status = 0
		core.mu.Unlock()

		// Idle for the next: the real one is taken.
		send(t, a.client(t, testTok), a.message(testGoal, testWS, testTok))
		deadline := time.Now().Add(10 * time.Second)
		for len(a.tasks()) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := a.tasks(); len(got) != 1 {
			t.Fatalf("%d: the message after a refusal did not run: %+v", status, got)
		}
	}
}

func TestAMessageWithNoBearerIsRefusedWithoutAskingTheCore(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	sendErr(t, a.client(t, ""), a.message(testGoal, testWS, ""), "unauthenticated")
	core.mu.Lock()
	defer core.mu.Unlock()
	if len(core.confirms) != 0 || len(core.pushes) != 0 || len(a.tasks()) != 0 {
		t.Fatalf("asked %v, pushed %d, ran %v", core.confirms, len(core.pushes), a.tasks())
	}
}

// A message that names no task is refused before the core is asked.
func TestAMessageThatNamesNoTaskIsRefused(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	p := a.message(testGoal, testWS, testTok)
	p.Message.ContextID = ""
	delete(p.Message.Metadata, MetaTaskKey)
	sendErr(t, a.client(t, testTok), p, "invalid params")
	core.mu.Lock()
	defer core.mu.Unlock()
	if len(core.confirms) != 0 || len(core.pushes) != 0 {
		t.Fatalf("asked %v, pushed %d", core.confirms, len(core.pushes))
	}
}

func TestAGoalThatDiffersFromTheCoresIsRejected(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	send(t, a.client(t, testTok), a.message("delete everything in the checkout namespace", testWS, testTok))
	if state, _ := core.waitEnd(t); state != a2a.TaskStateRejected {
		t.Fatalf("ended %q", state)
	}
	if got := a.tasks(); len(got) != 0 {
		t.Fatalf("a goal the core does not have ran: %+v", got)
	}
}

func TestAMessageForAnotherWorkspaceIsRejected(t *testing.T) {
	for name, mut := range map[string]func(c *taskCore, ws *string){
		"the message names another": func(_ *taskCore, ws *string) { *ws = "ws-2" },
		"the message names none":    func(_ *taskCore, ws *string) { *ws = "" },
		"the core names another":    func(c *taskCore, _ *string) { c.workspace = "ws-2" },
	} {
		core := newTaskCore(t)
		ws := testWS
		mut(core, &ws)
		a := newActor(t, core, okRun)
		send(t, a.client(t, testTok), a.message(testGoal, ws, testTok))
		if state, _ := core.waitEnd(t); state != a2a.TaskStateRejected {
			t.Fatalf("%s: ended %q", name, state)
		}
		if got := a.tasks(); len(got) != 0 {
			t.Fatalf("%s: ran %+v", name, got)
		}
	}
}

// One task per process: a second message while the first runs, and one after it
// ended, are answered rejected, and the first task is not touched.
func TestASecondMessageIsRejected(t *testing.T) {
	core := newTaskCore(t)
	release := make(chan struct{})
	a := newActor(t, core, func(a *actor, task Task) TaskResult {
		<-release
		return okRun(a, task)
	})
	c := a.client(t, testTok)
	first := send(t, c, a.message(testGoal, testWS, testTok))
	deadline := time.Now().Add(10 * time.Second)
	for len(a.tasks()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// A second message is refused before the core is asked: the actor has its
	// task (the client sees the error's code, "not supported"; the reason is in
	// the actor's log).
	asked := core.confirmsOf(testTok)
	sendErr(t, c, a.message(testGoal, testWS, testTok), "not supported")
	if n := core.confirmsOf(testTok); n != asked {
		t.Fatalf("the core was asked again for a message the actor could not take: %d", n-asked)
	}

	close(release)
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, err := c.GetTask(context.Background(), &a2a.TaskQueryParams{ID: first.ID})
		if err == nil && got.Status.State == a2a.TaskStateCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// After it ended: still one.
	sendErr(t, c, a.message(testGoal, testWS, testTok), "not supported")
	if n := len(a.tasks()); n != 1 {
		t.Fatalf("%d tasks ran", n)
	}
}

// tasks/cancel stops the turn at its next step and ends the task canceled, with
// a bearer the core confirms for the task; one it refuses cannot cancel it.
func TestCancelStopsTheTurnAndEndsCanceled(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, func(a *actor, task Task) TaskResult {
		<-a.stop // the turn runs until it is stopped
		return TaskResult{Memory: "item-9", Line: "stopped by an operator before it finished"}
	})
	c := a.client(t, testTok)
	first := send(t, c, a.message(testGoal, testWS, testTok))
	deadline := time.Now().Add(10 * time.Second)
	for len(a.tasks()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := a.client(t, "someone-else").CancelTask(context.Background(), &a2a.TaskIDParams{ID: first.ID}); err == nil {
		t.Fatal("a bearer that is not the task's canceled it")
	}
	select {
	case <-a.stop:
		t.Fatal("the turn was stopped by a bearer that is not the task's")
	default:
	}

	// The core mints a fresh token for the cancel: the actor asks the core and
	// takes it.
	core.mu.Lock()
	core.bearers["fresh-cancel-tok"] = true
	core.mu.Unlock()
	if _, err := a.client(t, "fresh-cancel-tok").CancelTask(context.Background(), &a2a.TaskIDParams{ID: first.ID}); err != nil {
		t.Fatalf("tasks/cancel with a bearer the core confirms: %v", err)
	}
	if core.confirmsOf("fresh-cancel-tok") != 1 {
		t.Errorf("the core did not see the GET with the new bearer once: %v", core.confirms)
	}
	select {
	case <-a.stop:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn was not stopped")
	}
	state, _ := core.waitEnd(t)
	if state != a2a.TaskStateCanceled {
		t.Fatalf("ended %q", state)
	}
	got, err := c.GetTask(context.Background(), &a2a.TaskQueryParams{ID: first.ID})
	if err != nil || got.Status.State != a2a.TaskStateCanceled {
		t.Fatalf("the task: %+v %v", got, err)
	}
}

// A stop asked before the process has registered what ends its turn is not lost.
func TestAStopAskedBeforeTheTurnIsRegisteredRunsWhenItIs(t *testing.T) {
	ts, err := NewTaskServer("http://core.invalid", testWS, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.stopAsked = true
	ts.mu.Unlock()
	stopped := false
	ts.OnStop(func() { stopped = true })
	if !stopped {
		t.Fatal("the stop that came first was dropped")
	}
}

// Only the three methods the core uses are served: the push configuration of
// the task is the one in its message and cannot be replaced.
func TestOnlyTheMethodsTheCoreUsesAreServed(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	for _, method := range []string{"tasks/pushNotificationConfig/set", "tasks/pushNotificationConfig/get", "tasks/list", "message/stream", "agent/getAuthenticatedExtendedCard"} {
		body := `{"jsonrpc":"2.0","id":7,"method":"` + method + `","params":{}}`
		resp, err := http.Post(a.srv.URL+"/", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var out struct {
			ID    int
			Error *struct{ Code int }
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.ID != 7 || out.Error == nil || out.Error.Code != -32601 {
			t.Errorf("%s: %s", method, raw)
		}
	}
}

// The push URL must be the core's, and a message must carry one: it comes before
// the message is confirmed and would otherwise make the actor post anywhere. The
// task ends rejected, the core is not asked, nothing runs and nothing is posted
// to the other host.
func TestAPushURLThatIsNotTheCoresIsRejected(t *testing.T) {
	var other []string
	var omu sync.Mutex
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		omu.Lock()
		other = append(other, r.URL.Path)
		omu.Unlock()
	}))
	defer elsewhere.Close()
	for name, mut := range map[string]func(p *a2a.MessageSendParams){
		"another host": func(p *a2a.MessageSendParams) { p.Config.PushConfig.URL = elsewhere.URL + "/events" },
		"another scheme": func(p *a2a.MessageSendParams) {
			p.Config.PushConfig.URL = strings.Replace(p.Config.PushConfig.URL, "http://", "https://", 1)
		},
		// The core's host, but not this task's events: a relay to another route of
		// the core, with the message's credentials on it.
		"another task's events": func(p *a2a.MessageSendParams) {
			p.Config.PushConfig.URL = strings.Replace(p.Config.PushConfig.URL, "/"+testKey+"/", "/OTHER-KEY/", 1)
		},
		"another path of the core": func(p *a2a.MessageSendParams) {
			p.Config.PushConfig.URL = p.Config.PushConfig.URL + "/../../../../agent/events"
		},
		"no push config": func(p *a2a.MessageSendParams) { p.Config.PushConfig = nil },
		"no config":      func(p *a2a.MessageSendParams) { p.Config = nil },
	} {
		core := newTaskCore(t)
		a := newActor(t, core, okRun)
		c := a.client(t, testTok)
		p := a.message(testGoal, testWS, testTok)
		mut(p)
		sendErr(t, c, p, "invalid params")
		core.mu.Lock()
		if len(core.confirms) != 0 || len(core.pushes) != 0 || len(a.tasks()) != 0 {
			t.Errorf("%s: asked %v, pushed %d, ran %v", name, core.confirms, len(core.pushes), a.tasks())
		}
		core.mu.Unlock()
	}
	time.Sleep(100 * time.Millisecond)
	omu.Lock()
	defer omu.Unlock()
	if len(other) != 0 {
		t.Fatalf("the actor posted to another host: %v", other)
	}
}

// A push is not moved by a redirect: the core's callback answering 307 towards
// another host gets the post once, and the other host gets nothing.
func TestAPushFollowsNoRedirect(t *testing.T) {
	var other []string
	var omu sync.Mutex
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		omu.Lock()
		other = append(other, r.URL.Path)
		omu.Unlock()
	}))
	defer elsewhere.Close()
	core := newTaskCore(t)
	core.mu.Lock()
	core.redirect = elsewhere.URL + "/events"
	core.mu.Unlock()
	a := newActor(t, core, okRun)
	send(t, a.client(t, testTok), a.message(testGoal, testWS, testTok))
	deadline := time.Now().Add(10 * time.Second)
	for len(a.tasks()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		core.mu.Lock()
		n := core.redirected
		core.mu.Unlock()
		if n >= 2 { // submitted, working, ... each answered with the redirect
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	omu.Lock()
	defer omu.Unlock()
	if len(other) != 0 {
		t.Fatalf("the actor followed the redirect: %v", other)
	}
}

// confirmsOf is how many times the core was asked to confirm bearer.
func (c *taskCore) confirmsOf(bearer string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, b := range c.confirms {
		if b == bearer {
			n++
		}
	}
	return n
}

// tasks/get is for the bearer the task's message came with, or one the core
// confirms for the task (it mints a fresh token for the same task and keeps none).
func TestTasksGetNeedsTheBearerOfTheTask(t *testing.T) {
	core := newTaskCore(t)
	a := newActor(t, core, okRun)
	first := send(t, a.client(t, testTok), a.message(testGoal, testWS, testTok))
	core.waitEnd(t)
	get := func(bearer string, id a2a.TaskID) (*a2a.Task, error) {
		return a.client(t, bearer).GetTask(context.Background(), &a2a.TaskQueryParams{ID: id})
	}
	// A bearer the core refuses, none, and a task the actor has no record of.
	for name, bearer := range map[string]string{"another bearer": "someone-else", "none": ""} {
		if got, err := get(bearer, first.ID); err == nil {
			t.Errorf("%s: read the task: %+v", name, got)
		}
	}
	if core.confirmsOf("someone-else") != 1 {
		t.Errorf("the core was not asked about the other bearer exactly once: %v", core.confirms)
	}
	if got, err := get(testTok, "no-such-task"); err == nil {
		t.Errorf("a task with no record was read: %+v", got)
	}
	got, err := get(testTok, first.ID)
	if err != nil || got.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("the task's own bearer: %+v %v", got, err)
	}
	// A second bearer the core confirms: accepted, and remembered, so the next
	// call with it costs no round trip.
	core.mu.Lock()
	core.bearers["fresh-tok"] = true
	core.mu.Unlock()
	for range 2 {
		if got, err := get("fresh-tok", first.ID); err != nil || got.Status.State != a2a.TaskStateCompleted {
			t.Fatalf("a bearer the core confirms: %+v %v", got, err)
		}
	}
	if n := core.confirmsOf("fresh-tok"); n != 1 {
		t.Errorf("the core was asked %d times about a bearer it confirmed: want once", n)
	}
	// One the core answers 403 for stays refused, however often it is tried.
	core.mu.Lock()
	core.status = http.StatusForbidden
	core.mu.Unlock()
	for range 2 {
		if got, err := get("forbidden-tok", first.ID); err == nil {
			t.Fatalf("a bearer the core refuses read the task: %+v", got)
		}
	}
	if n := core.confirmsOf("forbidden-tok"); n != 2 {
		t.Errorf("a refused bearer was asked %d times: want each time", n)
	}
}

// A task actor has no link: it asks the core for the model's identity token
// with the task's own token.
func TestTaskServerIdentityTokenUsesTheTasksToken(t *testing.T) {
	var bearer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != LinkIdentityTokenPath {
			http.NotFound(w, r)
			return
		}
		bearer = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"token":"signed-for-the-task"}`))
	}))
	defer srv.Close()
	ts, err := NewTaskServer(srv.URL, "demo", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.IdentityToken(context.Background(), "", ""); err == nil {
		t.Fatal("an identity token was asked for with no task token")
	}
	tok, err := ts.IdentityToken(context.Background(), "task-token", "")
	if err != nil || tok != "signed-for-the-task" || bearer != "Bearer task-token" {
		t.Fatalf("token %q, bearer %q, err %v", tok, bearer, err)
	}
}
