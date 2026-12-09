package contracttest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

// InvalidConfigCase supplies rejected input and any values errors must redact.
type InvalidConfigCase struct {
	Name                string
	Raw                 json.RawMessage
	ForbiddenSubstrings []string
}

// InvalidFlagCase supplies rejected overrides and any values errors must redact.
type InvalidFlagCase struct {
	Name                string
	Values              map[string]any
	ForbiddenSubstrings []string
}

// RegistrationSuiteConfig supplies a registration and optional offline fixtures.
type RegistrationSuiteConfig struct {
	Registration func(t *testing.T) registry.Registration
	// ValidConfig also serves as the base for flag overrides when provided.
	ValidConfig          json.RawMessage
	InvalidConfigs       []InvalidConfigCase
	ValidFlagOverrides   map[string]any
	InvalidFlagOverrides []InvalidFlagCase
	// OfflineCheckRequest supplies a verified version fixture and a complete
	// request that cannot contact an upstream service.
	OfflineCheckRequest func(t *testing.T) registry.CheckRequest
	// VersionFixtures optionally supplies offline readiness requests whose
	// version probes yield unknown, incompatible, or probe_failed.
	VersionFixtures map[registry.CompatibilityStatus]func(t *testing.T) registry.CheckRequest
	// AuthSelector supplies local auth references for Build and InspectLocal.
	// InspectLocal uses a synthetic credential in place of the selected environment variable.
	AuthSelector func(t *testing.T) registry.AuthSelector
}

// RunRegistration checks the common registration hooks and verifies policy
// support against the declared capabilities and security defaults.
func RunRegistration(t *testing.T, cfg RegistrationSuiteConfig) {
	t.Helper()
	if cfg.Registration == nil {
		t.Fatal("registration contract suite requires a registration factory")
	}
	reg := cfg.Registration(t)
	if !t.Run("registration_metadata", func(t *testing.T) {
		testRegistrationMetadata(t, reg)
	}) {
		return
	}

	invalidJSON := []InvalidConfigCase{
		{Name: "malformed", Raw: json.RawMessage(`{`)},
		{Name: "array", Raw: json.RawMessage(`[]`)},
		{Name: "string", Raw: json.RawMessage(`"text"`)},
		{Name: "number", Raw: json.RawMessage(`123`)},
		{Name: "null", Raw: json.RawMessage(`null`)},
		{Name: "unknown_member", Raw: json.RawMessage(`{"__csm_unknown_contract_field__":true}`)},
	}
	var defaultConfig, validConfig json.RawMessage
	if !t.Run("config_validation", func(t *testing.T) {
		t.Run("default", func(t *testing.T) {
			raw := reg.DefaultConfig()
			requireJSONObject(t, raw)
			defaultConfig = validatedRegistrationConfig(t, reg, raw)
		})
		if cfg.ValidConfig != nil {
			t.Run("provided", func(t *testing.T) {
				validConfig = validatedRegistrationConfig(t, reg, cfg.ValidConfig)
			})
		}
		for _, cases := range [][]InvalidConfigCase{invalidJSON, cfg.InvalidConfigs} {
			for _, tc := range cases {
				t.Run(tc.Name, func(t *testing.T) {
					_, err := reg.ValidateConfig(bytes.Clone(tc.Raw))
					requireRegistrationRejection(t, err, tc.ForbiddenSubstrings)
				})
			}
		}
	}) {
		return
	}

	t.Run("flag_overrides", func(t *testing.T) {
		base := defaultConfig
		if validConfig != nil {
			base = validConfig
		}
		testRegistrationFlagOverrides(t, reg, cfg, base)
	})
	t.Run("build_agreement", func(t *testing.T) {
		testRegistrationBuild(t, reg, cfg, defaultConfig, validConfig, invalidJSON)
	})
	t.Run("inspect_local", func(t *testing.T) {
		testRegistrationInspect(t, reg, defaultConfig, registrationAuth(t, cfg))
	})
	t.Run("readiness_check", func(t *testing.T) {
		testRegistrationReadiness(t, reg, cfg, defaultConfig)
	})
	t.Run("policy_and_capabilities", func(t *testing.T) {
		testRegistrationPolicy(t, reg)
	})
}

