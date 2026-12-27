// Package tools is the spot's tool surface. The model gets the tools of the
// core's MCP server, of ego when it is configured and of each connector, named
// <server>__<tool>, plus the ones the spot provides itself (schedule_next,
// finish and start_task). The spot has no shell, no
// filesystem tools and no cluster access of its own: a cluster is reached only
// through a connector.
package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/triageagent-dev/spot/internal/gatewaytools"
	"github.com/triageagent-dev/spot/internal/llm"
	"github.com/triageagent-dev/spot/internal/mcptools"
)

// Server is one MCP server the spot takes tools from.
type Server struct {
	// Name is the prefix of its tools in the model's tool list.
	Name string
	URL  string
	// TokenFile holds a bearer token, read on every request; empty = none (a
	// connector holds its own credentials).
	TokenFile string
	// Token gives the bearer token in place of TokenFile: the identity token
	// the core signs for this spot, for a gateway that decides by it.
	Token func(context.Context) (string, error)
	// Allow is the exact tool names the model may call. Deny names are
	// refused even when allowed. AllowAll offers every tool the server has
	// except the denied ones.
	Allow    []string
	Deny     []string
	AllowAll bool
}

// Options configure a Registry.
type Options struct {
	// NotesOnly offers the model one tool, the core's search_memory: nothing
	// from a connector or ego, no other core tool, no schedule_next or finish.
	NotesOnly bool
	// RequestHop gives the hop count of the request with that id in the bus, when
	// the supervisor read it. A reply carries that hop plus one; the model does not
	// set it.
	RequestHop func(id string) (int, bool)
	// ReadBus is given the result of every read of the bus the model makes, so
	// the supervisor's book of requests and replies holds what the model read
	// too. Nil = nothing is noted.
	ReadBus func(text string)
	// ReplyCheck is asked before a reply in the bus goes, with the id of the
	// message it answers; it returns the refusal the model reads, or "" when the
	// reply may go. The supervisor refuses a second answer to a request while a
	// newer request of Tria's is open. Nil = every reply goes.
	ReplyCheck func(replyTo string) string
	// RoomSince gives, for a room, the timestamp (ms) of the newest message the
	// last finished turn could see; read_workspace_room is then asked only for
	// what is newer, unless the model names its own since_ts. Nil or 0 = no
	// narrowing.
	RoomSince func(room string) int64
	// Core is the core's MCP server. Without it a turn cannot run.
	Core Server
	// Reauth says hello to the core again and takes a new access token into the
	// core's token file. When the core refuses the token on connect (an actor
	// resumed from a suspend holds one the core has since revoked), the registry
	// calls it once and connects again. Nil = no second try.
	Reauth func(ctx context.Context) error
	// Others are ego and the connectors. One that cannot be reached is left
	// out of the turn.
	Others []Server
	// Gateway is the MCP gateway of the connected services, its URL empty for
	// none. Its tools are not listed to the model: it is given one function that
	// finds a tool and one that calls it (package gatewaytools).
	Gateway Server
	// CallTimeout bounds one tool call; zero = 60 seconds.
	CallTimeout time.Duration
	// ResultMax caps one result in bytes; zero = 12288.
	ResultMax int
	// SpotName is the spot's name. Every memory item the spot writes to the
	// core carries the tag spot:<name>, whether or not the model added it, so
	// the spot finds its own items again. Empty = no tag is added.
	SpotName string
	// RecallFirst holds back every tool but RecallTools (and ego's) in a turn
	// until the model has searched its notes with search_memory, so it never
	// acts on a subject before it has looked for what it was told about it.
	// It does nothing when the core does not offer search_memory.
	RecallFirst bool
	// PostGate holds back the tools that post (PostTools) until the model has
	// read what the core holds about its subject (ContextTools, or a successful
	// search_memory) and written a note about it (NoteTools) in the turn, so it
	// posts knowing what the
	// workspace already has and what it said before. A step is skipped when
	// the core does not offer a tool that could satisfy it.
	PostGate bool
	// FenceResults wraps what a core or connector tool returns in a tag that
	// carries a random id, so text from outside (a log line, an issue comment, a
	// chat message) is marked as data and cannot close the tag to pass for the
	// supervisor's own words. The ego tools and the built-ins are not wrapped.
	FenceResults bool
	// Tasks offers start_task: work that runs on its own beside the turn.
	Tasks bool
	// TasksViaCore says a task runs as an actor the core makes (a substrate
	// spot), and leaves its result in memory and in the bus, not in the digest.
	TasksViaCore bool
	// TasksOffered, for a spot whose tasks run as actors the core makes
	// (TasksViaCore), says whether the core can make one now (its hello said so).
	// It is asked each time the tool list is built, so start_task is not offered
	// to a core that has no template for it. Nil means no.
	TasksOffered func() bool
	// Tenant is the spot's own workspace, the one its access token was made for.
	// Whatever workspace the model names in a call to the core, under whatever
	// spelling of the key, the call goes with this one; the core checks it
	// against the token as well.
	Tenant string
	Logger *slog.Logger
}

