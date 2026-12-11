package registry

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
)

func registration(name string) Registration {
	return Registration{
		Name:                name,
		SecurityDefaults:    executor.SecurityBoundary{Notes: []string{"sandbox settings"}},
		ConfigSchema:        map[string]string{"example": "original"},
		UnsupportedPolicies: []string{"MCP"},
		VersionSupport:      VersionSupport{VerifiedVersions: []string{"1.2.3"}, IncompatibleVersions: []string{"1.0.0"}},
		ProbeVersion:        func(context.Context, json.RawMessage) CLIVersionReport { return CLIVersionReport{} },
		DefaultConfig:       func() json.RawMessage { return json.RawMessage(`{}`) },
		ValidateConfig:      func(raw json.RawMessage) (json.RawMessage, error) { return raw, nil },
		InspectLocal:        func(json.RawMessage, AuthSelector) LocalInspection { return LocalInspection{} },
		Check:               func(context.Context, CheckRequest) ReadinessReport { return ReadinessReport{} },
		Build:               func(json.RawMessage, BuildOptions) (executor.Executor, error) { return nil, nil },
	}
}

func TestRegistry(t *testing.T) {
	var reg Registry
	alpha := registration("alpha")
	alpha.Source = "plugin"
	alpha.Plugin = &PluginMetadata{PluginVersion: "1.0.0"}
	if err := reg.Register(registration("zeta")); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(alpha); err != nil {
		t.Fatal(err)
	}
	if names := reg.Names(); !reflect.DeepEqual(names, []string{"alpha", "zeta"}) {
		t.Fatalf("unexpected registry names %v", names)
	}
	if items := reg.List(); len(items) != 2 || items[0].Name != "alpha" || items[1].Name != "zeta" {
		t.Fatalf("unexpected registry listing: %+v", items)
	}
	alpha.Plugin.PluginVersion = "9.0.0"
	alpha.ConfigSchema["example"] = "mutated"
	alpha.VersionSupport.VerifiedVersions[0] = "8.0.0"
	saved, ok := reg.Lookup("alpha")
	if !ok || saved.Source != "plugin" || saved.Plugin == nil || saved.Plugin.PluginVersion != "1.0.0" ||
		saved.ConfigSchema["example"] != "original" || saved.VersionSupport.VerifiedVersions[0] != "1.2.3" {
		t.Fatal("registry retained mutable caller metadata")
	}
	saved.SecurityDefaults.Notes[0] = "changed"
	saved.UnsupportedPolicies[0] = "changed"
	saved.Plugin.PluginVersion = "2.0.0"
	saved.ConfigSchema["example"] = "changed"
	saved.VersionSupport.IncompatibleVersions[0] = "6.0.0"
	listed := reg.List()[0]
	if listed.SecurityDefaults.Notes[0] != "sandbox settings" ||
		listed.UnsupportedPolicies[0] != "MCP" || listed.Plugin.PluginVersion != "1.0.0" ||
		listed.ConfigSchema["example"] != "original" || listed.VersionSupport.IncompatibleVersions[0] != "1.0.0" {
		t.Fatal("registry exposed mutable metadata")
	}
	if _, ok := reg.Lookup("missing"); ok {
		t.Fatal("unknown name resolved")
	}
	if err := reg.Register(alpha); err == nil {
		t.Fatal("duplicate name registered")
	}
}

func TestRejectInvalidRegistration(t *testing.T) {
	for _, name := range []string{"", "../unsafe", ".system", "a/b", "a b", "a\x00b", strings.Repeat("x", 129)} {
		if err := New().Register(registration(name)); err == nil {
			t.Errorf("unsafe name accepted %q", name)
		}
	}
	for _, omit := range []func(*Registration){
		func(r *Registration) { r.DefaultConfig = nil },
		func(r *Registration) { r.ValidateConfig = nil },
		func(r *Registration) { r.InspectLocal = nil },
		func(r *Registration) { r.Check = nil },
		func(r *Registration) { r.Build = nil },
		func(r *Registration) { r.ProbeVersion = nil },
	} {
		def := registration("example")
		omit(&def)
		if err := New().Register(def); err == nil {
			t.Fatal("registration with a nil hook accepted")
		}
	}
}

