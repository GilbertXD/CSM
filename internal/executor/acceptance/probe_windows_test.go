package acceptance

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestWindowsMCPProbe(t *testing.T) {
	dir, err := hostfs.MkdirTemp(t.TempDir(), "测试 O'Brien $env-")
	if err != nil {
		t.Fatal(err)
	}
	const token = "private-mcp-probe-token"
	server, err := mcpProbe(dir, token)
	if err != nil {
		t.Fatal(err)
	}
	args := server["args"].([]string)
	if strings.Contains(strings.Join(args, " "), token) {
		t.Fatal("probe token appeared in the server configuration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, server["command"].(string), args...)
	cmd.Env = isolation.BuildMinimalEnv(dir, dir, nil)
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":"tools","method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"probe","arguments":{}}}
`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run PowerShell probe: %v: %s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected three responses, got %q", out)
	}
	for i, id := range []any{float64(1), "tools", float64(3)} {
		var reply struct {
			JSONRPC string
			ID      any
			Result  struct {
				ProtocolVersion string
				Tools           []struct{ Name string }
				Content         []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(lines[i]), &reply); err != nil || reply.JSONRPC != "2.0" || reply.ID != id {
			t.Fatalf("unexpected JSON-RPC reply: %s", lines[i])
		}
		r := reply.Result
		if i == 0 && r.ProtocolVersion == "" ||
			i == 1 && (len(r.Tools) != 1 || r.Tools[0].Name != "probe") ||
			i == 2 && (len(r.Content) != 1 || r.Content[0].Text != token) {
			t.Fatalf("unexpected result: %s", lines[i])
		}
	}
}
