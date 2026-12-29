// Command spot runs zerostack as one person's agent in a
// sandbox of its own (an Agent Substrate actor), driven by the core. It is
// another program and another image than loop-spot, whose spots have no shell.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/triageagent-dev/spot/internal/decide"
	"github.com/triageagent-dev/spot/internal/events"
	"github.com/triageagent-dev/spot/internal/injected"
	"github.com/triageagent-dev/spot/internal/personal"
	"github.com/triageagent-dev/spot/internal/telemetry"
)

var version = "dev"

func main() {
	if len(os.Args) == 3 && os.Args[1] == personal.BridgeArg {
		if err := personal.Bridge(os.Args[2], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := serve(log); err != nil {
		log.Error("spot", "err", err)
		os.Exit(1)
	}
}

func serve(log *slog.Logger) error {
	listen := flag.String("listen", ":8080", "the address to serve on")
	zero := flag.String("zerostack", "/usr/local/bin/zerostack", "the zerostack binary")
	dir := flag.String("workspace", "/workspace", "the directory the agent works in, on a durable volume")
	tenant := flag.String("tenant", "", "the workspace the spot is in, for the log and the traces")
	name := flag.String("name", "", "the spot, for the log and the traces")
	gateway := flag.String("llm-base-url", "", "the gateway in front of Vertex AI (required)")
	project := flag.String("vertex-project", "", "the Google Cloud project that serves the model (required)")
	region := flag.String("vertex-region", "global", "the Vertex AI location")
	models := flag.String("models", "", "the models that may be asked for, separated by commas; the first is the default (required)")
	effort := flag.String("effort", "low", "how much effort the model puts into a step")
	otel := flag.String("otel-endpoint", "", "the OTLP/HTTP address spans go to: names, times and token counts, no content; the egress puts the sender's token on")
	services := flag.String("mcp-url", "", "the MCP address of the gateway that holds the connected services; empty = none")
	decisions := flag.String("decisions-url", "", "the address of the decision model that judges events; empty = every new problem is told")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	tel, err := telemetry.New(ctx, telemetry.Options{
		Endpoint: *otel, TokenFile: injected.File, Name: *name, Tenant: *tenant, TenantAttr: "triage.tenant", Provider: "gemini",
		// The name is an id. The core traces each request too, under this agent name and with its tokens.
		Agent: "myspot", UsageReported: true,
	})
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tel.Shutdown(sctx)
	}()
	var judge events.Asker
	if *decisions != "" {
		m := decide.New(*decisions, "")
		m.Bearer = injected.Token
		judge = m
	}
	s, err := personal.New(personal.Options{
		Events:    judge,
		Zerostack: *zero, Dir: *dir, CAFile: os.Getenv("SSL_CERT_FILE"), Effort: *effort, Gateway: *gateway, Tools: *services, Project: *project, Region: *region,
		Models: strings.FieldsFunc(*models, func(r rune) bool { return r == ',' || r == ' ' }), Log: log, Trace: tel,
	})
	if err != nil {
		return err
	}
	defer s.Close()
	srv := &http.Server{Addr: *listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("spot", "version", version, "listen", *listen, "tenant", *tenant, "spot", *name, "models", *models)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped // the requests end before their processes do
	return nil
}