func TestRegisterRequiresVersionSupport(t *testing.T) {
	for _, support := range []VersionSupport{
		{},
		{VerifiedVersions: []string{"release"}},
		{MinVersion: "1.0.0"},
	} {
		def := registration("example")
		def.VersionSupport = support
		if err := New().Register(def); err == nil {
			t.Errorf("registered an external executor with invalid or missing verified versions: %+v", support)
		}
	}

	simulated := registration("simulated")
	simulated.Simulated = true
	simulated.VersionSupport = VersionSupport{MinVersion: "1.0.0"}
	if err := New().Register(simulated); err != nil {
		t.Fatal(err)
	}
	simulated.VersionSupport.MinVersion = "invalid"
	if err := New().Register(simulated); err == nil {
		t.Error("registered a simulated executor with invalid version support")
	}
}

func TestDecodeConfig(t *testing.T) {
	type config struct {
		Value string `json:"value"`
	}
	var cfg config
	if err := DecodeConfig(json.RawMessage(`{"value":"valid"}`), &cfg); err != nil || cfg.Value != "valid" {
		t.Fatalf("valid configuration rejected: %+v, %v", cfg, err)
	}
	for _, input := range []string{"", "null", "[]", `{} {}`, `{"Value":"secret"}`, `{"value":"secret","value":"duplicate"}`} {
		if err := DecodeConfig(json.RawMessage(input), &cfg); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid input accepted or leaked: %q (%v)", input, err)
		}
	}
}

func TestValidateStaticConfig(t *testing.T) {
	reg := Registration{ConfigSchema: map[string]string{"options.limit": "int64", "value": "number", "description": "descriptive hint"}}
	for _, tc := range []struct {
		json  string
		valid bool
	}{
		{`{"options":{"limit":9007199254740993},"value":1e999999,"description":true}`, true},
		{`{}`, true},
		{`{"options":{"limit":"secret-value"}}`, false},
		{`{"options":{"limit":4.5}}`, false},
		{`{"options":[1]}`, false},
		{`{"options":{"limit":1,"limit":2}}`, false},
		{`null`, false},
	} {
		err := reg.ValidateStaticConfig(json.RawMessage(tc.json))
		if (err == nil) != tc.valid || (err != nil && strings.Contains(err.Error(), "secret-value")) {
			t.Errorf("ValidateStaticConfig = %v, valid = %t", err, tc.valid)
		}
	}
}

func TestPolicyEnforcesResourceCapabilitiesAndSecurityDefaults(t *testing.T) {
	reg := Registration{
		Capabilities:     executor.Capabilities{NativeSandbox: true, NetworkIsolation: true, ManagedSkills: true},
		SecurityDefaults: executor.SecurityBoundary{SandboxMode: "workspace-write", NetworkIsolated: true, ApprovalMode: "never"},
	}
	skills := executor.ManagedResources{SkillsDir: "/snapshot/skills"}
	if err := reg.ValidatePolicy(executor.Policy{}, skills); err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct {
		policy    executor.Policy
		resources executor.ManagedResources
	}{
		{policy: executor.Policy{SandboxMode: "full-access"}},
		{policy: executor.Policy{NetworkAccess: true}},
		{policy: executor.Policy{ApprovalMode: "on-failure"}},
		{resources: executor.ManagedResources{MCPEnabled: true}},
	} {
		err := reg.ValidatePolicy(input.policy, input.resources)
		var failure *executor.ExecutionError
		if !errors.As(err, &failure) || failure.Kind != executor.FailurePolicyUnsupported {
			t.Fatalf("expected policy rejection, got %v", err)
		}
	}
}
