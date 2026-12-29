package tools

// CoreTools is the core's tools the loop needs: the ones the instruction
// names, the read-only situation and memory tools, and the speech tools.
// Everything else the core offers is not given to the model, and the tools in
// CoreToolsDenied are refused by name even when they are also in the list.
// With --core-tools all neither list applies: the core's Role is the bound.
var CoreTools = []string{
	"get_tenant_situation", "get_tenant_health", "get_tenant_goals",
	"list_open_issues", "list_issues", "get_issue_detail", "get_recent_events",
	"search_memory", "search_corpus", "get_memory_context", "get_memory_items", "get_memory_cell",
	"get_service_analytics", "get_service_prediction",
	"inspect_service", "list_services", "list_applications", "list_pattern_proposals", "verify_hypothesis",
	"comment_on_issue", "upsert_memory_item", "supersede_memory_item", "refute_memory_item",
	"recognize_pattern", "link_pattern",
	"say_in_workspace", "read_workspace_room", "read_workspace_file", "set_spot_status",
	// A loop's spot takes its pass and hands it back; the core refuses both to
	// any other spot.
	"get_loop_pass", "finish_loop_pass",
	// The RSI loop's spot runs its whole pass with these; the core refuses them
	// to any other spot.
	"get_rsi_evidence", "get_rsi_state", "propose_policy_change", "revert_policy_change", "propose_pattern",
}

// CoreToolsDenied are the core's tools the spot must never call: they close,
// forget or re-rate issues, change tenant settings, drive the core's own
// loops, or send test traffic. The instruction says so too, but a name the
// tool layer refuses is what holds under an injected instruction.
var CoreToolsDenied = []string{
	"resolve_issue", "forget_issue", "update_issue_severity", "link_issues",
	"set_tenant_goals", "emit_event", "classify_event", "decide_event", "guardrail_event",
	"test_notify", "test_push", "approve_pattern",
	"expire_memory_item", "consolidate_memory",
	"build_memory", "build_knowledge", "build_rca",
}

// EgoTools is the ego tools the spot may call: the ones that read sessions,
// threads, its own ego score (get_ego_score, get_ego_tools, get_ego_errors:
// how its turns and tools did), token usage, quality and findings.
// Corrections, labels, role bindings and running the findings loop are not
// here.
var EgoTools = []string{
	"list_metrics", "list_sessions", "list_threads", "summarize_session", "explain_session", "get_session_spans",
	"get_ego_score", "get_ego_tools", "get_ego_errors", "list_runs", "get_run_results", "get_usage", "get_quality", "explain_regression", "get_findings", "list_corrections",
}

// RecallTools are the core tools a turn may call before it has searched its
// notes (with RecallFirst): they read memory and the room, which is how the
// spot finds out what it was told. Every other tool, the cluster's and the
// ones that post or write, waits for a search_memory that succeeded. The ego
// server's tools read only and are never held back.
var RecallTools = []string{
	"search_memory", "get_memory_items", "get_memory_context", "get_memory_cell",
	"read_workspace_room", "set_workspace_typing", "set_spot_status",
	// A pass is its own material: it does not wait for a search of the notes.
	"get_loop_pass", "finish_loop_pass",
	// Nor do the tools of the RSI pass, which the core bounds itself.
	"get_rsi_evidence", "get_rsi_state", "propose_policy_change", "revert_policy_change", "propose_pattern",
}

// HoldTools are the only core tools a turn has when a standing rule says to
// check nothing until asked and a person has just written (see
// Registry.Limit): the notes, the room, a post and the status line. No
// situation, issue or cluster reads; those wait for a wake the spot schedules.
var HoldTools = []string{
	"search_memory", "get_memory_context", "get_memory_items", "get_memory_cell",
	"read_workspace_room", "say_in_workspace", "set_workspace_typing", "set_spot_status",
	"upsert_memory_item", "supersede_memory_item",
}

// PostTools are the core tools that put words where people read them. With
// PostGate a turn may call them only after a ContextTools call and a NoteTools
// call succeeded in it.
var (
	PostTools    = []string{"say_in_workspace", "comment_on_issue"}
	ContextTools = []string{"get_memory_context", "get_memory_items"}
	NoteTools    = []string{"upsert_memory_item", "supersede_memory_item"}
)

// Server names. A tool is offered to the model as <server>__<tool>.
const (
	CoreServer = "core"
	EgoServer  = "ego"
	// Sep separates the server name from the tool name.
	Sep = "__"
)

// Built-in tool names.
const (
	ScheduleNext = "schedule_next"
	Finish       = "finish"
	StartTask    = "start_task"
)

// upsertMemoryItem is the core tool that writes a memory item. SpotTagPrefix
// starts the tag the spot's items carry: spot:<name>.
const (
	upsertMemoryItem = "upsert_memory_item"
	searchMemory     = "search_memory"
	SpotTagPrefix    = "spot:"
)