func testRegistrationMetadata(t *testing.T, reg registry.Registration) {
	t.Helper()
	if err := reg.VersionSupport.Validate(); err != nil {
		t.Fatalf("invalid version support: %v", err)
	}
	if !reg.Simulated && len(reg.VersionSupport.VerifiedVersions) == 0 {
		t.Fatal("external executors must declare a verified version")
	}
	r := registry.New()
	// Register also checks the name, all required hooks, and flag names and types.
	if err := r.Register(reg); err != nil {
		t.Fatalf("register executor: %v", err)
	}
	if err := r.Register(reg); err == nil {
		t.Error("duplicate registration was accepted")
	}
	if strings.TrimSpace(reg.Summary) == "" || len(reg.Roles) == 0 || reg.ConfigSchema == nil {
		t.Error("registration requires a summary, at least one role, and a configuration schema")
	}
}

func requireJSONObject(t *testing.T, raw json.RawMessage) {
	t.Helper()
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) || !json.Valid(raw) {
		t.Fatal("expected a valid JSON object")
	}
}

func validatedRegistrationConfig(t *testing.T, reg registry.Registration, raw json.RawMessage) json.RawMessage {
	t.Helper()
	normalized, err := reg.ValidateConfig(bytes.Clone(raw))
	if err != nil {
		t.Fatal("valid configuration rejected by ValidateConfig")
	}
	requireJSONObject(t, normalized)
	return normalized
}

func requireRegistrationRejection(t *testing.T, err error, forbidden []string) {
	t.Helper()
	if err == nil {
		t.Fatal("invalid input was accepted")
	}
	for _, value := range forbidden {
		if value != "" && strings.Contains(err.Error(), value) {
			t.Error("rejection error exposed a forbidden value")
		}
	}
}

func testRegistrationFlagOverrides(t *testing.T, reg registry.Registration, cfg RegistrationSuiteConfig, base json.RawMessage) {
	t.Helper()
	apply := func(t *testing.T, values map[string]any) (json.RawMessage, error) {
		t.Helper()
		input := bytes.Clone(base)
		raw, err := reg.ApplyFlagOverrides(input, values)
		if !bytes.Equal(input, base) {
			t.Error("ApplyFlagOverrides mutated the base configuration")
		}
		return raw, err
	}
	t.Run("empty", func(t *testing.T) {
		got, err := apply(t, map[string]any{})
		if err != nil {
			t.Fatal("empty flag overrides were rejected")
		}
		if !reflect.DeepEqual(decodeRegistrationJSON(t, base), decodeRegistrationJSON(t, got)) {
			t.Error("empty flag overrides changed the configuration")
		}
	})
	if cfg.ValidFlagOverrides != nil {
		t.Run("provided", func(t *testing.T) {
			got, err := apply(t, cfg.ValidFlagOverrides)
			if err != nil {
				t.Fatal("valid flag overrides were rejected")
			}
			requireJSONObject(t, got)
			validatedRegistrationConfig(t, reg, got)
		})
	}
	for _, flag := range reg.Flags {
		t.Run("wrong_type/"+flag.Name, func(t *testing.T) {
			_, err := apply(t, map[string]any{flag.Name: 1})
			requireRegistrationRejection(t, err, nil)
		})
	}
	for _, tc := range cfg.InvalidFlagOverrides {
		t.Run(tc.Name, func(t *testing.T) {
			_, err := apply(t, tc.Values)
			requireRegistrationRejection(t, err, tc.ForbiddenSubstrings)
		})
	}
}

func decodeRegistrationJSON(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	if !json.Valid(raw) {
		t.Fatal("expected a valid JSON value")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		t.Fatal("could not decode JSON value")
	}
	return value
}

func registrationAuth(t *testing.T, cfg RegistrationSuiteConfig) registry.AuthSelector {
	if cfg.AuthSelector != nil {
		return cfg.AuthSelector(t)
	}
	return registry.AuthSelector{}
}

