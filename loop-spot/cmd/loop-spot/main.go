// Command loop-spot is the supervisor and container entrypoint of the Tria
// spot (the core's ADR-095, ADR-098): it wakes the spot's own agent loop in turns, gives it
// the core's MCP tools and its connectors, and keeps its schedule, budget and
// heartbeat.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/triageagent-dev/spot/internal/agent"
	"github.com/triageagent-dev/spot/internal/command"
	"github.com/triageagent-dev/spot/internal/config"
	"github.com/triageagent-dev/spot/internal/corecli"
	"github.com/triageagent-dev/spot/internal/fleet"
	"github.com/triageagent-dev/spot/internal/identity"
	"github.com/triageagent-dev/spot/internal/idtoken"
	"github.com/triageagent-dev/spot/internal/injected"
	"github.com/triageagent-dev/spot/internal/ledger"
	"github.com/triageagent-dev/spot/internal/llm"
	"github.com/triageagent-dev/spot/internal/loopprogram"
	"github.com/triageagent-dev/spot/internal/prompt"
	"github.com/triageagent-dev/spot/internal/supervisor"
	"github.com/triageagent-dev/spot/internal/telemetry"
	"github.com/triageagent-dev/spot/internal/tools"
	"github.com/triageagent-dev/spot/internal/tracectx"
	"github.com/triageagent-dev/spot/internal/triggers"
)

// Stamped by the Makefile.
var (
	version   = "dev"
	gitCommit = "unknown"
	buildDate = "unknown"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-version":
			_, _ = fmt.Fprintf(out, "loop-spot %s (%s, %s)\n", version, gitCommit, buildDate)
			return 0
		case "count":
			return count(args[1:], out, errOut)
		case "run":
			args = args[1:]
		}
	}
	cfg, err := config.Parse(args, errOut)
	if err != nil {
		if err != flag.ErrHelp {
			_, _ = fmt.Fprintln(errOut, "loop-spot:", err)
			return 2
		}
		return 0
	}
	return supervise(cfg, errOut)
}

