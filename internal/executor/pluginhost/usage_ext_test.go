package pluginhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestCEPPExtendedCapabilitiesAndUsageCompatibilityMatrix(t *testing.T) {
	// 1. Legacy plugin (implements CEPP v2 handshake and returns -32601 for unknown methods):
	//    New host receives RPCMethodNotFound and gracefully falls back to (nil, false, nil).
	legacySrc := filepath.Join(t.TempDir(), "legacy")
	legacyMeta := metadata("legacy-plugin", "0.1.0")
	legacyMetaJSON, _ := json.Marshal(legacyMeta)
	legacyScript := `#!/bin/sh
IFS= read -r line
case "$line" in
  *'"plugin/handshake"'*)
    printf '{"jsonrpc":"2.0","id":1,"result":%s}\n' ` + shellQuote(string(legacyMetaJSON)) + `
    ;;
  *)
    printf '{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}\n'
    ;;
esac
`
	writePackage(t, legacySrc, legacyMeta, legacyScript)
	store := newTestStore(t)
	legacyInstalled, err := store.Install(t.Context(), legacySrc)
	if err != nil {
		t.Fatal(err)
	}
	caps, supported, err := store.DescribeCapabilities(t.Context(), legacyMeta.Name, cepp.DescribeCapabilitiesParams{
		Config: json.RawMessage(`{}`), CLIVersion: "1.0.0", AuthMode: cepp.AuthNone,
	})
	if err != nil || supported || caps != nil {
		t.Fatalf("legacy plugin capabilities/describe should gracefully return unsupported: caps=%+v supported=%v err=%v", caps, supported, err)
	}
	baseUsage := cepp.Usage{Known: true, InputTokens: 1000, CachedInputTokens: 400, OutputTokens: 200, TotalTokens: 1200, ReasoningOutputTokens: 80}
	detail, ok, err := store.FetchUsageDetail(t.Context(), legacyInstalled, cepp.UsageDetailParams{
		StepID: "step-001", StepArtifactDir: t.TempDir(), BaseUsage: baseUsage,
	}, executor.NewRedactorForValues(nil), false)
	if err != nil || ok || detail != nil {
		t.Fatalf("legacy plugin usage/detail should fall back cleanly: detail=%+v ok=%v err=%v", detail, ok, err)
	}
	// If previously negotiated (requireSupported=true) and method disappeared -> MUST error!
	if _, _, err := store.FetchUsageDetail(t.Context(), legacyInstalled, cepp.UsageDetailParams{
		StepID: "step-001", StepArtifactDir: t.TempDir(), BaseUsage: baseUsage,
	}, executor.NewRedactorForValues(nil), true); err == nil {
		t.Fatal("expected error when previously negotiated usage/detail method disappears")
	}

	// 2. New plugin implementing capabilities/describe and step-bound usage/detail:
	newSrc := filepath.Join(t.TempDir(), "modern")
	newMeta := metadata("modern-plugin", "0.2.0")
	metaJSON, _ := json.Marshal(newMeta)
	script := `#!/bin/sh
IFS= read -r line
case "$line" in
  *'"plugin/handshake"'*)
    printf '{"jsonrpc":"2.0","id":1,"result":%s}\n' ` + shellQuote(string(metaJSON)) + `
    ;;
  *'"capabilities/describe"'*)
    printf '{"jsonrpc":"2.0","id":1,"result":{"mcp_transports":["stdio"],"usage":{"extended_usage_method":true,"source":"native_event","scope":"per_call","input_includes_cached":true,"input_includes_cache_write":true,"output_includes_reasoning":true,"supports_cached_input":true,"supports_cache_write":true,"supports_reasoning_tokens":true,"supports_provider_requests":true}}}\n'
    ;;
  *'"usage/detail"'*)
    case "$line" in
      *'"step-secret"'*)
        printf '{"jsonrpc":"2.0","id":1,"result":{"step_id":"step-secret","base_usage":{"known":true,"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"total_tokens":1200,"reasoning_output_tokens":80},"source":"native_event","scope":"per_call","raw_usage":{"leak":"TOPSECRET"}}}\n'
        ;;
      *'"step-mismatch"'*)
        printf '{"jsonrpc":"2.0","id":1,"result":{"step_id":"step-other","base_usage":{"known":true,"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"total_tokens":1200,"reasoning_output_tokens":80},"source":"native_event","scope":"per_call"}}\n'
        ;;
      *)
        printf '{"jsonrpc":"2.0","id":1,"result":{"step_id":"step-001","base_usage":{"known":true,"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"total_tokens":1200,"reasoning_output_tokens":80},"input_includes_cached":true,"input_includes_cache_write":true,"output_includes_reasoning":true,"cache_write_tokens":100,"provider_requests":2,"provider_request_scope":"provider_requests","source":"native_event","scope":"per_call","provider":"synthetic","model":"synth-v1","billing_mode":"api_metered","raw_usage":{"cache_write":100}}}\n'
        ;;
    esac
    ;;
  *)
    printf '{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}\n'
    ;;
esac
`
	writePackage(t, newSrc, newMeta, script)
	modernInstalled, err := store.Install(t.Context(), newSrc)
	if err != nil {
		t.Fatal(err)
	}
	caps, supported, err = store.DescribeCapabilities(t.Context(), newMeta.Name, cepp.DescribeCapabilitiesParams{
		Config: json.RawMessage(`{}`), CLIVersion: "1.0.0", AuthMode: cepp.AuthNone,
	})
	if err != nil || !supported || caps == nil || !caps.Usage.ExtendedUsageMethod {
		t.Fatalf("modern capabilities/describe failed: caps=%+v supported=%v err=%v", caps, supported, err)
	}
	detail, ok, err = store.FetchUsageDetail(t.Context(), modernInstalled, cepp.UsageDetailParams{
		StepID: "step-001", StepArtifactDir: t.TempDir(), BaseUsage: baseUsage,
	}, executor.NewRedactorForValues([]string{"TOPSECRET"}), true)
	if err != nil || !ok || detail == nil || detail.CacheWriteTokens == nil || *detail.CacheWriteTokens != 100 || detail.ProviderRequests == nil || *detail.ProviderRequests != 2 {
		t.Fatalf("modern usage/detail failed: detail=%+v ok=%v err=%v", detail, ok, err)
	}

	// Mismatched step_id rejected!
	if _, _, err := store.FetchUsageDetail(t.Context(), modernInstalled, cepp.UsageDetailParams{
		StepID: "step-mismatch", StepArtifactDir: t.TempDir(), BaseUsage: baseUsage,
	}, executor.NewRedactorForValues(nil), true); err == nil || !strings.Contains(err.Error(), "bind") {
		t.Fatalf("expected step binding mismatch error, got %v", err)
	}

	// Leaked secret in raw_usage rejected!
	if _, _, err := store.FetchUsageDetail(t.Context(), modernInstalled, cepp.UsageDetailParams{
		StepID: "step-secret", StepArtifactDir: t.TempDir(), BaseUsage: baseUsage,
	}, executor.NewRedactorForValues([]string{"TOPSECRET"}), true); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("expected secret leak rejection, got %v", err)
	}
}

