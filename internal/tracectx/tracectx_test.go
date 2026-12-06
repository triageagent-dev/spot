package tracectx

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestTraceparent(t *testing.T) {
	if got := Traceparent(context.Background()); got != "" {
		t.Fatalf("no span: %q", got)
	}
	tid, _ := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	got := Traceparent(trace.ContextWithSpanContext(context.Background(), sc))
	if got != "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01" {
		t.Fatalf("traceparent = %q", got)
	}
}

func TestARunHasOneTraceForCallsOutsideAnySpan(t *testing.T) {
	ctx := WithRun(context.Background())
	tid, ok := RunTrace(ctx)
	if !ok || !tid.IsValid() {
		t.Fatal("a run was given no trace")
	}
	tp := Traceparent(ctx)
	if len(tp) != 55 || tp[3:35] != tid.String() || tp[52:] != "-01" {
		t.Fatalf("traceparent of the run = %q", tp)
	}
	// the run a context already carries is kept, and so is a span
	if again, _ := RunTrace(WithRun(ctx)); again != tid {
		t.Fatal("a second run replaced the first")
	}
	other, _ := RunTrace(WithRun(context.Background()))
	if other == tid {
		t.Fatal("two runs share a trace")
	}
	sid, _ := trace.SpanIDFromHex("b7ad6b7169203331")
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	inSpan := trace.ContextWithSpanContext(ctx, sc)
	if got := Traceparent(inSpan); got != "00-"+tid.String()+"-b7ad6b7169203331-01" {
		t.Fatalf("inside a span: %q", got)
	}
	if _, has := RunTrace(WithRun(trace.ContextWithSpanContext(context.Background(), sc))); has {
		t.Fatal("a context with a span was given a run of its own")
	}
}