// Defaults.
const (
	DefaultCallTimeout = 60 * time.Second
	DefaultResultMax   = 12288
	// connectTimeout bounds the connection and listing of one server at the
	// start of a turn, so a slow connector cannot eat the turn.
	connectTimeout = 20 * time.Second
)

// ErrCoreDown means the core's MCP server could not be connected or listed.
var ErrCoreDown = errors.New("the core MCP server is not reachable")

// ScheduleRequest is what the model asked schedule_next for.
type ScheduleRequest struct {
	After string
	Why   string
}

// TaskRequest is a task the model asked start_task for: work for a turn of its
// own, which starts with an empty conversation and only the goal.
type TaskRequest struct {
	Title string
	Goal  string
}

// MaxTasksPerTurn is how many tasks one turn may start.
const MaxTasksPerTurn = 3

type route struct {
	server string
	tool   string
}

type session struct {
	conn *mcptools.Conn
}

// Registry holds the connections of one turn and the state of the built-in
// tools. Begin starts a turn and End closes its connections; List and Call are
// used between them, by one turn at a time.
type Registry struct {
	o   Options
	log *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session
	routes   map[string]route
	services *gatewaytools.Run // the turn's use of the gateway, nil for none
	down     []string
	next     *ScheduleRequest
	tasks    []TaskRequest
	summary  string
	finished bool
	recalled bool           // a search_memory succeeded in this turn
	notes    bool           // the supervisor read the standing notes for this turn (see NotesRead)
	limited  bool           // List offers only HoldTools and the built-ins (see Limit)
	task     bool           // the turn is a task's (see Task)
	wake     string         // why the turn was woken: tick, edge, human... (see Wake)
	read     bool           // a ContextTools call succeeded in this turn
	noted    bool           // a NoteTools call succeeded in this turn
	hops     map[string]int // the hop of each message of the bus this turn read
}

// New returns a Registry.
func New(o Options) *Registry {
	if o.CallTimeout <= 0 {
		o.CallTimeout = DefaultCallTimeout
	}
	if o.ResultMax <= 0 {
		o.ResultMax = DefaultResultMax
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Registry{o: o, log: log}
}

// Limit narrows the next List to HoldTools and the built-ins, and drops every
// other server (the connectors and ego). The agent sets it before each turn.
func (r *Registry) Limit(on bool) {
	r.mu.Lock()
	r.limited = on
	r.mu.Unlock()
}

// Tasks are the tasks the model asked start_task for in this turn. The
// supervisor starts them when the turn ends.
func (r *Registry) Tasks() []TaskRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]TaskRequest(nil), r.tasks...)
}

// Task marks the next turn as a task's: schedule_next and start_task answer that
// a task cannot use them, and the tool list stays what it is for every other turn
// (the cached prefix). The agent sets it before each turn.
func (r *Registry) Task(on bool) {
	r.mu.Lock()
	r.task = on
	r.mu.Unlock()
}

// Begin starts a turn: what the built-in tools recorded in the last one is
// forgotten and any connection left open is closed.
// Wake says why the turn was woken. A tick that has nothing to look at
// leaves no note (see idleNoteRefusal).
func (r *Registry) Wake(reason string) {
	r.mu.Lock()
	r.wake = reason
	r.mu.Unlock()
}

func (r *Registry) Begin() {
	r.End()
	r.mu.Lock()
	r.next, r.tasks, r.summary, r.finished, r.recalled, r.notes, r.read, r.noted = nil, nil, "", false, false, false, false, false
	r.hops = nil
	r.mu.Unlock()
}

// NotesRead records that the supervisor read the standing notes for this turn
// and showed them to the model. The core's tools then need no search of their
// own first; a connector's still do: the standing notes are the spot's, not the
// subject's, and a connector can change the cluster. The gate for a post still
// wants the memory read and a note.
func (r *Registry) NotesRead() {
	r.mu.Lock()
	r.notes = true
	r.mu.Unlock()
}

// End closes the turn's connections. What the built-ins recorded stays
// readable until the next Begin.
func (r *Registry) End() {
	r.mu.Lock()
	ss, services := r.sessions, r.services
	r.sessions, r.routes, r.services = nil, nil, nil
	r.mu.Unlock()
	if services != nil {
		services.Close()
	}
	for _, s := range ss {
		s.conn.Close()
	}
}

// Schedule is the last valid schedule_next call of the turn, or nil.
func (r *Registry) Schedule() *ScheduleRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next == nil {
		return nil
	}
	n := *r.next
	return &n
}

// Finished reports whether the model called finish, and with what summary.
func (r *Registry) Finished() (summary string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.summary, r.finished
}

// Down is the connectors (and ego) that could not be reached when the tools
// were last listed.
func (r *Registry) Down() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.down...)
}

var toolNameOK = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type listed struct {
	srv   Server
	conn  *mcptools.Conn
	tools []mcptools.Tool
	err   error
}

