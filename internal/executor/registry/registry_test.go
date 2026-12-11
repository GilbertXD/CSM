package registry

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
)

func registration(name string) Registration {
	return Registration{
		Name:         name,
		AuthContract: AuthContract{SupportedModes: []AuthMode{AuthNone}},
		EnvironmentContract: EnvironmentContract{
			StandardProfile: StandardEnvironmentProfile, Mechanism: IsolationHomeOverride, PreservesNativeTools: true,
			ProtectedHostPaths: []string{"~/.adapter"}, AuthStatePaths: []string{"~/.adapter/auth.json"},
			ConfigRedirectEnvVars: []string{"HOME"}, Notes: []string{"environment notes"},
		},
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
	alpha.AuthContract.SupportedModes = append(alpha.AuthContract.SupportedModes, AuthEnvVar)
	alpha.AuthContract.DefaultEnvVars = []string{"ADAPTER_TOKEN"}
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
	alpha.AuthContract.SupportedModes[0] = AuthNativeAmbient
	alpha.AuthContract.DefaultEnvVars[0] = "CHANGED"
	alpha.EnvironmentContract.ProtectedHostPaths[0] = "~/.mutated"
	saved, ok := reg.Lookup("alpha")
	if !ok || saved.Source != "plugin" || saved.Plugin == nil || saved.Plugin.PluginVersion != "1.0.0" ||
		saved.ConfigSchema["example"] != "original" || saved.VersionSupport.VerifiedVersions[0] != "1.2.3" ||
		saved.AuthContract.SupportedModes[0] != AuthNone || saved.AuthContract.DefaultEnvVars[0] != "ADAPTER_TOKEN" ||
		saved.EnvironmentContract.ProtectedHostPaths[0] != "~/.adapter" {
		t.Fatal("registry retained mutable caller metadata")
	}
	saved.SecurityDefaults.Notes[0] = "changed"
	saved.UnsupportedPolicies[0] = "changed"
	saved.Plugin.PluginVersion = "2.0.0"
	saved.ConfigSchema["example"] = "changed"
	saved.VersionSupport.IncompatibleVersions[0] = "6.0.0"
	saved.AuthContract.DefaultEnvVars[0] = "CHANGED_AGAIN"
	saved.EnvironmentContract.AuthStatePaths[0] = "~/.changed"
	saved.EnvironmentContract.ConfigRedirectEnvVars[0] = "CHANGED"
	saved.EnvironmentContract.Notes[0] = "changed"
	listed := reg.List()[0]
	if listed.SecurityDefaults.Notes[0] != "sandbox settings" ||
		listed.UnsupportedPolicies[0] != "MCP" || listed.Plugin.PluginVersion != "1.0.0" ||
		listed.ConfigSchema["example"] != "original" || listed.VersionSupport.IncompatibleVersions[0] != "1.0.0" ||
		listed.AuthContract.DefaultEnvVars[0] != "ADAPTER_TOKEN" ||
		listed.EnvironmentContract.AuthStatePaths[0] != "~/.adapter/auth.json" ||
		listed.EnvironmentContract.ConfigRedirectEnvVars[0] != "HOME" || listed.EnvironmentContract.Notes[0] != "environment notes" {
		t.Fatal("registry exposed mutable metadata")
	}
	if _, ok := reg.Lookup("missing"); ok {
		t.Fatal("unknown name resolved")
	}
	if err := reg.Register(alpha); err == nil {
		t.Fatal("duplicate name registered")
	}
}

func TestEnvironmentAndAuthContractsFailClosed(t *testing.T) {
	for _, test := range []struct {
		name  string
		alter func(*Registration)
	}{
		{"missing profile", func(r *Registration) { r.EnvironmentContract.StandardProfile = "" }},
		{"unknown mechanism", func(r *Registration) { r.EnvironmentContract.Mechanism = "unknown" }},
		{"simulated mechanism", func(r *Registration) { r.EnvironmentContract.Mechanism = IsolationBuiltinSimulated }},
		{"tools disabled", func(r *Registration) { r.EnvironmentContract.PreservesNativeTools = false }},
		{"missing protected paths", func(r *Registration) { r.EnvironmentContract.ProtectedHostPaths = nil }},
		{"invalid protected path", func(r *Registration) { r.EnvironmentContract.ProtectedHostPaths = []string{"~"} }},
		{"broad auth exemption", func(r *Registration) {
			r.EnvironmentContract.AuthStatePaths = []string{"~/.adapter"}
			r.EnvironmentContract.ProtectedHostPaths = []string{"~/.adapter/config"}
		}},
		{"duplicate redirect", func(r *Registration) { r.EnvironmentContract.ConfigRedirectEnvVars = []string{"HOME", "home"} }},
		{"missing auth modes", func(r *Registration) { r.AuthContract.SupportedModes = nil }},
		{"duplicate auth modes", func(r *Registration) { r.AuthContract.SupportedModes = []AuthMode{AuthNone, AuthNone} }},
		{"invalid auth mode", func(r *Registration) { r.AuthContract.SupportedModes = []AuthMode{"unknown"} }},
		{"invalid default auth mode", func(r *Registration) { r.AuthContract.DefaultMode = AuthFile }},
		{"missing login template", func(r *Registration) {
			r.AuthContract.SupportedModes = []AuthMode{AuthIsolatedLogin}
			r.AuthContract.IsolatedLoginCommand = "adapter login"
		}},
		{"invalid refresh declaration", func(r *Registration) { r.AuthContract.SupportsNativeAuthRefresh = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			reg := registration("sample")
			test.alter(&reg)
			if err := New().Register(reg); err == nil {
				t.Fatal("invalid executor contract accepted")
			}
		})
	}
}

func TestResolveAuthSelector(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	reg := registration("sample")
	reg.AuthContract = AuthContract{SupportedModes: []AuthMode{AuthIsolatedLogin, AuthNativeAmbient, AuthNone, AuthFile, AuthEnvVar},
		IsolatedLoginCommand: "adapter login --home {{auth_home}}", SupportsNativeAuthRefresh: true}
	reg.EnvironmentContract.ConfigRedirectEnvVars = []string{"ADAPTER_HOME"}
	defaultHome := filepath.Join(home, ".csm", "auth", reg.Name)
	got, err := reg.ResolveAuth(AuthSelector{}, home, workspace)
	if err != nil || got != (AuthSelector{Mode: AuthIsolatedLogin, AuthHome: defaultHome}) {
		t.Fatalf("default isolated auth home = %+v, %v", got, err)
	}
	if err := New().Register(reg); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []AuthSelector{
		{Mode: AuthNone}, {Mode: AuthNativeAmbient, AllowNativeAuthRefresh: true},
		{Mode: AuthFile, AuthSource: "~/credentials.json", AllowNativeAuthRefresh: true},
		{Mode: AuthEnvVar, EnvVar: "EXAMPLE_TOKEN"},
		{Mode: AuthIsolatedLogin, AuthHome: defaultHome, AllowNativeAuthRefresh: true},
	} {
		got, err := reg.ResolveAuth(selector, home, workspace)
		if err != nil || got.Mode != selector.Mode || got.AllowNativeAuthRefresh != selector.AllowNativeAuthRefresh {
			t.Errorf("valid auth = %+v, %v", got, err)
		}
		if selector.Mode == AuthFile && got.AuthSource != filepath.Join(home, "credentials.json") {
			t.Errorf("auth source was not expanded: %+v", got)
		}
	}
	for _, selector := range []AuthSelector{
		{Mode: "unknown"}, {Mode: AuthNone, AllowNativeAuthRefresh: true}, {Mode: AuthNativeAmbient, AuthHome: defaultHome},
		{Mode: AuthEnvVar, EnvVar: "PATH"}, {Mode: AuthEnvVar, EnvVar: "adapter_home"},
		{Mode: AuthEnvVar, EnvVar: "EXAMPLE_TOKEN", AllowNativeAuthRefresh: true}, {Mode: AuthEnvVar},
		{Mode: AuthFile}, {Mode: AuthFile, AuthSource: "/my/auth", EnvVar: "EXAMPLE_TOKEN"},
		{Mode: AuthIsolatedLogin, AuthSource: "/my/auth"}, {Mode: AuthIsolatedLogin, AuthHome: home},
		{Mode: AuthIsolatedLogin, AuthHome: filepath.Join(home, ".adapter", "child")},
		{Mode: AuthIsolatedLogin, AuthHome: filepath.Join(workspace, "auth")},
	} {
		if _, err := reg.ResolveAuth(selector, home, workspace); err == nil {
			t.Errorf("invalid auth selector accepted: %+v", selector)
		}
	}
	reg.AuthContract.SupportsNativeAuthRefresh = false
	if _, err := reg.ResolveAuth(AuthSelector{Mode: AuthNativeAmbient, AllowNativeAuthRefresh: true}, home, workspace); err == nil {
		t.Fatal("refresh was authorized without a capability")
	}
	reg.AuthContract.SupportedModes = []AuthMode{AuthNone}
	if _, err := reg.ResolveAuth(AuthSelector{Mode: AuthNativeAmbient}, home, workspace); err == nil {
		t.Fatal("unsupported mode was accepted")
	}
}

func TestValidateAuthContractDefaults(t *testing.T) {
	for _, test := range []struct {
		name string
		vars []string
		file string
	}{
		{name: "empty variable", vars: []string{""}},
		{name: "invalid variable", vars: []string{"ADAPTER-TOKEN"}},
		{name: "reserved variable", vars: []string{"ADAPTER_TOKEN", "home"}},
		{name: "duplicate variable", vars: []string{"ADAPTER_TOKEN", "ADAPTER_TOKEN"}},
		{name: "case variant duplicate variable", vars: []string{"ADAPTER_TOKEN", "adapter_token"}},
		{name: "URL", file: "https://example.invalid/auth.json"},
		{name: "NUL", file: "auth\x00.json"},
		{name: "carriage return", file: "auth\r.json"},
		{name: "line feed", file: "auth\n.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			contract := AuthContract{SupportedModes: []AuthMode{AuthEnvVar, AuthFile},
				DefaultEnvVars: test.vars, DefaultAuthFileHint: test.file}
			if err := contract.Validate(); err == nil {
				t.Fatal("invalid authentication default accepted")
			}
		})
	}
}

