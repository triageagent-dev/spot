// Package tracectx puts the trace of a turn on the spot's outgoing calls.
package tracectx

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// Header is the W3C trace context header.
const Header = "traceparent"

// Traceparent is the traceparent of the span ctx carries, or "" when it
// carries none. The spot puts it on its calls through the gateway, so the
// gateway's span of a call is part of the same trace as the turn that made it.
func Traceparent(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-" + sc.TraceFlags().String()
}