// List connects to the servers and returns the tools the model may call, each
// named <server>__<tool>, sorted by name, with the server's input schema
// unchanged, and the built-ins. If the core cannot be connected or listed it
// returns an error wrapping ErrCoreDown. A connector that cannot is logged and
// left out; Down names it.
func (r *Registry) List(ctx context.Context) ([]llm.ToolDef, error) {
	r.End()
	servers := append([]Server{r.o.Core}, r.o.Others...)
	r.mu.Lock()
	limited := r.limited
	r.mu.Unlock()
	if r.o.NotesOnly || limited {
		servers = servers[:1]
	}
	out := make([]listed, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			l := listed{srv: s}
			l.conn, l.err = connect(cctx, s, r.o.CallTimeout+5*time.Second)
			if i == 0 && l.err != nil && r.o.Reauth != nil && mcptools.Unauthorized(l.err) {
				// The core said "authorization required": the token is one it no
				// longer takes. Say hello again and connect once more.
				r.log.Warn("the core refused the access token; saying hello again", "err", l.err)
				if err := r.o.Reauth(cctx); err != nil {
					r.log.Warn("hello again failed", "err", err)
				} else {
					l.conn, l.err = connect(cctx, s, r.o.CallTimeout+5*time.Second)
				}
			}
			if l.err == nil {
				if l.tools, l.err = l.conn.Tools(cctx); l.err != nil {
					l.conn.Close()
					l.conn = nil
				}
			}
			out[i] = l
		}()
	}
	wg.Wait()

	if out[0].err != nil {
		for _, l := range out[1:] {
			if l.conn != nil {
				l.conn.Close()
			}
		}
		return nil, fmt.Errorf("%w: %v", ErrCoreDown, out[0].err)
	}
	sessions := map[string]*session{}
	routes := map[string]route{}
	var defs []llm.ToolDef
	var down []string
	for _, l := range out {
		if l.err != nil {
			r.log.Warn("tool server left out of this turn", "server", l.srv.Name, "err", l.err)
			down = append(down, l.srv.Name)
			continue
		}
		sessions[l.srv.Name] = &session{conn: l.conn}
		for _, t := range l.tools {
			if r.o.NotesOnly && t.Name != searchMemory {
				continue
			}
			if limited && !inList(HoldTools, t.Name) {
				continue
			}
			if !allowed(l.srv, t.Name) {
				continue
			}
			name := l.srv.Name + Sep + t.Name
			if !toolNameOK.MatchString(name) {
				r.log.Warn("tool skipped: its name is not one the model API takes", "server", l.srv.Name, "tool", t.Name)
				continue
			}
			routes[name] = route{server: l.srv.Name, tool: t.Name}
			defs = append(defs, llm.ToolDef{Name: name, Description: t.Description, InputSchema: t.InputSchema})
		}
	}
	var services *gatewaytools.Run
	if r.o.Gateway.URL != "" && !r.o.NotesOnly && !limited {
		services = gatewaytools.New(gatewaytools.Options{URL: r.o.Gateway.URL, Bearer: bearer(r.o.Gateway), CallFor: r.o.CallTimeout, ResultMax: r.o.ResultMax, Log: r.log})
		for _, f := range gatewaytools.Functions() {
			name := r.o.Gateway.Name + Sep + f.Name
			routes[name] = route{server: r.o.Gateway.Name, tool: f.Name}
			defs = append(defs, llm.ToolDef{Name: name, Description: f.Description, InputSchema: f.Schema})
		}
	}
	if !r.o.NotesOnly {
		defs = append(defs, builtinDefs(r.tasksOn() && !limited, r.o.TasksViaCore)...)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	sort.Strings(down)

	r.mu.Lock()
	r.sessions, r.routes, r.down, r.services = sessions, routes, down, services
	r.mu.Unlock()
	return defs, nil
}

// connect opens a session with a server, with the bearer token it is given.
func connect(ctx context.Context, s Server, httpTimeout time.Duration) (*mcptools.Conn, error) {
	if s.Token == nil {
		return mcptools.Connect(ctx, s.URL, s.TokenFile, httpTimeout)
	}
	// Asked for once here, so a refusal of the token is the error the log
	// names, not the server's refusal of a request that carried none.
	if _, err := s.Token(ctx); err != nil {
		return nil, fmt.Errorf("the token for %s: %w", s.Name, err)
	}
	return mcptools.ConnectBearer(ctx, s.URL, bearer(s), httpTimeout)
}

// bearer gives the server's token for each request, "" when there is none now.
func bearer(s Server) func(context.Context) string {
	if s.Token == nil {
		return nil
	}
	return func(ctx context.Context) string {
		tok, err := s.Token(ctx)
		if err != nil {
			return ""
		}
		return tok
	}
}

// allowed applies the server's lists to an unprefixed tool name.
func allowed(s Server, tool string) bool {
	for _, d := range s.Deny {
		if d == tool {
			return false
		}
	}
	if s.AllowAll {
		return true
	}
	for _, a := range s.Allow {
		if a == tool {
			return true
		}
	}
	return false
}

