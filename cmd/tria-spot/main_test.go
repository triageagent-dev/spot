package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/triageagent-dev/spot/internal/config"
	"github.com/triageagent-dev/spot/internal/idtoken"
	"github.com/triageagent-dev/spot/internal/injected"
)

func TestVersionAndUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"version"}, strings.NewReader(""), &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "tria-spot ") {
		t.Fatalf("version: %d %q", code, out.String())
	}
	out.Reset()
	if code := run(nil, strings.NewReader(""), &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "--tenant is required") {
		t.Fatalf("missing flags: %d %q", code, errOut.String())
	}
}

func TestCoreServerDefaultsToTheCuratedListsAndAllOptsOut(t *testing.T) {
	cfg := config.Config{CoreMCPURL: "http://core.invalid/mcp", CoreTokenFile: "/t", CoreTools: "curated"}
	s := coreServer(cfg, nil)
	if s.AllowAll || len(s.Allow) == 0 || len(s.Deny) == 0 || s.Name != "core" || s.TokenFile != "/t" {
		t.Fatalf("curated: %+v", s)
	}
	cfg.CoreTools = "all"
	if s = coreServer(cfg, nil); !s.AllowAll || len(s.Deny) != 0 {
		t.Fatalf("all: %+v", s)
	}
	// Behind a gateway the core is shown the identity token made for it, and
	// the access token's file is not read.
	cfg.CoreMCPAudience = "https://gw.invalid/core-mcp"
	var asked string
	src := idtoken.New(func(_ context.Context, audience string) (string, error) {
		asked = audience
		return "identity", nil
	})
	s = coreServer(cfg, src)
	if s.TokenFile != "" || s.Token == nil {
		t.Fatalf("behind a gateway: %+v", s)
	}
	if tok, err := s.Token(context.Background()); err != nil || tok != "identity" || asked != cfg.CoreMCPAudience {
		t.Fatalf("token %q for %q: %v", tok, asked, err)
	}
}

func TestOtherServersCarryNoTokenForConnectors(t *testing.T) {
	cfg := config.Config{
		EgoMCPURL: "http://ego.invalid/mcp", OtelTokenFile: "/otel",
		Connectors: []config.Connector{{Name: "example-kube", URL: "http://kube.invalid/mcp", Tools: []string{"get_pods"}}},
	}
	got := otherServers(cfg, nil)
	if len(got) != 2 || got[0].Name != "ego" || got[0].TokenFile != "/otel" || got[1].Name != "example-kube" || got[1].TokenFile != "" ||
		len(got[1].Allow) != 1 || got[1].Allow[0] != "get_pods" {
		t.Fatalf("%+v", got)
	}
	if len(otherServers(config.Config{}, nil)) != 0 {
		t.Fatal("no ego, no connectors, no servers")
	}
}

func TestAConnectorWithInjectedAuthSendsThePlaceholderBearer(t *testing.T) {
	cfg := config.Config{Connectors: []config.Connector{
		{Name: "plain", URL: "http://a.invalid/mcp", Tools: []string{"t"}},
		{Name: "gated", URL: "http://b.invalid/mcp", Tools: []string{"t"}, Auth: config.ConnectorAuthInjected},
	}}
	got := otherServers(cfg, nil)
	if len(got) != 2 || got[0].TokenFile != "" || got[1].TokenFile != injected.File {
		t.Fatalf("%+v", got)
	}
}

func TestBadAuthFailsFastAtStart(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	_ = os.WriteFile(tok, []byte("t"), 0o600)
	var out, errOut bytes.Buffer
	code := run([]string{"--tenant", "example", "--core-mcp-url", "http://core.invalid/mcp", "--core-token-file", tok,
		"--anthropic-key-file", filepath.Join(dir, "missing"), "--state-dir", filepath.Join(dir, "state")}, strings.NewReader(""), &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "model client") {
		t.Fatalf("a missing key file must stop the start: %d %s", code, errOut.String())
	}
}

func TestGeminiKeyFileMissingFailsFastAtStart(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "token")
	_ = os.WriteFile(tok, []byte("t"), 0o600)
	var out, errOut bytes.Buffer
	code := run([]string{"--tenant", "example", "--core-mcp-url", "http://core.invalid/mcp", "--core-token-file", tok,
		"--llm-provider", "gemini", "--gemini-key-file", filepath.Join(dir, "missing"), "--state-dir", filepath.Join(dir, "state")}, strings.NewReader(""), &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "model client") || !strings.Contains(errOut.String(), "gemini-3-flash-preview") {
		t.Fatalf("a missing Gemini key file must stop the start, with the provider default model: %d %s", code, errOut.String())
	}
}

func TestTheMCPGatewayOffersWhatItListsWithTheSpotsIdentityToken(t *testing.T) {
	asked := ""
	src := idtoken.New(func(_ context.Context, audience string) (string, error) { asked = audience; return "signed", nil })
	got := otherServers(config.Config{MCPGatewayURL: "http://gw.invalid/mcp", MCPGatewayAudience: "https://gw"}, src)
	if len(got) != 1 || got[0].Name != "mcp" || !got[0].AllowAll || got[0].TokenFile != "" || got[0].Token == nil {
		t.Fatalf("%+v", got)
	}
	if tok, err := got[0].Token(context.Background()); err != nil || tok != "signed" || asked != "https://gw" {
		t.Fatalf("token %q for audience %q: %v", tok, asked, err)
	}
}