func testRegistrationBuild(t *testing.T, reg registry.Registration, cfg RegistrationSuiteConfig, defaultConfig, validConfig json.RawMessage, invalidJSON []InvalidConfigCase) {
	t.Helper()
	check := func(t *testing.T, raw json.RawMessage) {
		t.Helper()
		ex, err := reg.Build(bytes.Clone(raw), registry.BuildOptions{Auth: registrationAuth(t, cfg)})
		if err != nil {
			t.Fatal("Build rejected a validated configuration")
		}
		if ex == nil {
			t.Fatal("Build returned a nil executor")
		}
		value := reflect.ValueOf(ex)
		switch value.Kind() {
		case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
			if value.IsNil() {
				t.Fatal("Build returned a nil executor")
			}
		}
		if name := ex.Name(); name != reg.Name {
			t.Errorf("executor name = %q, want %q", name, reg.Name)
		}
		if caps := ex.Capabilities(); caps != reg.Capabilities {
			t.Errorf("executor capabilities = %+v, want %+v", caps, reg.Capabilities)
		}
	}
	t.Run("default", func(t *testing.T) { check(t, defaultConfig) })
	if validConfig != nil {
		t.Run("provided", func(t *testing.T) { check(t, validConfig) })
	}
	for _, tc := range invalidJSON {
		t.Run(tc.Name, func(t *testing.T) {
			_, err := reg.Build(bytes.Clone(tc.Raw), registry.BuildOptions{Auth: registrationAuth(t, cfg)})
			requireRegistrationRejection(t, err, tc.ForbiddenSubstrings)
		})
	}
	t.Run("invalid_auth_env", func(t *testing.T) {
		auth := registrationAuth(t, cfg)
		auth.EnvVar = "BAD=KEY"
		_, err := reg.Build(bytes.Clone(defaultConfig), registry.BuildOptions{Auth: auth})
		requireRegistrationRejection(t, err, nil)
	})
	t.Run("invalid_auth_source", func(t *testing.T) {
		auth := registrationAuth(t, cfg)
		auth.AuthSource = "https://example.invalid/auth.json"
		_, err := reg.Build(bytes.Clone(defaultConfig), registry.BuildOptions{Auth: auth})
		requireRegistrationRejection(t, err, nil)
	})
}

func testRegistrationInspect(t *testing.T, reg registry.Registration, raw json.RawMessage, auth registry.AuthSelector) {
	t.Helper()
	const secret = "csm-contract-inspection-fixture-secret"
	auth.EnvVar = "CSM_CONTRACT_INSPECT_SECRET"
	t.Setenv(auth.EnvVar, secret)
	got := reg.InspectLocal(bytes.Clone(raw), auth)
	if got.AuthPrerequisites.LiveAuthVerified {
		t.Error("local inspection claimed live authentication")
	}
	if strings.TrimSpace(got.Binary.Source) == "" {
		t.Error("local inspection omitted the binary source")
	}
	effectiveConfig := decodeRegistrationJSON(t, got.EffectiveConfig)
	for _, field := range []struct {
		name  string
		value any
	}{
		{"EffectiveConfig", effectiveConfig},
		{"AuthPrerequisites", got.AuthPrerequisites},
		{"Binary", got.Binary},
	} {
		data, err := json.Marshal(field.value)
		if err != nil {
			t.Fatalf("cannot encode %s", field.name)
		}
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("local inspection exposed a credential in %s", field.name)
		}
	}
}