// Call runs the tool the model named. It never fails the turn: an unknown
// tool, a tool error, a transport error and a timeout all come back as an
// error result the model can read.
func (r *Registry) Call(ctx context.Context, name string, input json.RawMessage) (content string, isError bool) {
	name = r.canonicalName(name)
	if r.o.NotesOnly && IsBuiltin(name) {
		return fmt.Sprintf("unknown tool %q: it was not in your tool list", name), true
	}
	r.mu.Lock()
	task := r.task
	r.mu.Unlock()
	if task && (name == ScheduleNext || name == StartTask) {
		return "a task cannot schedule wakes or start tasks: do the goal, post what it asks for, and finish with a one-line result.", true
	}
	switch name {
	case ScheduleNext:
		return r.scheduleNext(input)
	case Finish:
		return r.finish(input)
	case StartTask:
		if !r.tasksOn() {
			return fmt.Sprintf("unknown tool %q: it was not in your tool list", name), true
		}
		return r.startTask(input)
	}
	r.mu.Lock()
	rt, ok := r.routes[name]
	s, services := r.sessions[rt.server], r.services
	viaGateway := ok && services != nil && rt.server == r.o.Gateway.Name
	past, _ := ctx.Value(pastCapKey{}).(bool)
	past = past && rt.server == CoreServer && rt.tool == sayInWorkspace
	held := ok && !past && r.heldForRecall(rt)
	gate := ""
	if ok && !held && !past {
		gate = r.heldForPost(rt)
	}
	r.mu.Unlock()
	if !ok || s == nil && !viaGateway {
		return fmt.Sprintf("unknown tool %q: it was not in your tool list", name), true
	}
	if held {
		return recallFirstText, true
	}
	if gate != "" {
		return gate, true
	}
	if viaGateway {
		return services.Do(ctx, rt.tool, input)
	}
	args := input
	if len(strings.TrimSpace(string(args))) == 0 {
		args = json.RawMessage(`{}`)
	}
	if rt.server == CoreServer {
		var refusal string
		if args, refusal = busArgs(rt.tool, args, r.o.Tenant); refusal != "" {
			return refusal, true
		}
	}
	if rt.server == CoreServer && rt.tool == sayInWorkspace {
		if refusal := r.quickLineRefusal(args); refusal != "" {
			return refusal, true
		}
		if refusal := r.replyRefusal(args); refusal != "" {
			return refusal, true
		}
		var refusal string
		if args, refusal = r.withHop(args); refusal != "" {
			return refusal, true
		}
	}
	if rt.server == CoreServer && rt.tool == upsertMemoryItem {
		if refusal := r.idleNoteRefusal(args); refusal != "" {
			return refusal, true
		}
	}
	if rt.server == CoreServer && rt.tool == upsertMemoryItem && r.o.SpotName != "" {
		args = withSpotTag(args, SpotTagPrefix+r.o.SpotName)
	}
	if rt.server == CoreServer && rt.tool == readWorkspaceRoom && r.o.RoomSince != nil {
		args = withRoomSince(args, r.o.RoomSince)
	}
	cctx, cancel := context.WithTimeout(ctx, r.o.CallTimeout)
	defer cancel()
	res, err := s.conn.Call(cctx, rt.tool, args)
	switch {
	case err == nil:
		if rt.server == CoreServer && !res.IsError {
			r.mu.Lock()
			switch {
			case rt.tool == searchMemory:
				// The search of the spot's own notes is also the read the post
				// gate wants: what the core holds about the subject, found by
				// its words.
				r.recalled, r.read = true, true
			case inList(ContextTools, rt.tool):
				r.read = true
			case inList(NoteTools, rt.tool):
				r.noted = true
			}
			r.mu.Unlock()
		}
		if rt.server == CoreServer && rt.tool == readWorkspaceRoom && !res.IsError {
			r.noteHops(res.Text)
			if r.o.ReadBus != nil {
				r.o.ReadBus(res.Text)
			}
		}
		return r.fence(rt, r.cut(res.Text)), res.IsError
	case ctx.Err() != nil:
		return "the call was cancelled", true
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("the call timed out after %s", r.o.CallTimeout), true
	default:
		return r.cut("the call failed: " + err.Error()), true
	}
}

// fence wraps the text of a core or connector result in a data tag with a
// random id, when Options.FenceResults is set. The id changes with every call
// and the model cannot know it before the result is written, so nothing inside
// the text can close the tag.
func (r *Registry) fence(rt route, text string) string {
	if !r.o.FenceResults || rt.server == EgoServer {
		return text
	}
	id := rand.Text()
	return fmt.Sprintf("<data id=%s from=%s%s%s>\n%s\n</data id=%s>", id, rt.server, Sep, rt.tool, text, id)
}

// recallFirstText is the result of a call held back until the notes are searched.
const recallFirstText = "not run: search your notes first. Call search_memory with `spot-note` and the subject " +
	"you are about to work on (and with what a person told you about it), read what comes back, " +
	"then call this again. A note from a person (skip, never, stop, always) is a rule. " +
	"The order is: search_memory, then upsert_memory_item (your note), then the post."