func supervise(cfg config.Config, errOut io.Writer) int {
	log := slog.New(slog.NewTextHandler(errOut, &slog.HandlerOptions{Level: level(cfg.LogLevel)}))
	log = log.With("spot", cfg.Name, "tenant", cfg.Tenant)
	log.Info("starting", "version", version, "commit", gitCommit)
	cfg.Version = version

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	led, err := ledger.New(cfg.StateDir)
	if err != nil {
		log.Error("state dir", "err", err)
		return 1
	}

	// The link is made after the model client, and the client asks for the
	// identity token only at its first exchange: the holder is filled then.
	// A task actor has no link: it asks with its task's token.
	var identityFrom atomic.Pointer[triggers.Link]
	var taskIdentity atomic.Pointer[func(context.Context, string) (string, error)]
	identityTokens := idtoken.New(func(ctx context.Context, audience string) (string, error) {
		if l := identityFrom.Load(); l != nil {
			return l.IdentityToken(ctx, audience)
		}
		if f := taskIdentity.Load(); f != nil {
			return (*f)(ctx, audience)
		}
		// A spot that runs as a pod and joined by certificate keeps the access
		// token of its join in a file; the core signs an identity token for it too.
		if cfg.CertificateIdentity() && cfg.CoreAPIURL != "" {
			tok, err := os.ReadFile(cfg.CoreTokenFile)
			if err != nil {
				return "", fmt.Errorf("identity token: the access token from the core: %w", err)
			}
			return triggers.IdentityTokenWith(ctx, cfg.CoreAPIURL, string(tok), audience)
		}
		return "", errors.New("identity token: this process has neither a link to the core nor a task")
	})
	// A spot with no model has no client: its wake runs a command.
	var model llm.Client
	if cfg.LLMProvider != config.ProviderNone {
		if model, err = newModel(ctx, cfg, log, identityTokens); err != nil {
			log.Error("model client", "err", err)
			return 1
		}
	}

	tel, err := telemetry.New(ctx, telemetry.Options{
		Endpoint: cfg.OtelEndpoint, TokenFile: cfg.OtelTokenFile, Name: cfg.Name,
		Tenant: cfg.OtelTenant, TenantAttr: cfg.OtelTenantAttr, TenantName: cfg.OtelTenantName,
		Content: cfg.OtelContent, Provider: cfg.LLMProvider,
	})
	if err != nil {
		log.Error("telemetry", "err", err)
		return 1
	}
	if tel != nil {
		log.Info("telemetry: traces to an OTLP endpoint", "endpoint", cfg.OtelEndpoint, "content", cfg.OtelContent)
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := tel.Shutdown(sctx); err != nil {
				log.Warn("flushing spans at shutdown", "err", err)
			}
		}()
	}

	var gate *fleet.Gate           // the laptop function, with --fleet
	var sup *supervisor.Supervisor // set below; the registry asks it for the rooms's watermark
	var link *triggers.Link        // the substrate link, once it is built; start_task waits for its hello to say the core makes task actors
	newRegistry := func() *tools.Registry {
		return tools.New(tools.Options{
			RequestHop: func(id string) (int, bool) {
				if sup == nil {
					return 0, false
				}
				return sup.RequestHop(id)
			},
			RoomSince: func(room string) int64 {
				if sup == nil {
					return 0
				}
				return sup.RoomSince(room)
			},
			ReadBus: func(text string) {
				if sup != nil {
					sup.ReadBus(text)
				}
			},
			ReplyCheck: func(replyTo string) string {
				if sup == nil {
					return ""
				}
				return sup.ReplyCheck(replyTo)
			},
			Core: coreServer(cfg, identityTokens), Others: otherServers(cfg, identityTokens),
			Reauth: func(ctx context.Context) error {
				if link == nil {
					return errors.New("the spot holds no link to the core")
				}
				if err := link.Refresh(ctx); err != nil {
					return err
				}
				// What was signed for the access token before is asked for again.
				identityTokens.Reset()
				return nil
			},
			CallTimeout: cfg.ToolTimeout, ResultMax: cfg.ToolResultMax, SpotName: cfg.Name, RecallFirst: cfg.RecallFirst, NotesOnly: cfg.NotesOnly, PostGate: cfg.PostGate, FenceResults: cfg.FenceResults, Tasks: cfg.MaxTasks > 0 && !cfg.TaskActor(), TasksViaCore: cfg.Substrate(), TasksOffered: func() bool { return link != nil && link.TasksOffered() }, Tenant: cfg.Tenant, Logger: log,
		})
	}
	for _, c := range cfg.Connectors {
		log.Info("connector", "name", c.Name, "tools", len(c.Tools))
	}
	if cfg.CoreTools == "all" {
		log.Info("core tools: all of them; the core's Role is the bound")
	}

	// The core's link opens before anything is read from the core: with a
	// certificate identity the access token comes over it, and the spot joins (and
	// waits for a person to approve it) first. A deployment holds a stream; an
	// actor of Agent Substrate holds requests and answers the core on its port.
	var stream coreLink
	var taskSrv *triggers.TaskServer // a task actor's side of the core
	var task triggers.Task
	if cfg.TaskActor() {
		// An actor the core made for one piece of work does not join: it is an A2A
		// agent that takes one message, confirms the task with the core by the
		// message's bearer, and that bearer is its token for everything it does.
		ts, err := triggers.NewTaskServer(cfg.CoreAPIURL, cfg.Tenant, log)
		if err != nil {
			log.Error("task actor", "err", err)
			return 1
		}
		shutdown, err := serve(cfg.Listen, ts.Handler(), log)
		if err != nil {
			log.Error("listen", "addr", cfg.Listen, "err", err)
			return 1
		}
		defer shutdown()
		log.Info("task actor: waiting for the task")
		if task, err = ts.Wait(ctx); err != nil {
			return 0
		}
		// With --actor-identity the task's token is not kept: what the actor
		// sends carries a placeholder the egress replaces.
		if !cfg.ActorIdentity {
			if err := identity.WriteFile(cfg.CoreTokenFile, []byte(task.Token)); err != nil {
				log.Error("the task's token could not be saved", "err", err)
				return 1
			}
		}
		byTask := func(ctx context.Context, audience string) (string, error) {
			return ts.IdentityToken(ctx, task.Token, audience)
		}
		taskIdentity.Store(&byTask)
		// A task actor lives for its one task: all it does from here on,
		// reading its instructions included, is that run.
		ctx = tracectx.WithRun(ctx)
		log.Info("task actor: the task is confirmed", "key", task.Key)
		taskSrv = ts
	} else if cfg.CoreAPIURL != "" {
		tc, err := newLink(cfg, log)
		if err != nil {
			log.Error("core link", "err", err)
			return 1
		}
		if l, ok := tc.(*triggers.Link); ok {
			link = l
			identityFrom.Store(l)
			// The server listens at once and the link starts with the core's first
			// request, which the process then waits for.
			handler := l.Handler()
			if cfg.Fleet {
				if gate, handler, err = laptops(ctx, cfg, l, handler, log); err != nil {
					log.Error("laptops", "err", err)
					return 1
				}
			}
			shutdown, err := serve(cfg.Listen, handler, log)
			if err != nil {
				log.Error("listen", "addr", cfg.Listen, "err", err)
				return 1
			}
			defer shutdown()
			l.Serve(ctx)
			log.Info("waiting for the core's first request")
		} else {
			go tc.Run(ctx)
		}
		stream = tc
		if cfg.CertificateIdentity() {
			log.Info("identity: certificate; waiting for the core to accept the spot", "stateDir", cfg.IdentityDir)
			if err := tc.WaitReady(ctx); err != nil {
				return 0
			}
			log.Info("identity: the core accepted the spot")
		}
	}

	core := corecli.New(cfg.CoreMCPURL, cfg.CoreTokenFile, cfg.Tenant)
	if cfg.ActorIdentity {
		core.SetToken(placeholder)
	} else if cfg.CoreMCPAudience != "" {
		core.SetToken(func(ctx context.Context) (string, error) { return identityTokens.Token(ctx, cfg.CoreMCPAudience) })
		core.OnRefused(identityTokens.Forget)
	}
	core.SetLogger(log)
	defer core.Close()

	// A fleet spot runs no model and has no system prompt to read: its one
	// model is the decision model, which takes no instruction cell.
	var system []string
	if gate == nil && cfg.LoopProgram == "" {
		template, err := loadInstruction(ctx, core, cfg.InstructionCell, log)
		if err != nil {
			log.Error("system prompt", "cell", cfg.InstructionCell, "err", err)
			return 1
		}
		system = []string{prompt.Instruction(template, prompt.Params{
			Name: cfg.Name, Tenant: cfg.Tenant, MinWake: cfg.MinWake, MaxWake: cfg.MaxWake,
			Connectors: promptConnectors(cfg),
		})}
	}

	// newAgent builds a long-lane agent: its own tool state (the gates and the
	// connections are per turn), the same model client and the usual caps.
	newAgent := func() *agent.Agent {
		return agent.New(agent.Options{
			LLM: model, Tools: newRegistry(), Model: cfg.Model, Effort: cfg.Effort, System: system,
			MaxSteps: cfg.MaxSteps, MaxToolCalls: cfg.MaxToolCalls, MaxTurnTokens: cfg.MaxTurnTokens, Timeout: cfg.TurnTimeout, Telemetry: tel, Logger: log, LogContent: cfg.LogContent,
		})
	}

	if gate != nil {
		log.Info("no model: the spot takes the reports of laptops", "events", cfg.FleetEventsURL)
		sup = supervisor.New(cfg, led, core, laptopsTurn{gate: gate, bus: core, log: log}, log)
	} else if cfg.LLMProvider == config.ProviderNone {
		turner, err := command.New(cfg.Command, log)
		if err != nil {
			log.Error("command", "err", err)
			return 1
		}
		log.Info("no model: a wake runs the command", "program", turner.Argv[0])
		sup = supervisor.New(cfg, led, core, turner, log)
	} else if cfg.LoopProgram != "" {
		turner, err := loopprogram.New(ctx, loopprogram.Options{
			Program: cfg.LoopProgram, Core: core, LLM: model, Model: cfg.Model, Effort: cfg.Effort, Release: version,
			MaxTokens: int64(cfg.MaxTurnTokens), Timeout: cfg.TurnTimeout, Telemetry: tel, Log: log,
		})
		if err != nil {
			log.Error("loop program", "err", err)
			return 1
		}
		log.Info("the loop is a program of its own", "program", cfg.LoopProgram)
		sup = supervisor.New(cfg, led, core, turner, log)
	} else {
		sup = supervisor.New(cfg, led, core, newAgent(), log)
	}
	if cfg.MaxTasks > 0 {
		sup.SetTaskTurner(func() supervisor.Turner { return newAgent() })
	}
	if cfg.FastLane {
		// The short lane: its own tool state (the gates and the connections are
		// per turn), the same model client, and tighter caps.
		fast := agent.New(agent.Options{
			LLM: model, Tools: newRegistry(), Model: cfg.Model, Effort: cfg.Effort, System: system,
			MaxSteps: min(cfg.MaxSteps, cfg.FastMaxToolCalls+4), MaxToolCalls: cfg.FastMaxToolCalls, MaxTurnTokens: cfg.FastMaxTurnTokens,
			Timeout: cfg.TurnTimeout, Telemetry: tel, Logger: log, LogContent: cfg.LogContent,
		})
		sup.SetFastTurner(fast)
		log.Info("short lane on", "maxToolCalls", cfg.FastMaxToolCalls, "maxTurnTokens", cfg.FastMaxTurnTokens)
	}
	if tel != nil && cfg.Substrate() {
		sup.SetFlush(func() {
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := tel.Flush(fctx); err != nil {
				log.Warn("flushing spans", "err", err)
			}
		})
	}
	if taskSrv != nil {
		taskSrv.OnStop(sup.StopTask)
		res, err := sup.RunTask(ctx, task)
		if err != nil {
			log.Error("task", "err", err)
			res = triggers.TaskResult{Failed: true}
		}
		taskSrv.Finish(res) // the A2A task ends; the SDK's push tells the core
		<-ctx.Done()        // the core ends the actor when it has the push
		log.Info("stopped")
		return 0
	}
	if stream != nil {
		sup.SetTrigger(stream)
		stream.SetControl(withLaptops(gate, sup.Control))
	}
	if err := sup.Run(ctx); err != nil {
		log.Error("supervisor", "err", err)
		return 1
	}
	log.Info("stopped")
	return 0
}

