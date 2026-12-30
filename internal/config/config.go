// Package config holds the spot's flags. Credentials are never flag values:
// --core-token-file, --anthropic-key-file and --otel-token-file are paths.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/triageagent-dev/spot/internal/injected"
)

// Config is the supervisor's complete configuration.
type Config struct {
	Tenant string
	Name   string
	// Version is the build's version (git describe), stamped by the binary and
	// not a flag. The supervisor reports it to the core with the stats.
	Version string
	// ChatName is the name people see and write to in the messenger, when it
	// is not Name: the core names a spot after its workspace's label. Empty =
	// Name.
	ChatName string
	// Description is what this spot is for, in a sentence or two, for its agent
	// card (Card; the core's ADR-114). Empty = a default that names the
	// workspace and the loop or the connectors.
	Description string
	// SkillsFile is a JSON array of Skill: what this spot declares it can do,
	// beside one per connector. SkillsJSON is the same list inline; Skills is
	// what they hold, loaded by Parse.
	SkillsFile string
	SkillsJSON string
	Skills     []Skill
	CoreMCPURL string
	// CoreAPIURL is the core's HTTP API, for its trigger stream (a websocket
	// the core writes to when something changed). Empty = no stream: the
	// supervisor polls every PollInterval.
	CoreAPIURL    string
	CoreTokenFile string
	// CoreCAFingerprint turns on the certificate identity (the core's ADR-105):
	// the spot joins the core with a key of its own, the core's approval and a
	// certificate, and no bearer token is given to it. The value is the SHA-256
	// fingerprint of the core's CA ("SHA256:<hex>"), the trust anchor. The files
	// of the identity are in IdentityDir, and the short-lived token the core
	// sends over the stream is written to IdentityDir/token, which becomes
	// CoreTokenFile.
	CoreCAFingerprint string
	IdentityDir       string
	// EnrollKeyFile holds the one-time key the core minted for this spot (the
	// core's ADR-090 keys): sent with the first join, which the core then
	// approves at once. A spent key left in place is harmless.
	EnrollKeyFile string
	// EnrollKeyInjected sends the join with a placeholder in a header that the
	// egress in front of the core replaces with the key of a Secret (substrate
	// runtime): no file, no key in the actor.
	EnrollKeyInjected bool
	// ConnectorsFile is a JSON array of Connector: more MCP servers, with the
	// tools the spot may call on each. Connectors is what it holds, loaded by Parse.
	ConnectorsFile string
	// ConnectorsJSON is the same list given inline, for a runtime with no file to
	// read it from (a substrate actor mounts no ConfigMap).
	ConnectorsJSON string
	Connectors     []Connector
	// LLMProvider is the model provider: "anthropic" or "gemini". Both sit
	// behind llm.Client.
	LLMProvider string
	// LLMAuth is how the spot authenticates to the model API: "key" (an API key
	// read from a file), "federation" (Anthropic Workload Identity Federation:
	// a projected identity token is exchanged for a short-lived access token;
	// Anthropic only) or "vertex" (Claude or Gemini on Google Vertex AI through
	// the pod's Workload Identity). The ids are not secrets.
	LLMAuth string
	// Command is what a spot with no model (ProviderNone) runs on a wake: a
	// program and its arguments, separated by spaces.
	Command string
	// LoopProgram is the program that has the logic of the loop the spot runs
	// (package loopprogram), and its arguments, separated by spaces. The model is asked
	// what it says; the instruction cell is not read.
	LoopProgram string
	// Fleet makes the spot take the reports of laptops (package fleet).
	// FleetEventsURL is the event intake its events go to, FleetDecisionsURL and
	// FleetDecisionsModel are the decision model asked about a change,
	// FleetClientCA is the base64 of the PEM of the laptops' certificate
	// authority.
	Fleet          bool
	FleetEventsURL string
	// FleetGroup is the service these laptops are in the workspace's graph.
	FleetGroup          string
	FleetDecisionsURL   string
	FleetDecisionsModel string
	FleetClientCA       string
	// FleetDecisionsDailyTokens is the most tokens the decision model is asked
	// with in a UTC day. FleetTasksPerDay is only parsed, so that a deployment
	// that passes 0 still starts: the laptop function starts no task actors.
	FleetDecisionsDailyTokens int64
	FleetTasksPerDay          int
	// FleetForgetAfter is how long a laptop may stay silent before the
	// function forgets it; 0 takes the default (14 days).
	FleetForgetAfter time.Duration
	// FleetDegradedShare is the share of the laptops reporting that must need
	// attention before the group is reported degraded.
	FleetDegradedShare float64
	AnthropicKeyFile   string
	GeminiKeyFile      string
	IdentityTokenFile  string
	// IdentityTokenFromCore makes the identity token of federation one the
	// core signs for this spot, asked over the link at every exchange (the
	// core's ADR-123); only with --runtime=substrate, in place of the file.
	IdentityTokenFromCore  bool
	FederationRuleID       string
	AnthropicOrgID         string
	AnthropicServiceAcctID string
	AnthropicWorkspaceID   string
	VertexProject          string
	// VertexRegion is the Vertex AI region or global, for either provider.
	VertexRegion string
	// LLMBaseURL is the API host of --llm-auth=injected, when it is not
	// api.anthropic.com (Anthropic only).
	LLMBaseURL string
	// LLMIdentityAudience is the audience of the identity token shown with
	// --llm-auth=gateway; empty, the core's first one.
	LLMIdentityAudience string
	// MCPGatewayURL is the gateway that serves this spot its MCP tools: it
	// knows the spot by the identity token the core signs and lists the tools
	// the spot may call. MCPGatewayAudience is that token's audience, and
	// MCPGatewayHint what the prompt says about the tools.
	MCPGatewayURL      string
	MCPGatewayAudience string
	// CoreMCPAudience is set when the core's MCP is reached through a gateway
	// that knows the spot by its identity token: the audience of the token the
	// spot then shows there, in place of its access token.
	CoreMCPAudience string
	MCPGatewayHint  string
	// ActorIdentity makes the platform's token the spot's identity at the
	// gateway (the core's ADR-128): every request to the gateway (the model,
	// the MCP tools, the core's MCP) carries a placeholder bearer, and the
	// egress of the actor replaces it with the token the platform signs for
	// the actor. The spot asks the core for no identity token and holds none.
	ActorIdentity bool
	// Runtime is where the spot runs: "deployment" (a pod that holds a
	// websocket to the core, the default) or "substrate" (an Agent Substrate
	// actor: no stream, the core's wake arrives as a request on Listen; the
	// core's ADR-107). Substrate is the one place the process holds no model
	// credential.
	Runtime string
	// Listen is the address of the HTTP server of the substrate runtime: GET
	// /readyz (the actor's wake-up probe) and POST /frame (the core's wake and
	// controls); a task actor serves A2A instead.
	Listen string
	// TaskActorMode makes this process a task actor (the core's ADR-109): an
	// actor the core made for one piece of work. It is an A2A agent: the core
	// sends it one message/send, the bearer of which is its token; the actor
	// confirms the task with the core, runs the goal and never joins the core.
	TaskActorMode bool
	// Model is the model id (empty = the provider's default, applied by Parse);
	// Effort is low, medium, high, xhigh or max.
	Model  string
	Effort string
	// StateDir holds the supervisor's own files (usage, cursors, status). The
	// spot's memory is the core's; losing this directory is harmless.
	StateDir        string
	MinWake         time.Duration
	MaxWake         time.Duration
	MaxSteps        int    // model requests per wake
	MaxToolCalls    int    // tool calls per wake
	MaxTurnTokens   int64  // billable tokens per wake; 0 = none
	RecallFirst     bool   // no tool but memory reads until the spot has searched its notes
	InstructionCell string // id of the core memory cell that holds the system prompt
	PostGate        bool   // no post until the spot has read the core's memory and written a note
	FenceResults    bool   // tool results are wrapped in a data tag with a random id
	TurnTimeout     time.Duration
	ToolTimeout     time.Duration // one tool call
	ToolResultMax   int           // bytes of one tool result the model sees
	DailyTokenCeil  int64
	// HourlyTokenCeil stops new wakes while the tokens of the last hour are over it.
	HourlyTokenCeil int64
	// SkipQuietWakes ends a startup or timer wake without a model call when there is
	// nothing to work on.
	SkipQuietWakes bool
	PollInterval   time.Duration
	EdgeCooldown   time.Duration
	// ChatBatch is how long a room message that does not name the spot may
	// wait before it wakes a turn on its own; a message that names it wakes
	// after EdgeCooldown. MaxEdgeWakesHr caps early wakes per hour; past it,
	// edges are held for the next scheduled wake.
	ChatBatch      time.Duration
	MaxEdgeWakesHr int
	// IssueWakes lets a change of the core's issues wake the spot early. Off,
	// issue changes wait for the next scheduled wake; a person's message still
	// wakes it.
	IssueWakes bool
	// FastLane runs a person's message, and a wake the spot promised, in a
	// second short turn of its own while a long turn is still working, instead
	// of waiting for it or interrupting it. FastMaxToolCalls and
	// FastMaxTurnTokens are that turn's caps.
	FastLane          bool
	FastMaxToolCalls  int
	FastMaxTurnTokens int64
	// MaxTasks is how many tasks (start_task) run at once, each a turn of its own
	// beside the two lanes; 0 turns the tool off.
	MaxTasks int

	// NotesOnly gives the model exactly one tool, search_memory over its own
	// notes: no other core tool, no connector, no ego tool, no schedule_next or
	// finish. The supervisor schedules the next wake itself.
	NotesOnly  bool
	LogLevel   string
	LogContent bool // allow message, issue and model text in debug logs

	// Telemetry: the spot's own OpenTelemetry spans go to an OTLP/HTTP
	// endpoint (ego). The sender token is a file, never an environment value.
	OtelEndpoint  string
	OtelTokenFile string
	// OtelTokenInjected sends a placeholder bearer to the OTLP endpoint and ego's
	// MCP, and the egress in front of them puts the sender token there from a
	// Secret (substrate runtime): no file, no token in the actor.
	OtelTokenInjected bool
	OtelContent       bool   // put the turn's messages, tool arguments and results on the spans (the receiver evaluates from them)
	OtelTenant        string // the tenant label of the spans (default: the spot's name, so each spot is its own tenant in ego)
	OtelTenantAttr    string // the attribute ego reads the label from (ego's --usage-tenant-attr)
	OtelTenantName    string // the display name ego shows for that tenant (default: the label)
	// EgoMCPURL is ego's MCP endpoint; the spot reads its sessions, usage and
	// findings there with the same sender token (--otel-token-file).
	EgoMCPURL string
	// CoreTools is "curated" (the tools the loop names, the destructive ones
	// refused) or "all" (every core tool, bounded by the ServiceAccount's Role).
	CoreTools string

	HeartbeatID string
}