// heldForRecall reports whether a call to rt waits for a search_memory. The
// caller holds r.mu.
func (r *Registry) heldForRecall(rt route) bool {
	if !r.o.RecallFirst || r.recalled {
		return false
	}
	if _, ok := r.routes[CoreServer+Sep+searchMemory]; !ok {
		return false
	}
	if rt.server == EgoServer {
		return false
	}
	if rt.server == CoreServer {
		if r.notes {
			return false
		}
		for _, n := range RecallTools {
			if rt.tool == n {
				return false
			}
		}
	}
	return true
}

const (
	readFirstText = "not run: read what the core holds first. Call get_memory_context (or get_memory_items) for the " +
		"service or subject you are about to post about, see what the workspace already has and what you said before, " +
		"then call this again."
	noteFirstText = "not run: write your note first. Call upsert_memory_item (or supersede_memory_item) with one small " +
		"note about what you are about to say, tagged spot-note, so the next wake knows you said it; search first, " +
		"and if you hold one on this subject pass its id with the whole text. Then call this again."
)

// Held reports whether result is a gate holding a call back (the notes were
// not searched, the core's memory not read, or no note written): the call did
// not run, and the model is to do that and call again.
func Held(result string) bool {
	for _, t := range []string{"not run: search your notes first", "not run: read what the core holds first", "not run: write your note first"} {
		if strings.HasPrefix(result, t) {
			return true
		}
	}
	return false
}

// heldForPost returns the refusal text of a call to rt that waits for a memory
// read or a note, or "" when it may run. The caller holds r.mu.
func (r *Registry) heldForPost(rt route) string {
	if !r.o.PostGate || rt.server != CoreServer || !inList(PostTools, rt.tool) {
		return ""
	}
	if !r.read && r.offers(ContextTools) {
		return readFirstText
	}
	if !r.noted && r.offers(NoteTools) {
		return noteFirstText
	}
	return ""
}

// offers reports whether the core offers any of the tools. The caller holds
// r.mu.
func (r *Registry) offers(list []string) bool {
	for _, n := range list {
		if _, ok := r.routes[CoreServer+Sep+n]; ok {
			return true
		}
	}
	return false
}

func inList(list []string, name string) bool {
	for _, n := range list {
		if n == name {
			return true
		}
	}
	return false
}

type pastCapKey struct{}

// PastCap marks the context of the answer a turn may still send once a cap of
// the turn is spent. The gates that wait for a read or a note let that answer
// through, since the calls that would open them are refused by then. The check
// of what it replies to still applies.
func PastCap(ctx context.Context) context.Context {
	return context.WithValue(ctx, pastCapKey{}, true)
}

// IsAnswer reports whether a call answers a request in the spot's bus:
// say_in_workspace with the id it replies to, with or without a prefix the
// model added.
func IsAnswer(name string, input json.RawMessage) bool {
	if i := strings.LastIndexAny(name, ":."); i >= 0 && i < len(name)-1 {
		name = name[i+1:]
	}
	if name != sayInWorkspace && name != CoreServer+Sep+sayInWorkspace {
		return false
	}
	var m struct {
		ReplyTo string `json:"reply_to"`
	}
	return json.Unmarshal(input, &m) == nil && m.ReplyTo != ""
}

// IsFinish reports whether name is the spot's finish tool, with or without a
// prefix the model added.
func IsFinish(name string) bool {
	if i := strings.LastIndexAny(name, ":."); i >= 0 && i < len(name)-1 {
		name = name[i+1:]
	}
	return name == Finish
}

// IsBuiltin reports whether name is one of the spot's own tools, schedule_next,
// finish or start_task, written with or without a prefix the model added.
func IsBuiltin(name string) bool {
	if i := strings.LastIndexAny(name, ":."); i >= 0 && i < len(name)-1 {
		name = name[i+1:]
	}
	return isBuiltinName(name)
}

// IsStartTask reports whether name is the start_task tool, with or without a
// prefix the model added.
func IsStartTask(name string) bool {
	if i := strings.LastIndexAny(name, ":."); i >= 0 && i < len(name)-1 {
		name = name[i+1:]
	}
	return name == StartTask
}

func isBuiltinName(name string) bool {
	return name == ScheduleNext || name == Finish || name == StartTask
}

// canonicalName maps a tool name the model wrote to the one it was offered.
// Some models put their own prefix before the name (Gemini writes
// "default_api:core__list_open_issues", others "functions.finish"). A name that
// is offered is used as it is; otherwise what follows the last ':' or '.' is
// used when that is an offered name. A bare name that exactly one server offers
// (the instruction names tools without the server prefix) is that tool. Nothing
// else is guessed: a name that is not offered after this stays unknown.
func (r *Registry) canonicalName(name string) string {
	if isBuiltinName(name) {
		return name
	}
	r.mu.Lock()
	_, ok := r.routes[name]
	r.mu.Unlock()
	if ok {
		return name
	}
	// A server prefix on a built-in ("core__schedule_next"): the model took the
	// built-in for a server's tool. There is no such tool, and the turn must not
	// end without the schedule it asked for.
	if j := strings.Index(name, "__"); j > 0 {
		if bare := name[j+2:]; isBuiltinName(bare) {
			return bare
		}
	}
	i := strings.LastIndexAny(name, ":.")
	if i < 0 || i == len(name)-1 {
		return r.onlyOffered(name)
	}
	bare := name[i+1:]
	if isBuiltinName(bare) {
		return bare
	}
	r.mu.Lock()
	_, ok = r.routes[bare]
	r.mu.Unlock()
	if ok {
		return bare
	}
	return r.onlyOffered(name)
}