// count is the smallest work a spot with no model can be given: it prints the
// numbers from 1 to n, one each interval (a second when none is given), and
// ends. "loop-spot count 1000" as a spot's --command keeps it busy for a while.
func count(args []string, out, errOut io.Writer) int {
	usage := func() int {
		_, _ = fmt.Fprintln(errOut, "usage: loop-spot count <n> [interval, e.g. 500ms]")
		return 2
	}
	if len(args) < 1 || len(args) > 2 {
		return usage()
	}
	n, err := strconv.Atoi(args[0])
	if err != nil || n < 1 {
		return usage()
	}
	every := time.Second
	if len(args) == 2 {
		if every, err = time.ParseDuration(args[1]); err != nil || every < 0 {
			return usage()
		}
	}
	for i := 1; i <= n; i++ {
		_, _ = fmt.Fprintln(out, i)
		if i < n {
			time.Sleep(every)
		}
	}
	return 0
}

// newModel builds the model client for the configured provider and auth mode.
// It fails at once on a key file it cannot read or a mode with missing ids.
func newModel(ctx context.Context, cfg config.Config, log *slog.Logger, identityTokens *idtoken.Source) (llm.Client, error) {
	log.Info("model", "provider", cfg.LLMProvider, "id", cfg.Model, "effort", cfg.Effort, "maxSteps", cfg.MaxSteps, "maxToolCalls", cfg.MaxToolCalls, "maxTurnTokens", cfg.MaxTurnTokens)
	if cfg.LLMProvider == config.ProviderGemini {
		o := llm.GeminiOptions{Auth: cfg.LLMAuth, Model: cfg.Model, KeyFile: cfg.GeminiKeyFile}
		switch cfg.LLMAuth {
		case config.AuthVertex:
			o.VertexProject, o.VertexLocation = cfg.VertexProject, cfg.VertexRegion
			log.Info("model auth: Gemini on Google Vertex AI with application default credentials", "project", cfg.VertexProject, "location", cfg.VertexRegion)
		case config.AuthGateway:
			o.BaseURL, o.VertexProject, o.VertexLocation = cfg.LLMBaseURL, cfg.VertexProject, cfg.VertexRegion
			o.Token = func(ctx context.Context) (string, error) { return identityTokens.Token(ctx, cfg.LLMIdentityAudience) }
			if cfg.ActorIdentity {
				o.Token = placeholder
			}
			log.Info("model auth: the spot's identity token; the gateway signs in to Vertex AI", "baseURL", cfg.LLMBaseURL, "project", cfg.VertexProject)
		default:
			log.Info("model auth: Gemini API key from a file")
		}
		o.Cache = true
		return llm.NewGemini(ctx, o)
	}
	o := llm.Options{Auth: cfg.LLMAuth, Model: cfg.Model, KeyFile: cfg.AnthropicKeyFile}
	switch cfg.LLMAuth {
	case config.AuthFederation:
		o.Federation = llm.Federation{
			RuleID: cfg.FederationRuleID, OrganizationID: cfg.AnthropicOrgID, ServiceAccountID: cfg.AnthropicServiceAcctID,
			WorkspaceID: cfg.AnthropicWorkspaceID, IdentityTokenFile: cfg.IdentityTokenFile,
		}
		if cfg.IdentityTokenFromCore {
			// Not kept here: the SDK asks only when it exchanges.
			o.Federation.IdentityToken = func(ctx context.Context) (string, error) { return identityTokens.Fresh(ctx, "") }
			log.Info("model auth: Anthropic workload identity federation with an identity token the core signs", "rule", cfg.FederationRuleID, "serviceAccount", cfg.AnthropicServiceAcctID)
			break
		}
		// The kubelet projects the token; absent here only means it is not mounted yet.
		if _, err := os.Stat(cfg.IdentityTokenFile); err != nil {
			log.Warn("identity token file is not readable yet; the first exchange will fail until it is", "err", err)
		}
		log.Info("model auth: Anthropic workload identity federation", "rule", cfg.FederationRuleID, "serviceAccount", cfg.AnthropicServiceAcctID)
	case config.AuthVertex:
		o.VertexProject, o.VertexRegion = cfg.VertexProject, cfg.VertexRegion
		log.Info("model auth: Google Vertex AI with application default credentials", "project", cfg.VertexProject, "region", cfg.VertexRegion)
	case config.AuthGateway:
		o.BaseURL = cfg.LLMBaseURL
		if cfg.ActorIdentity {
			o.Token = placeholder
			log.Info("model auth: the platform's token of the actor, put on by the egress; the gateway holds the model's credential", "baseURL", cfg.LLMBaseURL)
			break
		}
		o.Token = func(ctx context.Context) (string, error) { return identityTokens.Token(ctx, cfg.LLMIdentityAudience) }
		log.Info("model auth: the spot's identity token; the gateway holds the model's credential", "baseURL", cfg.LLMBaseURL)
	case config.AuthInjected:
		o.BaseURL = cfg.LLMBaseURL
		log.Info("model auth: a placeholder key; the egress puts the real one on the request", "baseURL", cfg.LLMBaseURL)
	default:
		log.Info("model auth: API key from a file")
	}
	return llm.NewAnthropic(ctx, o)
}

