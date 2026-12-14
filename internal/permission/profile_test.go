package permission

import (
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"runtime"
	"testing"
)

func TestPermissionLayers(t *testing.T) {
	reg := registry.Registration{Capabilities: executor.Capabilities{ManagedMCP: true}}
	upper := Profile{"managed_mcp": {Allow: new(true), Scope: []string{"docs", "tools"}}}
	preset := Profile{"managed_mcp": {Allow: new(true), Scope: []string{"docs"}}}
	req := executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"docs"}}
	got, err := Resolve(reg, executor.Policy{}, nil, req, upper, preset, nil)
	if err != nil || len(got) != 16 || got["managed_mcp"].Source != "instance" || got["shell"].Enforcement != Unsupported {
		t.Fatalf("%v %+v", err, got)
	}
	for _, task := range []Profile{
		{"managed_mcp": {Allow: new(true), Scope: []string{"tools"}}},
		{"managed_mcp": {Allow: new(false)}},
		{"shell": {Allow: new(false)}},
		{"browser": {Allow: new(true), RequireEnforced: true}},
		{"shell": {}}, {"wat": {Allow: new(true)}},
		{"internet": {Allow: new(true), Scope: []string{"example.org"}}},
		{"local_service": {Allow: new(true), Scope: []string{"65536"}}},
	} {
		if _, err := Resolve(reg, executor.Policy{}, nil, req, upper, preset, task); err == nil {
			t.Fatalf("accepted %+v", task)
		}
	}
	req.MCPServerNames = []string{"tools"}
	if _, err := Resolve(reg, executor.Policy{}, nil, req, upper, preset, nil); err == nil {
		t.Fatal("out-of-scope MCP admitted")
	}
	deny := Profile{"managed_mcp": {Allow: new(false)}}
	if _, err := Resolve(reg, executor.Policy{}, nil, req, deny, nil, upper); err == nil {
		t.Fatal("task exceeded global ceiling")
	}
}

func TestHostAndAdapterBoundaries(t *testing.T) {
	reg := registry.Registration{Plugin: &registry.PluginMetadata{}, EnvironmentContract: registry.EnvironmentContract{SandboxOwner: cepp.SandboxConfiguration}}
	p := executor.Policy{SandboxMode: "workspace-write"}
	task := Profile{"workspace_write": {Allow: new(false)}}
	if _, err := Resolve(reg, p, nil, executor.ManagedResources{}, nil, nil, task); err == nil {
		t.Fatal("configuration passed as enforcement")
	}
	if runtime.GOOS != "darwin" {
		return
	}
	reg.EnvironmentContract.SandboxOwner = cepp.SandboxHost
	reg.SecurityDefaults.SandboxMode = "workspace-write"
	proxy := &executor.ProxyConfig{HTTPSProxy: "http://127.0.0.1:7890"}
	s, err := Resolve(reg, p, proxy, executor.ManagedResources{}, nil, nil, task)
	if err != nil || !s.Denied("workspace_write") || !s.Denied("local_listen") || s["internet"].Enforcement != Unsupported || s["local_service"].Scope[0] != "7890" {
		t.Fatal(s, err)
	}
	task["internet"] = Rule{Allow: new(false)}
	if _, err := Resolve(reg, p, proxy, executor.ManagedResources{}, nil, nil, task); err == nil {
		t.Fatal("proxy sharing passed as network isolation")
	}
	if _, err := Resolve(reg, p, nil, executor.ManagedResources{}, nil, nil, task); err != nil {
		t.Fatal(err)
	}
}