// Auth modes.
const (
	AuthKey        = "key"
	AuthFederation = "federation"
	AuthVertex     = "vertex"
	// AuthInjected sends a placeholder key: the egress in front of the API replaces
	// it with the real one, so the spot holds no model credential (Anthropic only).
	AuthInjected = "injected"
	// AuthGateway shows the gateway in front of the API the identity token the
	// core signs for this spot; the gateway holds the model's credential
	// (Anthropic only). It works on every runtime: the core's link is all it needs.
	AuthGateway = "gateway"
)

// MCPGatewayServer is the name of the gateway's tools in the model's tool list.
const MCPGatewayServer = "mcp"

// Model providers.
const (
	ProviderAnthropic = "anthropic"
	ProviderGemini    = "gemini"
	// ProviderNone is a spot with no model: it joins the core, sleeps and wakes
	// as any spot does, and a wake runs --command in place of a turn of a model.
	ProviderNone = "none"
)

// Defaults.
const (
	DefaultStateDir       = "/state"
	DefaultAnthropicModel = "claude-opus-5-5"
	DefaultGeminiModel    = "gemini-3-flash-preview"
	RuntimeDeployment     = "deployment"
	RuntimeSubstrate      = "substrate"
	DefaultListen         = ":80"
	DefaultEffort         = "medium"
)