var _ supervisor.TaskCore = (*corecli.Client)(nil)

// placeholder is the bearer an actor shows the gateway with --actor-identity:
// the egress in front of the gateway replaces it with the token the platform
// signs for the actor, and a request that carries no header is not changed.
func placeholder(context.Context) (string, error) { return injected.Token, nil }

// coreServer is the core's MCP server as the tool layer sees it: its tools
// allowed by name and the destructive ones denied by name, or with
// --core-tools all every tool it offers.
func coreServer(cfg config.Config, identityTokens *idtoken.Source) tools.Server {
	s := tools.Server{Name: tools.CoreServer, URL: cfg.CoreMCPURL, TokenFile: cfg.CoreTokenFile}
	if cfg.ActorIdentity {
		// The gateway and the core know the actor by the platform's token.
		s.TokenFile, s.Token = "", placeholder
	} else if cfg.CoreMCPAudience != "" {
		// Behind a gateway the spot is known by its identity token, here as at
		// the gateway's other routes.
		s.TokenFile = ""
		s.Token = func(ctx context.Context) (string, error) { return identityTokens.Token(ctx, cfg.CoreMCPAudience) }
	}
	if cfg.CoreTools == "all" {
		s.AllowAll = true
		return s
	}
	s.Allow, s.Deny = tools.CoreTools, tools.CoreToolsDenied
	return s
}

