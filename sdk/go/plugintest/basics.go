package plugintest

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// BasicCheckConfig supplies a ready execution with a synthetic credential and
// a slow execution that emits an event before waiting for cancellation.
type BasicCheckConfig struct {
	Run           cepp.ExecuteRunParams
	CancelableRun cepp.ExecuteRunParams
	Secret        string
	Timeout       time.Duration
}

// CheckBasics exercises developer-side CEPP behavior. Passing this check
// confers no admission or verification status.
func CheckBasics(t *testing.T, h *Harness, cfg BasicCheckConfig) {
	t.Helper()
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(t.Context(), cfg.Timeout)
	defer cancel()
	meta, err := h.Handshake(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := meta.Validate(); err != nil {
		t.Fatal(err)
	}
	err = h.Call(ctx, cepp.MethodHandshake, map[string]any{
		"protocol_version": cepp.ProtocolVersion, "unexpected": true,
	}, new(cepp.PluginMetadata))
	var rpc *RPCError
	if !errors.As(err, &rpc) || rpc.Code != cepp.RPCInvalidParams {
		t.Fatalf("unknown handshake field: %v", err)
	}
	valid, err := h.ValidateConfig(ctx, cepp.ConfigParams{Config: cfg.Run.Config})
	if err != nil || valid.Error != nil {
		t.Fatalf("config validation: %+v, %v", valid, err)
	}
	inspect, err := h.InspectLocal(ctx, cepp.InspectLocalParams{Config: cfg.Run.Config, Auth: cfg.Run.Auth})
	if err != nil || inspect.Error != nil || !inspect.Binary.Available || !inspect.AuthPrerequisites.IsolationCompatible {
		t.Fatalf("local inspection: %+v, %v", inspect, err)
	}
	ready, err := h.CheckReadiness(ctx, cepp.CheckReadinessParams{
		Config: cfg.Run.Config, Auth: cfg.Run.Auth, Workspace: cfg.Run.Workspace,
		Preflight: new(false), TimeoutMs: cfg.Run.Policy.TimeoutMs, Policy: cfg.Run.Policy, Resources: cfg.Run.Resources,
	})
	if err != nil || !ready.OK || ready.CLIVersion == nil || !ready.CLIVersion.ProbeOK {
		t.Fatalf("offline readiness: %+v, %v", ready, err)
	}
	version, err := h.ProbeVersion(ctx, cepp.ConfigParams{Config: cfg.Run.Config})
	if err != nil || !version.ProbeOK {
		t.Fatalf("version probe: %+v, %v", version, err)
	}
	prepared, err := h.PrepareRun(ctx, cepp.PrepareRunParams{Config: cfg.Run.Config, Auth: cfg.Run.Auth})
	if err != nil || prepared.Error != nil || prepared.Auth.Mode != inspect.AuthPrerequisites.ResolvedMode ||
		jsontext.Value(prepared.Config).Kind() != '{' || prepared.DefaultIdleTimeoutMs < 0 {
		t.Fatalf("run preparation: %+v, %v", prepared, err)
	}
	checkFixtures(t, ctx, h, meta)
	var observed []string
	result, err := h.Execute(ctx, cfg.Run, func(event cepp.ExecuteEventParams) {
		observed = append(observed, event.Message, event.RawType)
	})
	if err != nil || result.OK == nil || !*result.OK {
		t.Fatalf("execute round-trip failed: %v", err)
	}
	if cfg.Secret == "" {
		t.Fatal("CheckBasics requires a synthetic redaction credential")
	}
	if result.Output == nil {
		t.Fatal("expected redacted execution output")
	}
	observed = append(observed, result.Output.Text, string(result.Output.Structured), result.Reported.StderrTail)
	artifacts := result.Reported.Artifacts
	if artifacts.StdoutLog == "" || artifacts.StderrLog == "" {
		t.Fatal("expected stdout and stderr log artifacts")
	}
	for _, name := range []string{artifacts.StdoutLog, artifacts.StderrLog} {
		if !isolation.ValidRelativePath(filepath.ToSlash(name)) {
			t.Fatal("unsafe log path")
		}
		content, err := os.ReadFile(filepath.Join(cfg.Run.Dirs.StepArtifactDir, name))
		if err != nil {
			t.Fatal(err)
		}
		observed = append(observed, string(content))
	}
	redacted := false
	for _, value := range observed {
		if strings.Contains(value, cfg.Secret) {
			t.Fatal("execution exposed a synthetic credential")
		}
		redacted = redacted || strings.Contains(value, "[REDACTED]")
	}
	if !redacted {
		t.Fatal("execution did not exercise credential redaction")
	}
	if session := result.Reported.Session; meta.Capabilities.SessionResume && session != nil && session.SessionID != "" {
		continuation := cfg.Run
		continuation.StepID += "-continue"
		continuation.Dirs.StepArtifactDir = t.TempDir()
		if err := os.Chmod(continuation.Dirs.StepArtifactDir, 0o700); err != nil {
			t.Fatal(err)
		}
		continuation.Session = *session
		continuation.Session.Action = cepp.SessionContinue
		continued, err := h.Execute(ctx, continuation, nil)
		if err != nil || continued.OK == nil || !*continued.OK || continued.Reported.Session == nil ||
			continued.Reported.Session.SessionID != session.SessionID {
			t.Fatalf("execution could not continue in its original session data directory: outcome=%s err=%v", continued.Outcome, err)
		}
	}
	var cancelErr error
	sent := false
	result, err = h.Execute(ctx, cfg.CancelableRun, func(_ cepp.ExecuteEventParams) {
		if !sent {
			sent = true
			cancelErr = h.Cancel(cepp.CancelContext)
		}
	})
	if err != nil || cancelErr != nil || !sent || result.Outcome != cepp.OutcomeCanceled {
		t.Fatalf("cancel did not produce a canceled run: outcome=%s err=%v cancel=%v", result.Outcome, err, cancelErr)
	}
}

func checkFixtures(t *testing.T, ctx context.Context, h *Harness, meta cepp.PluginMetadata) {
	t.Helper()
	const canaryToken = "plugintest-isolation-canary"
	home, effects := t.TempDir(), t.TempDir()
	fixtures, err := h.VerifyFixtures(ctx, cepp.VerifyFixturesParams{
		SyntheticHome: home, SideEffectDir: effects, CanaryToken: canaryToken, Mode: "offline",
	})
	if err != nil {
		t.Fatalf("verification fixtures: %v", err)
	}
	var paths, canaries []string
	validatePath := func(path string) string {
		t.Helper()
		if filepath.IsAbs(path) {
			var err error
			path, err = filepath.Rel(home, path)
			if err != nil {
				t.Fatal(err)
			}
		}
		path = filepath.ToSlash(path)
		if !isolation.ValidRelativePath(path) || pathCovers("side-effects", path) {
			t.Fatalf("fixture path %q is outside the allowed synthetic home scope", path)
		}
		for _, other := range paths {
			if pathCovers(path, other) || pathCovers(other, path) {
				t.Fatalf("fixture paths %q and %q overlap", path, other)
			}
		}
		paths = append(paths, path)
		return path
	}
	for _, file := range fixtures.CanaryFiles {
		path := validatePath(file.Path)
		if strings.Contains(file.Content, canaryToken) {
			canaries = append(canaries, path)
		}
	}
	for _, probe := range fixtures.SideEffectProbes {
		validatePath(probe.Path)
	}
	if err := fixtures.ValidateStartupProbe(meta.Simulated, meta.EnvironmentContract.ProtectedHostPaths, canaries); err != nil {
		t.Fatal(err)
	}
	for _, protected := range meta.EnvironmentContract.ProtectedHostPaths {
		path := strings.TrimPrefix(protected, "~/")
		if !slices.ContainsFunc(canaries, func(canary string) bool { return pathCovers(path, canary) }) {
			t.Errorf("no fixture canary containing the supplied token covers %q", protected)
		}
	}
}

func pathCovers(parent, path string) bool {
	return path == parent || strings.HasPrefix(path, parent+"/")
}