// Parse reads args (without the program name). Output of flag errors goes to
// out.
func Parse(args []string, out io.Writer) (Config, error) {
	for _, a := range args {
		if name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "="); name == "engine" || strings.HasPrefix(name, "temporal-") {
			return Config{}, fmt.Errorf("--%s: the Temporal engine was removed; the core is the spot's scheduler (the core's ADR-106). Drop --engine and every --temporal-* flag", name)
		}
	}
	var c Config
	fs := flag.NewFlagSet("loop-spot", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&c.Tenant, "tenant", "", "tenant this spot works for (required)")
	fs.StringVar(&c.Name, "name", "", "spot name; default <tenant>-spot")
	fs.StringVar(&c.ChatName, "chat-name", "", "the name the messenger shows for the spot, when it differs from --name (the core names a spot after its workspace's label); the spot answers to both; default --name")
	fs.StringVar(&c.CoreMCPURL, "core-mcp-url", "", "streamable-HTTP URL of the core's /mcp (required)")
	fs.StringVar(&c.CoreAPIURL, "core-api-url", "", "the core's HTTP API (for example http://<service>.<namespace>.svc:8080); with it the core tells the spot when something changed, over a websocket, and --poll-interval is only the fallback while that stream is down")
	fs.StringVar(&c.CoreTokenFile, "core-token-file", "", "file holding the core bearer token (required, unless --core-ca-fingerprint is set)")
	fs.StringVar(&c.CoreCAFingerprint, "core-ca-fingerprint", "", "the SHA-256 fingerprint of the core's CA (SHA256:<hex>): the spot then joins the core by certificate, and needs --core-api-url; no --core-token-file")
	fs.StringVar(&c.EnrollKeyFile, "enroll-key-file", "", "file holding the one-time enrollment key the core minted for this spot; with --core-ca-fingerprint")
	fs.BoolVar(&c.EnrollKeyInjected, "enroll-key-injected", false, "substrate: the first join carries the header X-Triage-Enroll-Key with a placeholder, and the egress in front of the core puts the one-time key there from a Secret; not with --enroll-key-file")
	fs.StringVar(&c.IdentityDir, "identity-dir", "", "directory for the spot's key, certificate and access token with --core-ca-fingerprint (default <state-dir>/identity)")
	fs.StringVar(&c.ConnectorsFile, "connectors-file", "", "JSON file listing connectors, more MCP servers beside the core: [{name, url, tools, hint}]; the spot may call only the named tools and holds no credential for them; empty = none")
	fs.StringVar(&c.ConnectorsJSON, "connectors-json", "", "the connectors as the JSON itself, for a runtime with no file to read them from (the substrate actor); not with --connectors-file")
	fs.StringVar(&c.Description, "description", "", "what this spot is for, in a sentence or two, for its agent card (the core's ADR-114): Tria picks a spot by its card when the workspace has several; default names the workspace and the loop or the connectors")
	fs.StringVar(&c.SkillsFile, "skills-file", "", "JSON file listing the skills this spot declares on its agent card beside one per connector: [{id, name, description, tags}]; empty = none")
	fs.StringVar(&c.SkillsJSON, "skills-json", "", "the skills as the JSON itself, for a runtime with no file to read them from (the substrate actor); not with --skills-file")
	fs.StringVar(&c.LLMProvider, "llm-provider", ProviderAnthropic, "the model provider: anthropic or gemini, or none for a spot with no model, whose wake runs --command")
	fs.BoolVar(&c.Fleet, "fleet", false, "substrate, with --llm-provider=none: take the reports of laptops (OTLP) on the listen port, compare each with the state the core holds, ask the decision model about a change and send an event when a laptop needs attention or is well again")
	fs.StringVar(&c.FleetGroup, "fleet-group", "laptops", "the service the laptops of this spot are in the workspace's graph: every event has it as its source and names the laptop, and the spot reports the group's state to the intake")
	fs.StringVar(&c.FleetEventsURL, "fleet-events-url", "", "the event intake the laptop function posts to, with the source's path, for example https://events.example.com/events/laptops/ (required with --fleet). The egress puts the source's token on the request")
	fs.StringVar(&c.FleetDecisionsURL, "fleet-decisions-url", "", "the decision model asked about a laptop's change of state (Gemini Decisions format); empty judges a laptop by its parts, with no model and no tokens")
	fs.StringVar(&c.FleetDecisionsModel, "fleet-decisions-model", "", "the decision model's name; empty takes gemini-decision-1")
	fs.Int64Var(&c.FleetDecisionsDailyTokens, "fleet-decisions-daily-tokens", 1_000_000, "tokens per UTC day the decision model is asked with about laptops; past it a change goes to the core without a verdict. 0 leaves the core's allowance for the workspace as the only cap")
	fs.IntVar(&c.FleetTasksPerDay, "fleet-tasks-per-day", 0, "kept so that 0 still parses: the laptop function starts no task actors and runs no model but the decision model; any other value is refused")
	fs.Float64Var(&c.FleetDegradedShare, "fleet-degraded-share", 0.1, "the share of the laptops reporting (0 to 1) that must need attention before the group is reported degraded; under it the group is ready and each laptop is still its own event; 0 degrades it for one laptop")
	fs.DurationVar(&c.FleetForgetAfter, "fleet-forget-after", 0, "how long a laptop may stay silent before it is no longer counted; 0 for 14 days, never under 10 minutes; a forgotten laptop that reports again is counted again")
	fs.StringVar(&c.FleetClientCA, "fleet-client-ca", "", "the base64 of the PEM of the laptops' certificate authority (required with --fleet)")
	fs.StringVar(&c.LoopProgram, "loop-program", "", "the program with the logic of the loop this spot runs for the core, and its arguments, separated by spaces; it makes the model's questions from the workspace's records and reads the replies")
	fs.StringVar(&c.Command, "command", "", "the program a spot with no model runs on a wake, and its arguments, separated by spaces (required with --llm-provider=none, rejected otherwise)")
	fs.StringVar(&c.LLMAuth, "llm-auth", AuthKey, "how the spot authenticates to the model API: key, federation (anthropic only), vertex, or injected (anthropic only: the spot sends a placeholder key and the egress in front of the API puts the real one on the request)")
	fs.StringVar(&c.LLMBaseURL, "llm-base-url", "", "injected, gateway: the API's URL when it is not https://api.anthropic.com (an in-cluster proxy, the gateway); required with --llm-auth=gateway")
	fs.StringVar(&c.LLMIdentityAudience, "llm-identity-audience", "", "gateway: the audience of the identity token shown to the gateway in front of the model (empty = the core's first)")
	fs.StringVar(&c.MCPGatewayURL, "mcp-gateway-url", "", "the MCP gateway that serves this spot its tools: it knows the spot by the identity token the core signs and lists the tools the spot may call (needs --core-api-url)")
	fs.StringVar(&c.CoreMCPAudience, "core-mcp-audience", "", "the core's MCP (--core-mcp-url) is behind a gateway that knows the spot by its identity token: the audience of the token shown there, in place of the access token (needs --core-api-url)")
	fs.StringVar(&c.MCPGatewayAudience, "mcp-gateway-audience", "", "the audience of the identity token shown to the MCP gateway (required with --mcp-gateway-url)")
	fs.BoolVar(&c.ActorIdentity, "actor-identity", false, "substrate: the gateway and the core know the spot by the token the platform signs for its actor. The spot sends a placeholder bearer on every request, the egress in front of the gateway replaces it, and the spot holds nothing: no key, no certificate, no access token, no identity token. --core-ca-fingerprint is still needed, to verify what the core sends. Not with an enrollment key, --mcp-gateway-audience, --core-mcp-audience or --llm-identity-audience")
	fs.StringVar(&c.MCPGatewayHint, "mcp-gateway-hint", "", "one or two plain sentences for the prompt about the tools the MCP gateway gives")
	fs.StringVar(&c.Runtime, "runtime", RuntimeDeployment, "where the spot runs: deployment (a pod with a websocket to the core) or substrate (an Agent Substrate actor, woken by the core over HTTP; the core's ADR-107)")
	fs.BoolVar(&c.TaskActorMode, "task-actor", false, "substrate: makes this a task actor, an A2A agent the core made for one piece of work. It takes one message/send whose bearer is its task token, confirms the task with the core (--core-api-url), runs it and never joins the core")
	fs.StringVar(&c.Listen, "listen", DefaultListen, "substrate: the address the actor listens on, for /readyz and the core's requests")
	fs.StringVar(&c.AnthropicKeyFile, "anthropic-key-file", "", "file holding the Anthropic API key (required with --llm-provider=anthropic --llm-auth=key, rejected otherwise)")
	fs.StringVar(&c.GeminiKeyFile, "gemini-key-file", "", "file holding the Gemini API key, re-read on every request (required with --llm-provider=gemini --llm-auth=key, rejected otherwise)")
	fs.StringVar(&c.IdentityTokenFile, "anthropic-identity-token-file", "", "federation: file holding the projected identity token (JWT), re-read on every exchange")
	fs.BoolVar(&c.IdentityTokenFromCore, "anthropic-identity-token-from-core", false, "federation on substrate: the identity token is one the core signs for this spot at every exchange (the core's policy spots.identity); in place of --anthropic-identity-token-file")
	fs.StringVar(&c.FederationRuleID, "anthropic-federation-rule-id", "", "federation: the federation rule id (fdrl_...)")
	fs.StringVar(&c.AnthropicOrgID, "anthropic-org-id", "", "federation: the Anthropic organization id")
	fs.StringVar(&c.AnthropicServiceAcctID, "anthropic-service-account-id", "", "federation: the Anthropic service account id (svac_...)")
	fs.StringVar(&c.AnthropicWorkspaceID, "anthropic-workspace-id", "", "federation: workspace id (wrkspc_...); optional when the rule spans one workspace")
	fs.StringVar(&c.VertexProject, "vertex-project", "", "vertex: the Google Cloud project that serves the model (required with --llm-auth=vertex)")
	fs.StringVar(&c.VertexRegion, "vertex-region", "global", "vertex: the region, or global (the Vertex AI location, for either provider)")
	fs.StringVar(&c.StateDir, "state-dir", DefaultStateDir, "directory for the supervisor's own files: token usage, room cursors, status, and with --core-ca-fingerprint the identity (losing that means the core must approve the spot again)")
	fs.StringVar(&c.Model, "model", "", "the model id (on Vertex AI too, with no prefix); default claude-opus-5-5 for anthropic, gemini-3-flash-preview for gemini")
	fs.StringVar(&c.Effort, "effort", DefaultEffort, "how much effort the model puts into a step: low, medium, high, xhigh or max")
	fs.DurationVar(&c.MinWake, "min-wake", 2*time.Minute, "floor for the agent's own wake-up schedule")
	fs.DurationVar(&c.MaxWake, "max-wake", 2*time.Hour, "ceiling for the agent's own wake-up schedule")
	fs.IntVar(&c.MaxSteps, "max-steps", 40, "cap on model requests per wake")
	fs.IntVar(&c.MaxToolCalls, "max-tool-calls", 20, "cap on tool calls per wake; past it the model is told to wrap up")
	fs.Int64Var(&c.MaxTurnTokens, "max-turn-tokens", 150000, "cap on billable tokens (input without cache reads, output, cache writes) per wake; past it the model is told to wrap up. 0 = none")
	fs.BoolVar(&c.RecallFirst, "recall-first", true, "hold every tool but the memory and room reads until the spot has searched its notes in the wake")
	fs.StringVar(&c.InstructionCell, "instruction-cell", "loop-spot", "id of the core's memory cell (kind spot_system_identity) that holds the system prompt; read once at start")
	fs.BoolVar(&c.PostGate, "post-gate", true, "hold say_in_workspace and comment_on_issue until the spot has read the core's memory about its subject and written a note in the wake")
	fs.BoolVar(&c.FenceResults, "fence-results", true, "wrap every core and connector tool result in a data tag with a random id, so text from outside is marked as data and cannot close the tag")
	fs.DurationVar(&c.TurnTimeout, "turn-timeout", 20*time.Minute, "wall-clock cap per wake")
	fs.DurationVar(&c.ToolTimeout, "tool-timeout", 60*time.Second, "cap on one tool call; past it the model gets an error result")
	fs.IntVar(&c.ToolResultMax, "tool-result-max-bytes", 12288, "cap on the bytes of one tool result the model sees; a longer one is cut and says so")
	fs.Int64Var(&c.HourlyTokenCeil, "hourly-token-ceiling", 600_000, "tokens in any rolling hour after which no wake starts until the hour has room again; 0 disables the ceiling")
	fs.BoolVar(&c.SkipQuietWakes, "skip-quiet-wakes", true, "end a startup or timer wake without a model call when it has no facts and the core shows no open issue (a wake a person or the agent asked for still runs), and a timer wake that follows one whose turn only read the room")
	fs.Int64Var(&c.DailyTokenCeil, "daily-token-ceiling", 2_000_000, "tokens per UTC day after which no wake starts; 0 disables the ceiling")
	fs.DurationVar(&c.PollInterval, "poll-interval", 30*time.Second, "how often the core is polled for edges between turns; with --core-api-url only while the trigger stream is down")
	fs.DurationVar(&c.EdgeCooldown, "edge-cooldown", time.Minute, "minimum gap between the end of a turn and an edge wake")
	fs.DurationVar(&c.ChatBatch, "chat-batch", 10*time.Minute, "how long a room message that does not name the spot waits before it wakes a turn; 0 wakes at once")
	fs.BoolVar(&c.NotesOnly, "notes-only", false, "the model gets one tool, search_memory over its own notes, and nothing else (no core, connector or ego tools, no schedule_next or finish); the supervisor schedules the next wake")
	fs.BoolVar(&c.FastLane, "fast-lane", true, "while a long turn runs, a person's message and a wake the spot promised run in a second, short turn of their own; false = the message is handed to the running turn")
	fs.IntVar(&c.FastMaxToolCalls, "fast-max-tool-calls", 8, "cap on tool calls in a fast-lane turn")
	fs.Int64Var(&c.FastMaxTurnTokens, "fast-max-turn-tokens", 120000, "cap on billable tokens in a fast-lane turn")
	fs.IntVar(&c.MaxTasks, "max-tasks", 3, "how many tasks the agent may run at once (start_task: each a turn of its own beside the others, with the usual caps); 0 takes the tool away. Up to 10 more wait for a place")
	fs.BoolVar(&c.IssueWakes, "issue-wakes", true, "a change of the core's issues wakes the spot early; false = it waits for the next scheduled wake, and only a person's message wakes it early")
	fs.IntVar(&c.MaxEdgeWakesHr, "max-edge-wakes-per-hour", 12, "cap on early wakes (edges, messages) per hour; past it edges wait for the scheduled wake; 0 = no cap")
	fs.StringVar(&c.LogLevel, "log-level", "info", "debug, info, warn or error")
	fs.StringVar(&c.OtelEndpoint, "otel-endpoint", "", "OTLP/HTTP endpoint for the spot's traces (for example http://ego.<ns>.svc:4318); empty turns telemetry off")
	fs.BoolVar(&c.OtelTokenInjected, "otel-token-injected", false, "substrate: send a placeholder bearer to --otel-endpoint and --ego-mcp-url, which the egress in front of them replaces with the sender token from a Secret; not with --otel-token-file")
	fs.StringVar(&c.OtelTokenFile, "otel-token-file", "", "file holding the sender's bearer token for --otel-endpoint")
	fs.StringVar(&c.CoreTools, "core-tools", "curated", "curated: the core tools the loop names, destructive ones refused by name; all: every core tool the core offers, bounded by the core Role")
	fs.StringVar(&c.EgoMCPURL, "ego-mcp-url", "", "ego's MCP endpoint (for example http://ego.<ns>.svc:8001/mcp), read with the --otel-token-file token; empty = no ego tools")
	fs.StringVar(&c.OtelTenant, "otel-tenant", "", "the tenant label the spot's traces carry in ego (letters, digits, dots, dashes, underscores); default the spot's name, so each spot is its own tenant")
	fs.StringVar(&c.OtelTenantAttr, "otel-tenant-attr", "triage.tenant", "the span attribute ego reads the tenant label from (ego's --usage-tenant-attr)")
	fs.StringVar(&c.OtelTenantName, "otel-tenant-name", "", "the display name ego shows for the tenant (ego.tenant.name, at most 80 characters); default the label")
	fs.BoolVar(&c.OtelContent, "otel-content", true, "put the turn's content on the trace spans: the prompts, the answers, the tool arguments and results, which the receiver needs to evaluate a turn; --otel-content=false leaves names, timings and token counts only")
	fs.BoolVar(&c.LogContent, "log-content", false, "let debug logs carry message, issue, tool input and model text; off, no log line carries any")
	fs.StringVar(&c.HeartbeatID, "heartbeat-id", "", "memory cell id of the heartbeat; default system2-heartbeat-<tenant>")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	c.applyDefaults()
	var cerr error
	if c.ConnectorsFile != "" && c.ConnectorsJSON != "" {
		return c, errors.Join(errors.New("--connectors-file and --connectors-json cannot both be given"), c.Validate())
	}
	if c.ConnectorsJSON != "" {
		c.Connectors, cerr = ParseConnectors(c.ConnectorsJSON)
	} else {
		c.Connectors, cerr = LoadConnectors(c.ConnectorsFile)
	}
	if cerr != nil {
		return c, errors.Join(cerr, c.Validate())
	}
	if c.SkillsFile != "" && c.SkillsJSON != "" {
		return c, errors.Join(errSkillsTwice, c.Validate())
	}
	if c.SkillsJSON != "" {
		c.Skills, cerr = ParseSkills(c.SkillsJSON)
	} else {
		c.Skills, cerr = LoadSkills(c.SkillsFile)
	}
	if cerr != nil {
		return c, errors.Join(cerr, c.Validate())
	}
	return c, c.Validate()
}