// otherServers are ego, when configured, and the connectors. A connector holds
// its own credentials, so the spot sends it none, except the placeholder bearer
// of a connector with auth "injected" (substrate), which the egress replaces.
func otherServers(cfg config.Config, identityTokens *idtoken.Source) []tools.Server {
	var out []tools.Server
	if cfg.MCPGatewayURL != "" {
		// The gateway lists for this spot the tools it may call, by the
		// identity token the core signs: every tool it lists is offered.
		token := func(ctx context.Context) (string, error) { return identityTokens.Token(ctx, cfg.MCPGatewayAudience) }
		if cfg.ActorIdentity {
			token = placeholder
		}
		out = append(out, tools.Server{Name: config.MCPGatewayServer, URL: cfg.MCPGatewayURL, AllowAll: true, Token: token})
	}
	if cfg.EgoMCPURL != "" {
		out = append(out, tools.Server{Name: tools.EgoServer, URL: cfg.EgoMCPURL, TokenFile: cfg.OtelTokenFile, Allow: tools.EgoTools})
	}
	for _, c := range cfg.Connectors {
		srv := tools.Server{Name: c.Name, URL: c.URL, Allow: c.Tools}
		if c.Auth == config.ConnectorAuthInjected {
			srv.TokenFile = injected.File
		}
		out = append(out, srv)
	}
	return out
}

