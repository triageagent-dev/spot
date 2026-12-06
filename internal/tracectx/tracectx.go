// Package tracectx puts the trace of a run on the spot's outgoing calls.
//
// A run is one wake of the spot, or the one task of a task actor. Everything
// the spot does for it goes out under one trace id: what the supervisor reads
// and writes before and after the model's turn, and the turn itself. A gateway
// that traces then shows the run as one trace, not one per request.
package tracectx

import (
	"context"
	"crypto/rand"

	"go.opentelemetry.io/otel/trace"
)

// Header is the W3C trace context header.
const Header = "traceparent"

type runKey struct{}

// run is the trace a run was given before any span of it began.
type run struct {
	trace trace.TraceID
	// span stands in for a parent on calls made outside any span: the trace
	// context header cannot go without one.
	span trace.SpanID
}

// WithRun gives ctx the trace of a new run, unless it already carries one, or
// a span. The first span started under it takes that trace id (RunTrace).
func WithRun(ctx context.Context) context.Context {
	if _, ok := ctx.Value(runKey{}).(run); ok || trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	var r run
	if _, err := rand.Read(r.trace[:]); err != nil {
		return ctx
	}
	if _, err := rand.Read(r.span[:]); err != nil {
		return ctx
	}
	if !r.trace.IsValid() || !r.span.IsValid() {
		return ctx
	}
	return context.WithValue(ctx, runKey{}, r)
}

// RunTrace is the trace id of the run ctx carries.
func RunTrace(ctx context.Context) (trace.TraceID, bool) {
	r, ok := ctx.Value(runKey{}).(run)
	return r.trace, ok
}

// Traceparent is the traceparent of the span ctx carries; with no span, that
// of the run ctx carries; "" when it carries neither. The spot puts it on its
// calls through the gateway, so the gateway's span of a call is part of the
// same trace as the run that made it.
func Traceparent(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		return "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-" + sc.TraceFlags().String()
	}
	if r, ok := ctx.Value(runKey{}).(run); ok {
		return "00-" + r.trace.String() + "-" + r.span.String() + "-01"
	}
	return ""
}