// onlyOffered maps a bare tool name ("say_in_workspace", as the instruction
// writes it) to the one offered tool of that name ("core__say_in_workspace"),
// when exactly one server offers it. Two servers with the same tool name stay
// ambiguous and unknown. The lists were applied when the routes were built, so
// this offers nothing the model was not given.
func (r *Registry) onlyOffered(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	found := ""
	for full, rt := range r.routes {
		if rt.tool != name {
			continue
		}
		if found != "" {
			return name
		}
		found = full
	}
	if found == "" {
		return name
	}
	return found
}

const readWorkspaceRoom = "read_workspace_room"

// BusRoom is the one room the spot reads and speaks in (ADR-109): the bus it
// shares with Tria. The core finds it from the spot's token.
const BusRoom = "bus"

// busTools are the core's workspace tools that take a room.
var busTools = []string{"say_in_workspace", readWorkspaceRoom, "read_workspace_file", "set_workspace_typing"}

const sayInWorkspace = "say_in_workspace"

// MaxHop is how deep an exchange between machines may go: the core refuses a
// message past it, so a reply to a request that is already this deep is not sent.
const MaxHop = 3

// withHop sets the hop of a message in the bus. The model never does: a reply
// carries the hop of the request it answers plus one (2 when the spot did not
// read the request), a message that answers nothing starts at 1, and a reply to
// a request already MaxHop deep is refused, because the exchange is over.
func (r *Registry) withHop(args json.RawMessage) (json.RawMessage, string) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return args, ""
	}
	hop := 1
	var to string
	if raw, ok := m["reply_to"]; ok {
		_ = json.Unmarshal(raw, &to)
	}
	if to != "" {
		req, known := r.requestHop(to)
		if !known {
			req = 1
		}
		if req >= MaxHop {
			return args, "not sent: the request you answer is already three messages deep between machines, so the exchange is over. Say nothing more in the bus; Tria has what you wrote before."
		}
		hop = req + 1
	}
	m["hop"], _ = json.Marshal(hop)
	out, err := json.Marshal(m)
	if err != nil {
		return args, ""
	}
	return out, ""
}

// quickLineRefusal is the refusal of a reply to a request from a turn that has
// started a task on a deployment spot: the task posts the answer, and a quick
// line from the turn would reach Tria, and through her the person, before it and
// apart from it, so the person would be answered twice. A substrate spot is
// handled by the core, which sees its task actors. A message that answers
// nothing is not held.
func (r *Registry) quickLineRefusal(args json.RawMessage) string {
	if r.o.TasksViaCore {
		return ""
	}
	var m struct {
		ReplyTo string `json:"reply_to"`
	}
	if json.Unmarshal(args, &m) != nil || m.ReplyTo == "" {
		return ""
	}
	r.mu.Lock()
	started := len(r.tasks)
	r.mu.Unlock()
	if started == 0 {
		return ""
	}
	return "not sent: you started a task in this turn, and the task posts the answer. A line from you now would reach the person apart from it and answer them twice. Say nothing in the bus and finish; the goal of the task must say to post the result with reply_to the request id."
}

var (
	tickTitle   = regexp.MustCompile(`(?i)\btick\b`)
	clockTime   = regexp.MustCompile(`\b\d{1,2}:\d{2}\s?Z?\b`)
	nothingNews = regexp.MustCompile(`(?i)\b(bus (is )?empty|nothing (new|changed|to (report|post|do))|no (new|change|changes|requests?)|unchanged|all quiet|still the same)\b`)
)