// otelLabel is what ego accepts as a tenant label and what an attribute name
// may be made of.
var (
	caFingerprint = regexp.MustCompile(`^SHA256:[0-9a-f]{64}$`)
	// spotName is the name a certificate can carry: lowercase DNS characters.
	spotName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
)

// validateCertificateIdentity checks the settings of the certificate identity.
func (c Config) validateCertificateIdentity() []error {
	var errs []error
	if !caFingerprint.MatchString(c.CoreCAFingerprint) {
		errs = append(errs, errors.New("--core-ca-fingerprint must look like SHA256:<64 lowercase hex characters>"))
	}
	if c.CoreTokenFile != "" {
		errs = append(errs, errors.New("--core-token-file cannot be set with --core-ca-fingerprint: the token file is the identity's own"))
	}
	if c.CoreAPIURL == "" {
		errs = append(errs, errors.New("--core-api-url is required with --core-ca-fingerprint: the spot joins over the core's websocket"))
	}
	if !spotName.MatchString(c.Name) {
		errs = append(errs, fmt.Errorf("the spot name %q cannot be in a certificate: lowercase letters, digits and dashes, at most 40", c.Name))
	}
	return errs
}

// validateRuntime checks the runtime. A substrate actor holds no credential
// for the model (the egress does), joins the core by certificate, and listens
// for the core's requests instead of holding a stream.
func (c Config) validateRuntime() []error {
	switch c.Runtime {
	case RuntimeDeployment:
		if c.LLMAuth == AuthInjected && c.LLMBaseURL == "" {
			// Nothing in front of api.anthropic.com would replace the placeholder.
			return []error{errors.New("--llm-auth=injected outside --runtime=substrate needs --llm-base-url: the proxy that puts the key on the request")}
		}
		return nil
	case RuntimeSubstrate:
		var errs []error
		if c.LLMProvider != ProviderNone && c.LLMAuth != AuthInjected && c.LLMAuth != AuthGateway && (c.LLMAuth != AuthFederation || !c.IdentityTokenFromCore) {
			errs = append(errs, errors.New("--runtime=substrate needs --llm-auth=gateway, --llm-auth=injected, or --llm-auth=federation with --anthropic-identity-token-from-core: an actor holds no model credential"))
		}
		if c.CoreCAFingerprint == "" && !c.TaskActor() {
			errs = append(errs, errors.New("--runtime=substrate needs --core-ca-fingerprint: an actor joins the core by certificate"))
		}
		if c.CoreAPIURL == "" {
			errs = append(errs, errors.New("--runtime=substrate needs --core-api-url: the actor's link to the core is HTTP requests to it"))
		}
		if strings.TrimSpace(c.Listen) == "" {
			errs = append(errs, errors.New("--runtime=substrate needs --listen"))
		}
		return errs
	}
	return []error{fmt.Errorf("--runtime %q is not one of deployment, substrate", c.Runtime)}
}