func TestResolveAuthContractDefaults(t *testing.T) {
	home := t.TempDir()
	reg := registration("sample")
	reg.AuthContract = AuthContract{SupportedModes: []AuthMode{AuthEnvVar, AuthFile},
		DefaultEnvVars: []string{"ADAPTER_TOKEN", "BACKUP_TOKEN"}, DefaultAuthFileHint: "~/credentials.json"}
	if err := reg.AuthContract.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		defaultMode AuthMode
		selector    AuthSelector
		want        AuthSelector
	}{
		{"default env mode", AuthEnvVar, AuthSelector{}, AuthSelector{Mode: AuthEnvVar, EnvVar: "ADAPTER_TOKEN"}},
		{"default file mode", AuthFile, AuthSelector{}, AuthSelector{Mode: AuthFile, AuthSource: filepath.Join(home, "credentials.json")}},
		{"implicit default mode", "", AuthSelector{}, AuthSelector{Mode: AuthEnvVar, EnvVar: "ADAPTER_TOKEN"}},
		{"selected env mode", AuthFile, AuthSelector{Mode: AuthEnvVar}, AuthSelector{Mode: AuthEnvVar, EnvVar: "ADAPTER_TOKEN"}},
		{"selected file mode", AuthEnvVar, AuthSelector{Mode: AuthFile}, AuthSelector{Mode: AuthFile, AuthSource: filepath.Join(home, "credentials.json")}},
		{"explicit env var", AuthEnvVar, AuthSelector{EnvVar: "EXPLICIT_TOKEN"}, AuthSelector{Mode: AuthEnvVar, EnvVar: "EXPLICIT_TOKEN"}},
		{"explicit auth source", AuthFile, AuthSelector{AuthSource: "~/explicit.json"}, AuthSelector{Mode: AuthFile, AuthSource: filepath.Join(home, "explicit.json")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			reg.AuthContract.DefaultMode = test.defaultMode
			got, err := reg.ResolveAuth(test.selector, home)
			if err != nil || got != test.want {
				t.Fatalf("resolved auth = %+v, %v, want %+v", got, err, test.want)
			}
		})
	}
	for _, mode := range []AuthMode{AuthEnvVar, AuthFile} {
		if err := (AuthSelector{Mode: mode}).ValidateAgainst(reg.AuthContract, home, reg.EnvironmentContract); err == nil {
			t.Errorf("unresolved selector for %s passed strict validation", mode)
		}
	}
	reg.EnvironmentContract.ConfigRedirectEnvVars = []string{"adapter_token"}
	if _, err := reg.ResolveAuth(AuthSelector{Mode: AuthEnvVar}, home); err == nil {
		t.Error("default auth variable can override the config redirect")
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