func level(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func promptConnectors(cfg config.Config) []prompt.Connector {
	cs := cfg.Connectors
	out := make([]prompt.Connector, 0, len(cs)+1)
	if cfg.MCPGatewayURL != "" {
		out = append(out, prompt.Connector{Name: config.MCPGatewayServer, Hint: cfg.MCPGatewayHint})
	}
	for _, c := range cs {
		out = append(out, prompt.Connector{Name: c.Name, Hint: c.Hint, Tools: c.Tools})
	}
	return out
}

// instructionWait bounds how long the spot waits for the core to hand over its
// system prompt before it gives up and lets the pod restart.
const (
	instructionWait  = 2 * time.Minute
	instructionRetry = 10 * time.Second
)

// loadInstruction reads the system prompt, a memory cell of the core, once at
// start. The text is not in the image: without the cell the spot does not run.
func loadInstruction(ctx context.Context, core *corecli.Client, id string, log *slog.Logger) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, instructionWait)
	defer cancel()
	for {
		text, err := core.MemoryCellContent(ctx, id)
		if err == nil {
			sum := sha256.Sum256([]byte(text))
			log.Info("system prompt read from the core", "cell", id, "bytes", len(text), "sha256", hex.EncodeToString(sum[:6]))
			return text, nil
		}
		log.Warn("system prompt not read yet", "cell", id, "err", err)
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(instructionRetry):
		}
	}
}

// coreLink is the core's channel to the supervisor: the websocket stream of a
// deployment, or the HTTP link of an actor.
type coreLink interface {
	supervisor.Trigger
	SetControl(triggers.ControlFunc)
	Run(context.Context)
	WaitReady(context.Context) error
}