// TaskActor reports whether this process is an actor made for one task.
func (c Config) TaskActor() bool { return c.TaskActorMode }

// Substrate reports whether the spot runs as a substrate actor.
func (c Config) Substrate() bool { return c.Runtime == RuntimeSubstrate }

// CertificateIdentity reports whether the spot joins the core by certificate.
func (c Config) CertificateIdentity() bool { return c.CoreCAFingerprint != "" }

var otelLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.Model) == "" {
		switch c.LLMProvider {
		case ProviderAnthropic:
			c.Model = DefaultAnthropicModel
		case ProviderGemini:
			c.Model = DefaultGeminiModel
		case ProviderNone:
			c.Model = ProviderNone
		}
	}
	if c.LLMProvider == ProviderNone {
		// One command at a time: no second lane and no tasks beside it.
		c.FastLane, c.MaxTasks = false, 0
	}
	if c.Name == "" && c.Tenant != "" {
		c.Name = c.Tenant + "-spot"
	}
	if c.HeartbeatID == "" && c.Tenant != "" {
		c.HeartbeatID = "system2-heartbeat-" + c.Tenant
	}
	if c.Runtime == RuntimeSubstrate {
		// An actor is suspended when it is idle, and nothing it holds in memory
		// or waits for in a timer survives: an edge or a message is acted on at
		// once, the core's next wake reads whatever the cap left.
		c.EdgeCooldown, c.ChatBatch = 0, 0
	}
	if c.OtelTokenInjected && c.OtelTokenFile == "" {
		c.OtelTokenFile = injected.File
	}
	if c.OtelTenant == "" {
		c.OtelTenant = c.Name
	}
	if c.OtelTenantName == "" {
		c.OtelTenantName = c.OtelTenant
	}
}