func TestExecutePopulatesUsageDetailForModernPlugin(t *testing.T) {
	meta := hostFixtureMetadata()
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthNone}, DefaultMode: cepp.AuthNone}
	meta.EnvironmentContract.SandboxOwner = cepp.SandboxConfiguration
	meta.SecurityDefaults = cepp.SecurityBoundary{SandboxMode: "workspace-write", ApprovalMode: "never"}
	meta.VersionSupport = cepp.VersionSupport{VerifiedVersions: []string{"1.0.0"}, MinVersion: "1.0.0"}

	inc := true
	cw := int64(150)
	reqs := int64(4)
	baseUsage := cepp.Usage{Known: true, InputTokens: 1000, CachedInputTokens: 400, OutputTokens: 200, TotalTokens: 1200}
	local := cepp.InspectLocalResult{
		EffectiveConfig:   meta.DefaultConfig,
		Binary:            cepp.BinaryInfo{Available: true, ResolvedPath: "/bin/echo", Source: "PATH"},
		AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true),
	}
	capsReply := cepp.DescribeCapabilitiesResult{
		MCPTransports: []string{"stdio"},
		Usage: &cepp.UsageCapabilities{
			ExtendedUsageMethod:      true,
			Source:                   "native_event",
			Scope:                    "per_call",
			InputIncludesCached:      &inc,
			InputIncludesCacheWrite:  &inc,
			SupportsCachedInput:      true,
			SupportsCacheWrite:       true,
			SupportsProviderRequests: true,
		},
	}
	execReply := cepp.ExecuteRunResult{
		OK:          new(true),
		ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone},
		Output:      &cepp.AgentOutput{Text: "ok"},
		Reported: &cepp.ExecutionReport{
			SecurityBoundary: meta.SecurityDefaults,
			Usage:            baseUsage,
		},
	}
	detailReply := cepp.UsageDetailResult{
		StepID:                  "step-exec-1",
		BaseUsage:               baseUsage,
		InputIncludesCached:     &inc,
		InputIncludesCacheWrite: &inc,
		CacheWriteTokens:        &cw,
		ProviderRequests:        &reqs,
		ProviderRequestScope:    "model_turns",
		Source:                  "native_event",
		Scope:                   "per_call",
		Provider:                "deepseek",
		Model:                   "deepseek-flash",
	}
	body := hostFixtureReply(t, cepp.MethodInspectLocal, local, "") +
		hostFixtureReply(t, cepp.MethodDescribeCapabilities, capsReply, "") +
		hostFixtureReply(t, cepp.MethodExecuteRun, execReply, "") +
		hostFixtureReply(t, cepp.MethodReadUsageDetail, detailReply, "")

	reg, _ := installHostFixture(t, meta, body)
	ex, err := reg.Build(meta.DefaultConfig, registry.BuildOptions{Auth: registry.AuthSelector{Mode: registry.AuthNone}})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	sess := filepath.Join(root, "sess")
	art := filepath.Join(root, "art")
	for _, d := range []string{ws, sess, art} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	res, err := ex.Execute(t.Context(), executor.ExecuteRequest{
		StepID:    "step-exec-1",
		Workspace: ws,
		Prompt:    "hi",
		Dirs:      executor.ExecutionDirs{SessionDataDir: sess, StepArtifactDir: art},
		Policy:    executor.Policy{SandboxMode: meta.SecurityDefaults.SandboxMode, ApprovalMode: "never"},
	})
	if err != nil || !res.OK {
		t.Fatalf("Execute failed: res=%+v err=%v", res, err)
	}
	d := res.Observed.UsageDetail
	if d == nil || d.CacheWriteTokens == nil || *d.CacheWriteTokens != 150 || d.ProviderRequests == nil || *d.ProviderRequests != 4 || d.Provider != "deepseek" || d.Model != "deepseek-flash" {
		t.Fatalf("expected Execute to populate UsageDetail, got %+v", d)
	}
}

func TestUsageDetailRedactorAllowsNonSecretDotenvConfigButBlocksCredentials(t *testing.T) {
	dotenvPath := filepath.Join(t.TempDir(), "hermes.env")
	content := "HERMES_PROVIDER=deepseek\nLLM_MODEL=deepseek-flash\nENABLE_FOO=true\nDEEPSEEK_API_KEY=sk-live-secret-999999\n"
	if err := os.WriteFile(dotenvPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	r := usageDetailRedactor(registry.AuthSelector{Mode: registry.AuthFile, AuthSource: dotenvPath}, nil, []string{"/tmp/private-sess"})
	safeJSON := `{"provider":"deepseek","model":"deepseek-flash","completed":true}`
	if r.String(safeJSON) != safeJSON {
		t.Fatalf("non-secret dotenv config values must not trigger false-positive redaction: %s", r.String(safeJSON))
	}
	leakedJSON := `{"provider":"deepseek","raw":"sk-live-secret-999999"}`
	if r.String(leakedJSON) == leakedJSON {
		t.Fatal("real API key from dotenv file must be detected and redacted")
	}
}