func testRegistrationReadiness(t *testing.T, reg registry.Registration, cfg RegistrationSuiteConfig, raw json.RawMessage) {
	t.Helper()
	offline := func(t *testing.T) registry.CheckRequest {
		return registry.CheckRequest{Config: bytes.Clone(raw), Workspace: t.TempDir(), Preflight: new(false)}
	}
	check := func(t *testing.T, req registry.CheckRequest) registry.ReadinessReport {
		t.Helper()
		report := reg.Check(t.Context(), req)
		if report.Executor != reg.Name || report.LiveAuthVerified || len(report.Checks) == 0 {
			t.Error("readiness report must name the executor, include checks, and leave live authentication unverified")
		}
		return report
	}
	t.Run("config_error", func(t *testing.T) {
		req := offline(t)
		req.ConfigError = errors.New("contract fixture configuration error")
		report := check(t, req)
		if report.OK {
			t.Error("readiness reported success despite a configuration error")
		}
		for _, item := range report.Checks {
			if item.Name == "config" && !item.OK && !item.Skipped {
				return
			}
		}
		t.Error("readiness report omitted the failed configuration check")
	})
	t.Run("offline", func(t *testing.T) {
		req := offline(t)
		if cfg.OfflineCheckRequest != nil {
			req = cfg.OfflineCheckRequest(t)
		}
		t.Run("version_probe", func(t *testing.T) {
			testRegistrationVersionProbe(t, reg, req.Config, req.Auth, cfg.OfflineCheckRequest != nil)
		})
		report := check(t, req)
		if cfg.OfflineCheckRequest != nil {
			checkReadinessVersion(t, report, registry.CompatibilityVerified)
		} else if report.CLIVersion != nil {
			checkReadinessVersion(t, report, report.CLIVersion.Status)
		}
	})
	for _, status := range []registry.CompatibilityStatus{
		registry.CompatibilityUnknown, registry.CompatibilityIncompatible, registry.CompatibilityProbeFailed,
	} {
		if fixture := cfg.VersionFixtures[status]; fixture != nil {
			t.Run(string(status), func(t *testing.T) {
				report := check(t, fixture(t))
				checkReadinessVersion(t, report, status)
			})
		}
	}
}

func testRegistrationVersionProbe(t *testing.T, reg registry.Registration, raw json.RawMessage, auth registry.AuthSelector, expectVerified bool) {
	t.Helper()
	const secret = "csm-contract-version-probe-secret"
	t.Setenv("CSM_CONTRACT_PROBE_SECRET", secret)
	t.Setenv("HTTPS_PROXY", "http://"+secret+"@proxy.invalid")
	if auth.EnvVar != "" {
		t.Setenv(auth.EnvVar, secret)
	}
	probe := func(ctx context.Context) registry.CLIVersionReport {
		input := bytes.Clone(raw)
		report := reg.ProbeVersion(ctx, input)
		if !bytes.Equal(input, raw) {
			t.Error("ProbeVersion mutated its configuration")
		}
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal("cannot encode CLI version report")
		}
		if bytes.Contains(data, []byte(secret)) {
			t.Error("CLI version report exposed an environment secret")
		}
		return report
	}
	got := probe(t.Context())
	if again := probe(t.Context()); !reflect.DeepEqual(got, again) {
		t.Error("repeated version probes returned different reports")
	}
	if expectVerified && got.Status != registry.CompatibilityVerified {
		t.Errorf("offline version probe status = %q, want verified", got.Status)
	}
	if !reflect.DeepEqual(got.VerifiedVersions, reg.VersionSupport.VerifiedVersions) {
		t.Error("CLI version report disagrees with declared verified versions")
	}
	if got.ProbeOK {
		if _, err := registry.ParseSemVer(got.Normalized); err != nil {
			t.Error("successful probe did not return a normalized semantic version")
		}
		evaluated := registry.EvaluateCompatibility(reg.VersionSupport, got)
		if !evaluated.ProbeOK || got.Status != evaluated.Status {
			t.Error("CLI version probe disagrees with declared compatibility rules")
		}
		if !filepath.IsAbs(got.BinaryPath) || got.Raw == "" || len(got.Raw) > 256 || strings.ContainsFunc(got.Raw, unicode.IsControl) {
			t.Error("successful probe must include a resolved executable path and bounded, sanitized raw output")
		}
		if !reg.Simulated || got.BinarySHA256 != "" {
			if digest, err := hex.DecodeString(got.BinarySHA256); err != nil || len(digest) != sha256.Size {
				t.Error("successful probe must include a valid binary SHA-256")
			}
		}
	} else if got.Status != registry.CompatibilityProbeFailed || got.ProbeError == "" {
		t.Error("unsuccessful probe must report probe_failed with a diagnostic")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled := probe(ctx)
	if canceled.ProbeOK || canceled.Status != registry.CompatibilityProbeFailed || canceled.ProbeError == "" {
		t.Error("ProbeVersion did not fail on a canceled context")
	}
}

