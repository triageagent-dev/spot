package personal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/triageagent-dev/spot/internal/events"
)

// maxEvent bounds the body of an event.
const maxEvent = 16 << 10

// event takes one event for the person this spot works for. The answer says what is
// done with it; on "tell" the caller starts a turn with the words it carries.
func (s *Server) event(w http.ResponseWriter, r *http.Request) {
	var e events.Event
	if err := json.NewDecoder(io.LimitReader(r.Body, maxEvent)).Decode(&e); err != nil {
		refuse(w, http.StatusBadRequest, "the event does not read")
		return
	}
	out, err := s.events.Take(r.Context(), e)
	if errors.Is(err, events.ErrBad) {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.o.Log.Error("event", "err", err)
		refuse(w, http.StatusInternalServerError, "the event could not be kept")
		return
	}
	// What it says is the person's: only what was done with it is logged.
	calls := int64(0)
	if m, ok := s.o.Events.(interface{ Cost() (int64, int64, int64) }); ok {
		calls, _, _ = m.Cost()
	}
	s.o.Log.Info("event", "do", out.Do, "why", out.Why, "likely", out.Likely, "reported", out.Report != nil, "asked", calls)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// known is what the spot knows from events, as a part of its instructions.
func (s *Server) known() string {
	if s.events == nil {
		return ""
	}
	if b := s.events.Brief(); b != "" {
		return "\n\n" + b
	}
	return ""
}

// eventTools let the person say what they do not want to hear of.
func (s *Server) eventTools(m *server.MCPServer) {
	m.AddTool(mcp.NewTool("quiet_events",
		mcp.WithDescription("Stops (or with quiet=false starts again) messages to the person about something that sends you events, when they ask for that. You still know how it stands."),
		mcp.WithString("subject", mcp.Required(), mcp.Description("What it is about, as you were told it, for example \"laptop studio\"")),
		mcp.WithString("topic", mcp.Description("One side of it, for example \"disk\"; leave it out for all of it")),
		mcp.WithBoolean("quiet", mcp.Description("false to tell of it again"))),
		func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			on := r.GetBool("quiet", true)
			if err := s.events.SetQuiet(r.GetString("subject", ""), r.GetString("topic", ""), on); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if on {
				return mcp.NewToolResultText("Done: the person is not told of it."), nil
			}
			return mcp.NewToolResultText("Done: the person is told of it again."), nil
		})
}