// newLink builds the client of the core's channel: the HTTP link for a substrate
// actor; otherwise the trigger stream, with the bearer token of
// --core-token-file, or, with --core-ca-fingerprint, by certificate.
func newLink(cfg config.Config, log *slog.Logger) (coreLink, error) {
	if !cfg.CertificateIdentity() {
		return triggers.New(cfg.CoreAPIURL, cfg.Tenant, cfg.CoreTokenFile, log)
	}
	cert := triggers.Cert{
		Name: cfg.Name, Workspace: cfg.Tenant, Version: cfg.Version, Card: cfg.Card(), TokenFile: cfg.CoreTokenFile, EnrollKeyFile: cfg.EnrollKeyFile, EnrollKeyInjected: cfg.EnrollKeyInjected,
	}
	open := func() (*identity.Identity, error) {
		return identity.Load(cfg.IdentityDir, cfg.Name, cfg.Tenant, cfg.CoreCAFingerprint)
	}
	if cfg.ActorIdentity {
		// Known by the platform's token alone: no key is made and nothing is
		// joined; the core CA is trusted to verify the core's requests.
		cert.GatewayBearer, cert.ActorIdentity = injected.Token, true
		// The access token an earlier run saved is of no use either.
		if err := os.Remove(cfg.CoreTokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("the access token of an earlier run could not be removed", "err", err)
		}
		open = func() (*identity.Identity, error) {
			return identity.LoadTrust(cfg.IdentityDir, cfg.Name, cfg.Tenant, cfg.CoreCAFingerprint)
		}
	}
	if cfg.Substrate() {
		// The key is made when the core first asks, not when the process starts: an
		// actor is booted to be snapshotted too, and a key made then would be in
		// every actor made from the snapshot.
		cert.Open = open
		return triggers.NewLink(cfg.CoreAPIURL, cert, log)
	}
	id, err := open()
	if err != nil {
		return nil, err
	}
	cert.ID = id
	return triggers.NewCert(cfg.CoreAPIURL, cert, log)
}

