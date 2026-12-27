// Package mcptools is the spot's client for the MCP servers it uses as tool
// sources: the core, ego and the connectors. It speaks streamable HTTP with
// github.com/mark3labs/mcp-go and sends the requests it needs as raw JSON-RPC,
// so a tool's schema reaches the model exactly as the server wrote it, and a
// schema the typed client cannot parse (a JSON Schema "type" that is a list)
// still lists and still calls.
package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/triageagent-dev/spot/internal/tracectx"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/triageagent-dev/spot/internal/injected"
)

// Tool is one tool a server offers.
type Tool struct {
	Name        string
	Description string
	// InputSchema is the tool's JSON schema as the server sent it.
	InputSchema json.RawMessage
	// ReadOnly says that the server marks the tool as one that changes nothing.
	ReadOnly bool
}

// Result is what a tool call returned.
type Result struct {
	// Text is the text blocks of the result joined by newlines; a block that is
	// not text becomes a one-line placeholder.
	Text    string
	IsError bool
}

// Conn is one initialized MCP session.
type Conn struct {
	cl     *client.Client
	nextID atomic.Int64
}

// Connect opens a session with the server at url. If tokenFile is not empty its
// content is sent as a bearer token, read again on every request, so a rotated
// Secret is picked up without a restart. A connector carries no token: it holds
// its own credentials. httpTimeout bounds each HTTP request.
func Connect(ctx context.Context, url, tokenFile string, httpTimeout time.Duration) (*Conn, error) {
	if tokenFile == "" {
		return ConnectBearer(ctx, url, nil, httpTimeout)
	}
	return ConnectBearer(ctx, url, func(context.Context) string { return readToken(tokenFile) }, httpTimeout)
}

// AuthClient is an HTTP client that completes a request the MCP client builds
// by itself, without the headers of its other requests: the one that closes a
// session. It puts the bearer token on a request that carries none, since a
// server that knows its callers by their token refuses one without, and the
// trace context of the request before it, since closing a session is part of
// the run that used it. nil bearer adds no token.
func AuthClient(bearer func(context.Context) string) *http.Client {
	return &http.Client{Transport: &authTransport{bearer: bearer}}
}

type authTransport struct {
	bearer func(context.Context) string
	// trace is the trace context the last request carried.
	trace atomic.Pointer[string]
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tp := req.Header.Get(tracectx.Header)
	if tp != "" {
		t.trace.Store(&tp)
	} else if last := t.trace.Load(); last != nil {
		tp = *last
	}
	tok := ""
	if t.bearer != nil && req.Header.Get("Authorization") == "" {
		tok = t.bearer(req.Context())
	}
	if tok != "" || (tp != "" && req.Header.Get(tracectx.Header) == "") {
		// A RoundTripper does not change the request it is given.
		req = req.Clone(req.Context())
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if tp != "" {
			req.Header.Set(tracectx.Header, tp)
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

// ConnectBearer is Connect with the bearer token taken from a function on
// every request; nil sends none. A request whose token is empty goes with no
// Authorization header and the server refuses it.
func ConnectBearer(ctx context.Context, url string, bearer func(context.Context) string, httpTimeout time.Duration) (*Conn, error) {
	opts := []transport.StreamableHTTPCOption{transport.WithHTTPBasicClient(AuthClient(bearer)), transport.WithHTTPTimeout(httpTimeout)}
	opts = append(opts, transport.WithHTTPHeaderFunc(func(ctx context.Context) map[string]string {
		h := map[string]string{}
		// The trace of the turn that makes the call, for a gateway that traces.
		if tp := tracectx.Traceparent(ctx); tp != "" {
			h[tracectx.Header] = tp
		}
		if bearer != nil {
			if tok := bearer(ctx); tok != "" {
				h["Authorization"] = "Bearer " + tok
			}
		}
		return h
	}))
	cl, err := client.NewStreamableHttpClient(url, opts...)
	if err != nil {
		return nil, err
	}
	if err := cl.Start(ctx); err != nil {
		return nil, err
	}
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.ProtocolVersion20251125
	init.Params.ClientInfo = mcp.Implementation{Name: "loop-spot", Version: "1"}
	if _, err := cl.Initialize(ctx, init); err != nil {
		_ = cl.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	c := &Conn{cl: cl}
	c.nextID.Store(1 << 20) // apart from the ids the typed client uses
	return c, nil
}

// Unauthorized reports whether err says the server refused the access token
// (HTTP 401, which the client reads as "authorization required").
func Unauthorized(err error) bool {
	if err == nil {
		return false
	}
	return client.IsOAuthAuthorizationRequiredError(err) ||
		strings.Contains(err.Error(), "authorization required") ||
		strings.Contains(err.Error(), "401")
}

func readToken(path string) string {
	if tok, ok := injected.Read(path); ok {
		return tok
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Close ends the session.
func (c *Conn) Close() { _ = c.cl.Close() }

func (c *Conn) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	resp, err := c.cl.GetTransport().SendRequest(ctx, transport.JSONRPCRequest{
		JSONRPC: "2.0", ID: mcp.NewRequestId(c.nextID.Add(1)), Method: method, Params: params,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("%s: %s", method, resp.Error.Message)
	}
	return resp.Result, nil
}

// Tools lists every tool the server offers, sorted by name.
func (c *Conn) Tools(ctx context.Context) ([]Tool, error) {
	var out []Tool
	cursor := ""
	for {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		for _, raw := range page.Tools {
			var t struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
				Annotations struct {
					ReadOnlyHint any `json:"readOnlyHint"`
				} `json:"annotations"`
			}
			// One tool that cannot be read does not take the others with it.
			if json.Unmarshal(raw, &t) != nil || t.Name == "" {
				continue
			}
			readOnly, _ := t.Annotations.ReadOnlyHint.(bool)
			out = append(out, Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema, ReadOnly: readOnly})
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Call runs a tool with args (a JSON object; empty = none). A tool that
// reports an error returns it in Result.IsError; err is for the transport and
// the protocol.
func (c *Conn) Call(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	p := map[string]any{"name": name}
	if len(strings.TrimSpace(string(args))) > 0 && string(args) != "null" {
		p["arguments"] = args
	}
	raw, err := c.request(ctx, "tools/call", p)
	if err != nil {
		return Result{}, err
	}
	var r struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MIMEType string `json:"mimeType"`
			Data     string `json:"data"`
			Resource struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Result{}, fmt.Errorf("tools/call: %w", err)
	}
	var parts []string
	for _, b := range r.Content {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image", "audio":
			parts = append(parts, fmt.Sprintf("[%s content omitted: %s, %d bytes encoded]", b.Type, orUnknown(b.MIMEType), len(b.Data)))
		case "resource":
			if b.Resource.Text != "" {
				parts = append(parts, b.Resource.Text)
			} else {
				parts = append(parts, fmt.Sprintf("[resource omitted: %s]", orUnknown(b.Resource.URI)))
			}
		default:
			parts = append(parts, fmt.Sprintf("[%s content omitted]", orUnknown(b.Type)))
		}
	}
	if len(parts) == 0 && len(r.Structured) > 0 && string(r.Structured) != "null" {
		parts = append(parts, string(r.Structured))
	}
	return Result{Text: strings.Join(parts, "\n"), IsError: r.IsError}, nil
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
