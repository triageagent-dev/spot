package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConnectors(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "connectors.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConnectorsReadsAndNamesTheAllowedTools(t *testing.T) {
	p := writeConnectors(t, `[{"name":"example-kube","url":"http://tools.example.svc:8084/mcp","tools":["k8s_get_resources","k8s_get_pod_logs"],"hint":"The workspace's cluster, read-only."}]`)
	cs, err := LoadConnectors(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Name != "example-kube" {
		t.Fatalf("connectors = %+v", cs)
	}
	if got := strings.Join(cs[0].Tools, ","); got != "k8s_get_resources,k8s_get_pod_logs" {
		t.Fatalf("tools = %s", got)
	}
}

func TestLoadConnectorsRefusesWhatWouldWidenTheSpot(t *testing.T) {
	for name, body := range map[string]string{
		"no tools named":               `[{"name":"x","url":"http://a/mcp","tools":[]}]`,
		"core name taken":              `[{"name":"core","url":"http://a/mcp","tools":["t"]}]`,
		"ego name taken":               `[{"name":"ego","url":"http://a/mcp","tools":["t"]}]`,
		"bad name":                     `[{"name":"Bad Name","url":"http://a/mcp","tools":["t"]}]`,
		"duplicate":                    `[{"name":"x","url":"http://a/mcp","tools":["t"]},{"name":"x","url":"http://b/mcp","tools":["t"]}]`,
		"not http":                     `[{"name":"x","url":"ftp://a/mcp","tools":["t"]}]`,
		"wildcard tool":                `[{"name":"x","url":"http://a/mcp","tools":["*"]}]`,
		"gateway and a tool list":      `[{"name":"x","url":"http://a/mcp","tools":["t"],"toolsFrom":"gateway","auth":"injected"}]`,
		"gateway without an identity":  `[{"name":"x","url":"http://a/mcp","toolsFrom":"gateway"}]`,
		"tools from something unknown": `[{"name":"x","url":"http://a/mcp","toolsFrom":"server","auth":"injected"}]`,
		"tool with a rule":             `[{"name":"x","url":"http://a/mcp","tools":["t(*)"]}]`,
		"not json":                     `{`,
	} {
		if _, err := LoadConnectors(writeConnectors(t, body)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if cs, err := LoadConnectors(""); err != nil || cs != nil {
		t.Fatalf("no file = no connectors, got %v, %v", cs, err)
	}
}

func TestConnectorTakesItsToolsFromTheGateway(t *testing.T) {
	cs, err := ParseConnectors(`[{"name":"tools","url":"http://gw/mcp","toolsFrom":"gateway","auth":"injected","hint":"h"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].ToolsFrom != ToolsFromGateway || len(cs[0].Tools) != 0 {
		t.Fatalf("connectors = %+v", cs)
	}
}