// laptops starts the laptop function: the reports of laptops come to the port
// the core's requests come to, and a laptop that needs attention or is well
// again becomes an event at the event intake. It returns the gate and the handler that
// takes the reports before next.
func laptops(ctx context.Context, cfg config.Config, l *triggers.Link, next http.Handler, log *slog.Logger) (*fleet.Gate, http.Handler, error) {
	roots, err := fleet.ParseRoots(cfg.FleetClientCA)
	if err != nil {
		return nil, nil, err
	}
	// Without a decision model a laptop is judged by its parts: no tokens.
	var decide fleet.Decider = fleet.Rules{}
	if cfg.FleetDecisionsURL != "" {
		m := fleet.NewDecisionModel(cfg.FleetDecisionsURL, cfg.FleetDecisionsModel)
		// The gateway in front of the model knows the actor by the platform's
		// token, which the egress puts in place of this.
		m.Bearer = injected.Token
		decide = m
	}
	events := &fleet.Events{URL: cfg.FleetEventsURL, Bearer: injected.Token, Client: &http.Client{Timeout: 20 * time.Second},
		PersonClient: &http.Client{Timeout: time.Minute},
		Group:        cfg.FleetGroup, Reporter: cfg.Name, DegradedShare: cfg.FleetDegradedShare}
	// The server is made after the gate it hands reports to; the gate's state
	// also tells how many the server refused.
	var srv *fleet.Server
	var gate *fleet.Gate
	// The interval the hello names: the spot sleeps between the reports of the
	// laptops, and one that is well sends a health check an hour.
	const helloNamed = time.Hour
	gate = fleet.NewGate(fleet.GateOptions{Decide: decide, Person: events.Person, Owners: events.Owners, Log: log, File: filepath.Join(cfg.StateDir, "laptops.json"),
		DecisionTokensPerDay: cfg.FleetDecisionsDailyTokens,
		// The core counts the decision model's calls against the workspace's
		// allowance, and says when it is used up.
		Usage: func(u fleet.Usage) (bool, error) {
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return l.ReportDecisions(c, triggers.Turn{Model: u.Model, Calls: u.Calls, Input: u.Input, Output: u.Output})
		},
		ForgetAfter: cfg.FleetForgetAfter,
		State: func(a fleet.Attention) {
			c, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := events.State(c, a); err != nil {
				log.Warn("laptops: the group's state was not taken", "err", err)
			}
			var refused int64
			if srv != nil {
				refused = srv.Refused.Load()
			}
			// The hello is the spot's own, under its own name, with its numbers.
			if err := events.Hello(c, cfg.Name, cfg.Version, helloNamed, fleet.Counts(a, gate, refused), fleet.AttentionNote(a)); err != nil {
				log.Warn("laptops: the hello was not taken", "err", err)
			}
		},
		Send: func(p *fleet.Payload) bool {
			c, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return events.Send(c, p)
		}})
	go func() { _ = gate.Start(ctx) }()
	srv = &fleet.Server{Gate: gate, Workspace: cfg.Tenant, Roots: roots, Log: log, OnRequest: l.Begin, TakeOver: events.Take, ListRevoked: events.Revoked,
		File: filepath.Join(cfg.StateDir, "laptops-last.json")}
	gate.BeforeList = func(ctx context.Context) {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := srv.ReadRevoked(c, 0); err != nil {
			log.Warn("laptops: the revoked laptops were not read", "err", err)
		}
	}
	srv.LoadLast()
	go srv.KeepLast(ctx)
	// The core says which laptops were revoked. Until it has said so once the
	// server takes no report; after that a list that cannot be read keeps the
	// last one.
	go func() {
		wait := 2 * time.Second
		for {
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := srv.ReadRevoked(c, 0)
			cancel()
			if errors.Is(err, fleet.ErrNoRevokedList) {
				// An earlier core: there is no list to refuse by, and none is the list.
				log.Warn("laptops: a revoked laptop reports until its certificate runs out", "err", err)
				wait = 10 * time.Minute
			} else if err != nil {
				log.Warn("laptops: the revoked laptops were not read", "err", err)
			} else {
				wait = time.Minute
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
	// The spot sets itself up when the core's first request comes, which may be
	// the one for the list: that is answered from the start.
	l.SetControl(withLaptops(gate, func(_ context.Context, c triggers.Control) triggers.ControlResult {
		return triggers.ControlResult{ID: c.ID, Msg: "this spot is starting: try again"}
	}))
	return gate, srv.Handler(next), nil
}

// laptopsTurn is the wake of a spot that takes the reports of laptops: the
// work is done as the reports come, so a wake says how it stands and answers
// each request in its bus from what the gate keeps (fleet.Gate.Lookup), with
// no model.
type laptopsTurn struct {
	gate *fleet.Gate
	bus  busSayer
	log  *slog.Logger
}

// busSayer posts in the spot's bus; *corecli.Client is one.
type busSayer interface {
	SayInBus(ctx context.Context, text, replyTo, memory string, hop int) error
}

func (t laptopsTurn) Run(ctx context.Context, turn agent.Turn) agent.Result {
	g := t.gate
	answered := 0
	for _, r := range turn.Requests {
		if t.bus == nil {
			break
		}
		if err := t.bus.SayInBus(ctx, g.Lookup(r.Text), r.ID, "", r.Hop+1); err != nil {
			if t.log != nil {
				t.log.Warn("laptops: a request was not answered", "request", r.ID, "err", err)
			}
			continue
		}
		answered++
	}
	sum := fmt.Sprintf("laptops: %d known, %d reports, %d changes of state, %d decisions made, %d not answered",
		g.Len(), g.Reports.Load(), g.Changes.Load(), g.Decisions.Load(), g.DecideErrors.Load())
	if answered > 0 {
		sum += fmt.Sprintf("; %d requests answered", answered)
	}
	return agent.Result{Model: "none", Summary: sum}
}

// serve answers the core's requests and the wake-up probe on addr until the
// returned function is called. It listens before it returns, so a port in use
// fails the start instead of the probe.
func serve(addr string, h http.Handler, log *slog.Logger) (func(), error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	// A laptop's report is a gRPC call, which the router hands on over HTTP/2
	// without TLS.
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
		}
	}()
	log.Info("listening for the core", "addr", ln.Addr().String())
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}, nil
}

// opLaptops is the control that pages the laptops a fleet spot knows.
const opLaptops = "laptops"

// withLaptops answers the control "laptops" from the gate, with no model, and
// hands every other control to next. Without a gate it is next.
func withLaptops(gate *fleet.Gate, next triggers.ControlFunc) triggers.ControlFunc {
	if gate == nil {
		return next
	}
	return func(ctx context.Context, c triggers.Control) triggers.ControlResult {
		if c.Op != opLaptops {
			return next(ctx, c)
		}
		if gate.BeforeList != nil {
			gate.BeforeList(ctx)
		}
		raw, err := json.Marshal(gate.List(c.Q, c.State, c.Offset, c.Limit))
		if err != nil {
			return triggers.ControlResult{ID: c.ID, Msg: err.Error()}
		}
		return triggers.ControlResult{ID: c.ID, OK: true, Body: string(raw)}
	}
}