// idleNoteRefusal keeps a quiet tick from writing a note. On a tick wake, a
// note titled as a tick's log, or one with a time in its title that says only
// that nothing is new, is refused: the standing note that is still true says
// it already, and a new cell for each tick fills the memory the spot reads at
// every wake. A note that holds a finding, a rule or a request is not touched.
func (r *Registry) idleNoteRefusal(args json.RawMessage) string {
	r.mu.Lock()
	wake := r.wake
	r.mu.Unlock()
	if wake != "tick" {
		return ""
	}
	var m struct {
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	if tickTitle.MatchString(m.Title) || (clockTime.MatchString(m.Title) && nothingNews.MatchString(m.Title+" "+m.Content)) {
		return "not written: this tick found nothing new, and a log of it is not a note. A status that is still the same is not a new note. " +
			"Do not write one; call schedule_next and finish with a one-line summary."
	}
	return ""
}

// replyRefusal is the supervisor's word on a reply in the bus (ReplyCheck): a
// second answer to a request already answered, while a newer request of Tria's
// waits, is refused with the open request named. A message that answers
// nothing is not asked about.
func (r *Registry) replyRefusal(args json.RawMessage) string {
	if r.o.ReplyCheck == nil {
		return ""
	}
	var m struct {
		ReplyTo string `json:"reply_to"`
	}
	if json.Unmarshal(args, &m) != nil || m.ReplyTo == "" {
		return ""
	}
	return r.o.ReplyCheck(m.ReplyTo)
}

// requestHop is the hop of a request: from what this registry read in the turn,
// else from what the supervisor read.
func (r *Registry) requestHop(id string) (int, bool) {
	r.mu.Lock()
	h, ok := r.hops[id]
	r.mu.Unlock()
	if ok {
		return h, true
	}
	if r.o.RequestHop != nil {
		return r.o.RequestHop(id)
	}
	return 0, false
}

// noteHops keeps the hop of each message a read of the bus returned, so a reply
// to a request the model read for itself is counted too. A reply it cannot read
// is left alone.
func (r *Registry) noteHops(text string) {
	var out struct {
		Messages []struct {
			ID  string  `json:"id"`
			Hop float64 `json:"hop"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &out) != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hops == nil {
		r.hops = map[string]int{}
	}
	for _, m := range out.Messages {
		if m.ID != "" && len(r.hops) < 200 {
			r.hops[m.ID] = int(m.Hop)
		}
	}
}

// busArgs keeps a call to the core inside the spot's own workspace and bus. A
// workspace tool goes to the room "bus" and to no other, with no spot named
// (the core takes the bus of the token's spot); a call that names a workspace,
// under any spelling of the key, goes with the spot's own (tenant), whatever
// the model named. The second result is the refusal the model reads, empty
// when the call may go.
func busArgs(tool string, args json.RawMessage, tenant string) (json.RawMessage, string) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return args, "" // the core refuses what it cannot read
	}
	changed := false
	if tenant != "" {
		var cur string
		for k, raw := range m {
			if !strings.EqualFold(k, "tenant") {
				continue
			}
			var v string
			if json.Unmarshal(raw, &v) != nil || v != "" {
				cur = "named"
			}
			if k != "tenant" {
				delete(m, k) // one key, the core's spelling
				changed = true
			}
		}
		if raw, ok := m["tenant"]; ok {
			_ = json.Unmarshal(raw, &cur)
		}
		if cur != tenant && (cur != "" || inList(busTools, tool) || tool == upsertMemoryItem) {
			m["tenant"], _ = json.Marshal(tenant)
			changed = true
		}
	}
	if inList(busTools, tool) {
		if raw, ok := m["room"]; ok {
			var v string
			if json.Unmarshal(raw, &v) != nil || (v != "" && v != BusRoom) {
				return args, `you read and speak in one room, your bus with Tria: pass room "bus" (or leave room out). Tria tells the people.`
			}
		}
		delete(m, "spot") // the bus is the one of the token's spot
		m["room"], _ = json.Marshal(BusRoom)
		changed = true
	}
	if !changed {
		return args, ""
	}
	out, err := json.Marshal(m)
	if err != nil {
		return args, ""
	}
	return out, ""
}

// roomReadLimit is how many messages one read of a room returns when the model
// names no limit and the spot narrowed the read.
const roomReadLimit = 10

// withRoomSince asks for only the messages newer than the last finished turn
// could see, and for at most roomReadLimit of them, unless the model passed its
// own since_ts or limit. Arguments it cannot read are returned as they are.
func withRoomSince(args json.RawMessage, since func(room string) int64) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return args
	}
	if _, ok := m["since_ts"]; ok {
		return args
	}
	room := BusRoom
	if raw, ok := m["room"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil && v != "" {
			room = v
		}
	}
	ts := since(room)
	if ts <= 0 {
		return args
	}
	m["since_ts"], _ = json.Marshal(ts)
	if _, ok := m["limit"]; !ok {
		m["limit"], _ = json.Marshal(roomReadLimit)
	}
	out, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return out
}

// withSpotTag adds tag to the comma-separated tags of a memory item the model
// wants written. Arguments it cannot read are returned as they are: the core
// answers them, and the model reads the answer.
func withSpotTag(args json.RawMessage, tag string) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return args
	}
	var tags string
	if raw, ok := m["tags"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &tags); err != nil {
			return args
		}
	}
	for _, t := range strings.Split(tags, ",") {
		if strings.TrimSpace(t) == tag {
			return args
		}
	}
	if strings.TrimSpace(tags) != "" {
		tags = strings.TrimRight(strings.TrimSpace(tags), ",") + "," + tag
	} else {
		tags = tag
	}
	m["tags"], _ = json.Marshal(tags)
	out, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return out
}

// cut caps a result at ResultMax bytes, at a character boundary, and says how
// much was dropped.
func (r *Registry) cut(s string) string {
	if len(s) <= r.o.ResultMax {
		return s
	}
	n := r.o.ResultMax
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return fmt.Sprintf("%s\n[result truncated: %d bytes dropped; ask for less next time: a name, a namespace, a limit]", s[:n], len(s)-n)
}

// tasksOn says start_task is offered: tasks are on, and where they run as
// actors of the core, the core says it makes them.
func (r *Registry) tasksOn() bool {
	if !r.o.Tasks {
		return false
	}
	return !r.o.TasksViaCore || (r.o.TasksOffered != nil && r.o.TasksOffered())
}

func builtinDefs(tasks, viaCore bool) []llm.ToolDef {
	defs := []llm.ToolDef{
		{
			Name: ScheduleNext,
			Description: "Say when you want to be woken next. Call it once, as the last thing you do in a turn. " +
				"The supervisor keeps the time between its minimum and maximum wake. Without a call you are woken at the minimum.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"after":{"type":"string","description":"A Go duration such as 90s, 15m or 2h."},` +
				`"why":{"type":"string","description":"A short reason, for yourself: you are told it when you wake."}},` +
				`"required":["after","why"],"additionalProperties":false}`),
		},
		{
			Name: Finish,
			Description: "End this turn. Optional: ending your answer without a tool call ends it too. " +
				"The summary is one line that the status file shows.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"summary":{"type":"string","description":"One line: what this turn did."}},` +
				`"required":["summary"],"additionalProperties":false}`),
		},
	}
	if tasks {
		where := "It has your tools and limits, cannot schedule wakes or start tasks, and posts to the bus itself when the goal asks it to. " +
			"Its one-line result comes back to you in your digest. "
		if viaCore {
			where = "It has your tools and limits and cannot schedule wakes or start tasks. Its result is written to the workspace's memory and Tria reads it in the bus; it does not come back to you, so do not wait for it. "
		}
		defs = append(defs, llm.ToolDef{
			Name: StartTask,
			Description: "Start a task: a turn of its own that runs now, beside you and beside other tasks, and carries on after you finish. " +
				"Use it for work that takes long or must not hold up answering a request, and to do several things at once. " +
				"The task starts with an empty conversation and knows nothing of this one, so the goal must say what to check or do, where, and what to report. " +
				where + postsWhere(viaCore) + "At most 3 per turn; do not start one for what you can do in a few calls.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"title":{"type":"string","description":"A few words that name the task."},` +
				`"goal":{"type":"string","description":"The complete instruction for the task, with everything it needs to know."}},` +
				`"required":["title","goal"],"additionalProperties":false}`),
		})
	}
	return defs
}