func checkReadinessVersion(t *testing.T, report registry.ReadinessReport, status registry.CompatibilityStatus) {
	t.Helper()
	version := report.CLIVersion
	if version == nil || version.Status != status || version.Reason == "" {
		t.Fatalf("readiness must include a CLI version report with status %q and a reason", status)
	}
	verified := status == registry.CompatibilityVerified
	if version.ProbeOK != (status != registry.CompatibilityProbeFailed) {
		t.Error("CLI version probe outcome disagrees with compatibility status")
	}
	if !verified && report.OK {
		t.Errorf("readiness passed for CLI version status %q", status)
	}
	for _, check := range report.Checks {
		if check.Name == "cli_version" {
			if check.OK != verified || check.Skipped || check.Message == "" || (!verified && check.Hint == "") {
				t.Errorf("invalid cli_version readiness check for status %q", status)
			}
			return
		}
	}
	t.Error("readiness omitted the cli_version check")
}

func testRegistrationPolicy(t *testing.T, reg registry.Registration) {
	t.Helper()
	defaults, caps := reg.SecurityDefaults, reg.Capabilities
	baseline := executor.Policy{
		RequireNativeSandbox:    defaults.NativeSandboxEnforced,
		RequireNetworkIsolation: defaults.NetworkIsolated,
		SandboxMode:             defaults.SandboxMode,
		ApprovalMode:            defaults.ApprovalMode,
	}
	noResources := executor.ManagedResources{}
	if err := reg.ValidatePolicy(baseline, noResources); err != nil {
		t.Fatalf("baseline policy rejected: %v", err)
	}

	unsupported := func(name string, policy executor.Policy, resources executor.ManagedResources) {
		t.Helper()
		err := reg.ValidatePolicy(policy, resources)
		var failure *executor.ExecutionError
		if !errors.As(err, &failure) || failure.Kind != executor.FailurePolicyUnsupported {
			t.Errorf("%s: expected FailurePolicyUnsupported, got %v", name, err)
		}
	}
	if !caps.NativeSandbox {
		policy := baseline
		policy.RequireNativeSandbox = true
		unsupported("native sandbox requirement", policy, noResources)
	}
	if !caps.NetworkIsolation {
		policy := baseline
		policy.RequireNetworkIsolation = true
		unsupported("network isolation requirement", policy, noResources)
	}
	if defaults.NativeSandboxEnforced {
		for _, mode := range []string{"none", "unrestricted"} {
			if mode != baseline.SandboxMode {
				policy := baseline
				policy.SandboxMode = mode
				unsupported("sandbox override "+mode, policy, noResources)
			}
		}
	}
	if defaults.NetworkIsolated {
		policy := baseline
		policy.NetworkAccess = true
		unsupported("network access override", policy, noResources)
	}
	if defaults.ApprovalMode != "" {
		policy := baseline
		policy.ApprovalMode = "never-ask-untrusted-override"
		if policy.ApprovalMode == baseline.ApprovalMode {
			policy.ApprovalMode = "unrestricted"
		}
		unsupported("approval mode override", policy, noResources)
	}

	skills := executor.ManagedResources{SkillsDir: "skills"}
	if caps.ManagedSkills {
		if err := reg.ValidatePolicy(baseline, skills); err != nil {
			t.Errorf("managed skills rejected: %v", err)
		}
	} else {
		unsupported("managed skills directory", baseline, skills)
		unsupported("managed skill digests", baseline, executor.ManagedResources{
			SkillDigests: map[string]string{"fixture/SKILL.md": strings.Repeat("a", 64)},
		})
	}
	mcp := executor.ManagedResources{MCPEnabled: true}
	if caps.ManagedMCP {
		if err := reg.ValidatePolicy(baseline, mcp); err != nil {
			t.Errorf("managed MCP rejected: %v", err)
		}
	} else {
		unsupported("managed MCP", baseline, mcp)
	}
}