// Validate checks the values that have no safe default.
func (c *Config) Validate() error {
	var errs []error
	req := func(v, flagName string) {
		if strings.TrimSpace(v) == "" {
			errs = append(errs, fmt.Errorf("--%s is required", flagName))
		}
	}
	req(c.Tenant, "tenant")
	if c.OtelEndpoint != "" && !strings.HasPrefix(c.OtelEndpoint, "http://") && !strings.HasPrefix(c.OtelEndpoint, "https://") {
		errs = append(errs, errors.New("--otel-endpoint must be an http:// or https:// URL"))
	}
	if c.CoreTools != "curated" && c.CoreTools != "all" {
		errs = append(errs, errors.New("--core-tools is curated or all"))
	}
	if c.EgoMCPURL != "" && c.OtelTokenFile == "" {
		// An actor holds no token file: it sends a placeholder bearer and the
		// egress policy replaces it, which it does only on a header that is there.
		if c.Substrate() {
			errs = append(errs, errors.New("--ego-mcp-url needs --otel-token-injected in --runtime=substrate: the egress replaces a bearer the spot sends, it adds none"))
		} else {
			errs = append(errs, errors.New("--ego-mcp-url needs --otel-token-file, the sender token ego checks"))
		}
	}
	if c.EgoMCPURL != "" && !strings.HasPrefix(c.EgoMCPURL, "http://") && !strings.HasPrefix(c.EgoMCPURL, "https://") {
		errs = append(errs, errors.New("--ego-mcp-url must be an http:// or https:// URL"))
	}
	if c.OtelEndpoint == "" && c.OtelTokenFile != "" {
		errs = append(errs, errors.New("--otel-token-file needs --otel-endpoint"))
	}
	if c.OtelTokenInjected && (!c.Substrate() || c.OtelTokenFile != injected.File) {
		errs = append(errs, errors.New("--otel-token-injected needs --runtime=substrate and not --otel-token-file"))
	}
	for _, cn := range c.Connectors {
		if cn.Auth == ConnectorAuthInjected && !c.Substrate() {
			errs = append(errs, fmt.Errorf("connector %q: auth injected needs --runtime=substrate: only the egress of an actor replaces the placeholder", cn.Name))
		}
	}
	if c.LLMIdentityAudience != "" && c.LLMAuth != AuthGateway {
		errs = append(errs, errors.New("--llm-identity-audience only applies with --llm-auth=gateway"))
	}
	switch {
	case c.MCPGatewayURL == "":
		if c.MCPGatewayAudience != "" || c.MCPGatewayHint != "" {
			errs = append(errs, errors.New("--mcp-gateway-audience and --mcp-gateway-hint need --mcp-gateway-url"))
		}
	case !strings.HasPrefix(c.MCPGatewayURL, "http://") && !strings.HasPrefix(c.MCPGatewayURL, "https://"):
		errs = append(errs, errors.New("--mcp-gateway-url must be an http:// or https:// URL"))
	case c.MCPGatewayAudience == "" && !c.ActorIdentity:
		errs = append(errs, errors.New("--mcp-gateway-url needs --mcp-gateway-audience: the gateway takes only a token made for it"))
	case c.CoreAPIURL == "" && !c.ActorIdentity:
		errs = append(errs, errors.New("--mcp-gateway-url needs --core-api-url: the core signs the token the gateway knows the spot by"))
	}
	if c.CoreMCPAudience != "" && c.CoreAPIURL == "" {
		errs = append(errs, errors.New("--core-mcp-audience needs --core-api-url: the core signs the token the gateway knows the spot by"))
	}
	if c.ActorIdentity {
		// The platform signs for an actor and for nothing else, and one token
		// is the whole of what the gateway is shown.
		if !c.Substrate() {
			errs = append(errs, errors.New("--actor-identity needs --runtime=substrate: only the egress of an actor puts the platform's token on a request"))
		}
		if c.MCPGatewayAudience != "" || c.CoreMCPAudience != "" || c.LLMIdentityAudience != "" {
			errs = append(errs, errors.New("--actor-identity takes no --mcp-gateway-audience, --core-mcp-audience or --llm-identity-audience: the spot shows the gateway no identity token of the core"))
		}
		if c.EnrollKeyInjected || c.EnrollKeyFile != "" {
			errs = append(errs, errors.New("--actor-identity takes no enrollment key: the spot joins nothing, the core knows its actor by the platform's token"))
		}
		if c.LLMProvider == ProviderAnthropic && c.LLMAuth != AuthGateway {
			errs = append(errs, errors.New("--actor-identity needs --llm-auth=gateway: the gateway holds the model's credential"))
		}
	}
	if (c.MCPGatewayURL != "" || c.LLMAuth == AuthGateway || c.CoreMCPAudience != "") && !c.ActorIdentity && !c.CertificateIdentity() && !c.TaskActor() {
		errs = append(errs, errors.New("a gateway (--mcp-gateway-url, --llm-auth=gateway, --core-mcp-audience) needs a spot that joins the core by certificate: the core signs an identity token only for one it knows that way"))
	}
	if c.MCPGatewayURL != "" {
		for _, cn := range c.Connectors {
			if cn.Name == MCPGatewayServer {
				errs = append(errs, fmt.Errorf("connector %q: the name is the MCP gateway's when --mcp-gateway-url is given", cn.Name))
			}
		}
	}
	if c.CoreAPIURL != "" && !strings.HasPrefix(c.CoreAPIURL, "http://") && !strings.HasPrefix(c.CoreAPIURL, "https://") {
		errs = append(errs, errors.New("--core-api-url must be an http:// or https:// URL"))
	}
	req(c.CoreMCPURL, "core-mcp-url")
	if c.EnrollKeyFile != "" && c.CoreCAFingerprint == "" {
		errs = append(errs, errors.New("--enroll-key-file needs --core-ca-fingerprint"))
	}
	if c.EnrollKeyInjected && (!c.Substrate() || c.EnrollKeyFile != "") {
		errs = append(errs, errors.New("--enroll-key-injected needs --runtime=substrate and not --enroll-key-file"))
	}
	switch {
	case c.TaskActor():
		// A task actor does not join: its token comes with its one request and is
		// kept in a file of its own, outside the state directory.
		if !c.Substrate() {
			errs = append(errs, errors.New("--task-actor needs --runtime=substrate"))
		}
		if c.CoreAPIURL == "" {
			errs = append(errs, errors.New("--task-actor needs --core-api-url: the actor confirms its task with the core there"))
		}
		if c.CoreTokenFile == "" {
			c.CoreTokenFile = filepath.Join(os.TempDir(), "loop-spot-task-token")
		}
	case c.CoreCAFingerprint != "":
		errs = append(errs, c.validateCertificateIdentity()...)
		if c.IdentityDir == "" {
			c.IdentityDir = filepath.Join(c.StateDir, "identity")
		}
		c.CoreTokenFile = filepath.Join(c.IdentityDir, "token")
	default:
		req(c.CoreTokenFile, "core-token-file")
	}
	federation := map[string]string{
		"anthropic-identity-token-file": c.IdentityTokenFile, "anthropic-federation-rule-id": c.FederationRuleID,
		"anthropic-org-id": c.AnthropicOrgID, "anthropic-service-account-id": c.AnthropicServiceAcctID,
		"anthropic-workspace-id": c.AnthropicWorkspaceID,
	}
	only := func(mode string, flags map[string]string) {
		for flagName, v := range flags {
			if v != "" {
				errs = append(errs, fmt.Errorf("--%s only applies with --llm-auth=%s", flagName, mode))
			}
		}
	}
	if c.IdentityTokenFromCore && (c.LLMProvider != ProviderAnthropic || c.LLMAuth != AuthFederation) {
		errs = append(errs, errors.New("--anthropic-identity-token-from-core only applies with --llm-provider=anthropic --llm-auth=federation"))
	}
	switch c.LLMProvider {
	case ProviderAnthropic:
		if c.GeminiKeyFile != "" {
			errs = append(errs, errors.New("--gemini-key-file only applies with --llm-provider=gemini"))
		}
		switch c.LLMAuth {
		case AuthKey:
			req(c.AnthropicKeyFile, "anthropic-key-file")
			only(AuthFederation, federation)
			only(AuthVertex, map[string]string{"vertex-project": c.VertexProject})
		case AuthFederation:
			if c.AnthropicKeyFile != "" {
				errs = append(errs, errors.New("--anthropic-key-file must not be given with --llm-auth=federation: the key would shadow federation"))
			}
			only(AuthVertex, map[string]string{"vertex-project": c.VertexProject})
			switch {
			case c.IdentityTokenFromCore && c.IdentityTokenFile != "":
				errs = append(errs, errors.New("--anthropic-identity-token-from-core and --anthropic-identity-token-file are two sources of one token: give one"))
			case c.IdentityTokenFromCore && c.Runtime != RuntimeSubstrate:
				errs = append(errs, errors.New("--anthropic-identity-token-from-core only applies with --runtime=substrate: the token is asked over the actor's link"))
			case !c.IdentityTokenFromCore:
				req(c.IdentityTokenFile, "anthropic-identity-token-file")
			}
			req(c.FederationRuleID, "anthropic-federation-rule-id")
			req(c.AnthropicOrgID, "anthropic-org-id")
			req(c.AnthropicServiceAcctID, "anthropic-service-account-id")
			for flagName, v := range map[string]string{
				"anthropic-federation-rule-id": c.FederationRuleID, "anthropic-org-id": c.AnthropicOrgID,
				"anthropic-service-account-id": c.AnthropicServiceAcctID, "anthropic-workspace-id": c.AnthropicWorkspaceID,
			} {
				if strings.ContainsAny(v, " \t\n/\\") {
					errs = append(errs, fmt.Errorf("--%s must not contain spaces or slashes", flagName))
				}
			}
		case AuthVertex:
			if c.AnthropicKeyFile != "" {
				errs = append(errs, errors.New("--anthropic-key-file only applies with --llm-auth=key"))
			}
			only(AuthFederation, federation)
			req(c.VertexProject, "vertex-project")
			req(c.VertexRegion, "vertex-region")
		case AuthInjected:
			if c.AnthropicKeyFile != "" {
				errs = append(errs, errors.New("--anthropic-key-file must not be given with --llm-auth=injected: the spot holds no key"))
			}
			only(AuthFederation, federation)
			only(AuthVertex, map[string]string{"vertex-project": c.VertexProject})
		case AuthGateway:
			if c.AnthropicKeyFile != "" {
				errs = append(errs, errors.New("--anthropic-key-file must not be given with --llm-auth=gateway: the gateway holds the model's credential"))
			}
			only(AuthFederation, federation)
			req(c.LLMBaseURL, "llm-base-url")
			if !c.ActorIdentity {
				req(c.CoreAPIURL, "core-api-url")
			}
			only(AuthVertex, map[string]string{"vertex-project": c.VertexProject})
		default:
			errs = append(errs, fmt.Errorf("--llm-auth %q is not one of key, federation, vertex, injected, gateway", c.LLMAuth))
		}
	case ProviderGemini:
		anthropic := map[string]string{"anthropic-key-file": c.AnthropicKeyFile}
		for k, v := range federation {
			anthropic[k] = v
		}
		for flagName, v := range anthropic {
			if v != "" {
				errs = append(errs, fmt.Errorf("--%s only applies with --llm-provider=anthropic", flagName))
			}
		}
		switch c.LLMAuth {
		case AuthKey:
			req(c.GeminiKeyFile, "gemini-key-file")
			only(AuthVertex, map[string]string{"vertex-project": c.VertexProject})
		case AuthVertex:
			if c.GeminiKeyFile != "" {
				errs = append(errs, errors.New("--gemini-key-file only applies with --llm-auth=key"))
			}
			req(c.VertexProject, "vertex-project")
			req(c.VertexRegion, "vertex-region")
		case AuthGateway:
			// The gateway signs in to Vertex AI: the spot only names where the
			// model is served and shows its own identity at the gateway.
			if c.GeminiKeyFile != "" {
				errs = append(errs, errors.New("--gemini-key-file must not be given with --llm-auth=gateway: the gateway holds the model's credential"))
			}
			req(c.LLMBaseURL, "llm-base-url")
			req(c.VertexProject, "vertex-project")
			req(c.VertexRegion, "vertex-region")
		case AuthFederation, AuthInjected:
			errs = append(errs, fmt.Errorf("--llm-auth=%s is an Anthropic auth mode: use key, vertex or gateway with --llm-provider=gemini", c.LLMAuth))
		default:
			errs = append(errs, fmt.Errorf("--llm-auth %q is not one of key, vertex, gateway", c.LLMAuth))
		}
	case ProviderNone:
		if len(strings.Fields(c.Command)) == 0 && !c.Fleet {
			errs = append(errs, errors.New("--llm-provider=none needs --command (what the spot runs on a wake) or --fleet"))
		}
	default:
		errs = append(errs, fmt.Errorf("--llm-provider %q is not one of anthropic, gemini, none", c.LLMProvider))
	}
	if c.FleetDecisionsDailyTokens < 0 {
		errs = append(errs, errors.New("--fleet-decisions-daily-tokens must not be negative"))
	}
	if c.FleetTasksPerDay != 0 {
		errs = append(errs, errors.New("--fleet-tasks-per-day must be 0: the laptop function starts no task actors"))
	}
	if c.Fleet && (c.LLMProvider != ProviderNone || !c.Substrate() || c.FleetClientCA == "" || c.FleetEventsURL == "") {
		errs = append(errs, errors.New("--fleet goes with --llm-provider=none, --runtime=substrate, --fleet-client-ca and --fleet-events-url"))
	}
	if c.LoopProgram != "" && (c.LLMProvider == ProviderNone || c.MaxTasks > 0 || c.FastLane) {
		errs = append(errs, errors.New("--loop-program needs a model, and goes with neither tasks (--max-tasks=0) nor --fast-lane"))
	}
	if c.Command != "" && c.LLMProvider != ProviderNone {
		errs = append(errs, errors.New("--command only applies with --llm-provider=none"))
	}
	if c.LLMBaseURL != "" {
		if c.LLMAuth != AuthInjected && c.LLMAuth != AuthGateway {
			errs = append(errs, errors.New("--llm-base-url only applies with --llm-auth=injected or gateway"))
		} else if !strings.HasPrefix(c.LLMBaseURL, "http://") && !strings.HasPrefix(c.LLMBaseURL, "https://") {
			errs = append(errs, errors.New("--llm-base-url must be an http:// or https:// URL"))
		}
	}
	errs = append(errs, c.validateRuntime()...)
	req(c.Model, "model")
	switch c.Effort {
	case "low", "medium", "high", "xhigh", "max":
	default:
		errs = append(errs, fmt.Errorf("--effort %q is not one of low, medium, high, xhigh, max", c.Effort))
	}
	if c.OtelEndpoint != "" {
		// ego keys a tenant by sender/label and uses the label in grants, which
		// split on spaces, commas and bars; a name it cannot take it drops silently.
		if !otelLabel.MatchString(c.OtelTenant) {
			errs = append(errs, fmt.Errorf("--otel-tenant %q must be letters, digits, dots, dashes or underscores", c.OtelTenant))
		}
		if !otelLabel.MatchString(c.OtelTenantAttr) {
			errs = append(errs, fmt.Errorf("--otel-tenant-attr %q is not an attribute name", c.OtelTenantAttr))
		}
		if n := c.OtelTenantName; len([]rune(n)) > 80 || strings.TrimSpace(n) != n || strings.ContainsFunc(n, unicode.IsControl) || strings.ContainsAny(n, ",=") {
			errs = append(errs, fmt.Errorf("--otel-tenant-name must be at most 80 characters, trimmed, with no control characters, commas or equals signs"))
		}
	}
	req(c.StateDir, "state-dir")
	if c.MaxTasks < 0 || c.MaxTasks > 10 {
		errs = append(errs, errors.New("--max-tasks is between 0 and 10"))
	}
	if c.MinWake <= 0 {
		errs = append(errs, errors.New("--min-wake must be positive"))
	}
	if c.MaxWake < c.MinWake {
		errs = append(errs, errors.New("--max-wake must be at least --min-wake"))
	}
	if c.MaxSteps < 1 {
		errs = append(errs, errors.New("--max-steps must be at least 1"))
	}
	if c.MaxToolCalls < 1 {
		errs = append(errs, errors.New("--max-tool-calls must be at least 1"))
	}
	if strings.TrimSpace(c.InstructionCell) == "" {
		errs = append(errs, errors.New("--instruction-cell is required: the id of the core's memory cell that holds the system prompt"))
	}
	if c.MaxTurnTokens < 0 {
		errs = append(errs, errors.New("--max-turn-tokens must not be negative"))
	}
	if c.ToolTimeout <= 0 {
		errs = append(errs, errors.New("--tool-timeout must be positive"))
	}
	if c.ToolResultMax < 1 {
		errs = append(errs, errors.New("--tool-result-max-bytes must be at least 1"))
	}
	if c.TurnTimeout <= 0 {
		errs = append(errs, errors.New("--turn-timeout must be positive"))
	}
	if c.PollInterval <= 0 {
		errs = append(errs, errors.New("--poll-interval must be positive"))
	}
	if c.ChatBatch < 0 || c.MaxEdgeWakesHr < 0 {
		errs = append(errs, errors.New("--chat-batch and --max-edge-wakes-per-hour cannot be negative"))
	}
	if c.HourlyTokenCeil < 0 {
		errs = append(errs, errors.New("--hourly-token-ceiling must not be negative"))
	}
	if c.DailyTokenCeil < 0 {
		errs = append(errs, errors.New("--daily-token-ceiling must not be negative"))
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("--log-level %q is not one of debug, info, warn, error", c.LogLevel))
	}
	if strings.ContainsAny(c.Tenant, " /\\\n\t") {
		errs = append(errs, errors.New("--tenant must not contain spaces or slashes"))
	}
	return errors.Join(errs...)
}