// postsWhere says who answers the request a task was started for. On a
// deployment the task does, with reply_to the request id its goal names, and the
// turn that started it posts no reply of its own: Tria would tell the person
// twice. On a substrate spot the core posts the result.
func postsWhere(viaCore bool) string {
	if viaCore {
		return ""
	}
	return "If you start it for a request, put the request id in the goal and tell the task to post its result in the bus with reply_to that id; start the task before you post anything, and do not answer the request yourself, because the person would hear two answers. "
}

// maxText bounds the free text a built-in keeps.
const maxText = 400

// maxTitle and maxGoal bound a task's words; the goal is the whole instruction
// of a turn, so it may be long.
const (
	maxTitle = 80
	maxGoal  = 4000
)

func (r *Registry) scheduleNext(input json.RawMessage) (string, bool) {
	var in struct {
		After string `json:"after"`
		Why   string `json:"why"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "schedule_next needs a JSON object with after and why: " + err.Error(), true
	}
	d, err := time.ParseDuration(strings.TrimSpace(in.After))
	if err != nil || d <= 0 {
		return fmt.Sprintf("after %q is not a positive duration such as 90s, 15m or 2h; call schedule_next again", in.After), true
	}
	n := ScheduleRequest{After: strings.TrimSpace(in.After), Why: clip(in.Why, maxText)}
	r.mu.Lock()
	r.next = &n
	r.mu.Unlock()
	return "recorded: you will be woken in about " + d.String() + " (the supervisor keeps it within its limits)", false
}

func (r *Registry) startTask(input json.RawMessage) (string, bool) {
	var in struct {
		Title string `json:"title"`
		Goal  string `json:"goal"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "start_task needs a JSON object with title and goal: " + err.Error(), true
	}
	t := TaskRequest{Title: clip(in.Title, maxTitle), Goal: clip(in.Goal, maxGoal)}
	if t.Title == "" || t.Goal == "" {
		return "start_task needs a title and a goal; call it again with both", true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.tasks) >= MaxTasksPerTurn {
		return fmt.Sprintf("not started: a turn may start %d tasks. Do the rest yourself or leave it for a later wake.", MaxTasksPerTurn), true
	}
	r.tasks = append(r.tasks, t)
	if r.o.TasksViaCore {
		return fmt.Sprintf("task %q accepted: the core starts it when you finish this turn and Tria reads its result. Do not wait for it.", t.Title), false
	}
	return fmt.Sprintf("task %q accepted: it starts when you finish this turn, runs on its own and tells you its result in your digest. Do not wait for it.", t.Title), false
}

func (r *Registry) finish(input json.RawMessage) (string, bool) {
	var in struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "finish needs a JSON object with summary: " + err.Error(), true
	}
	r.mu.Lock()
	r.summary, r.finished = clip(in.Summary, maxText), true
	r.mu.Unlock()
	return "turn finished", false
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
