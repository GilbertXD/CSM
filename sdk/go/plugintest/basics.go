package plugintest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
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
		Preflight: new(false),
	})
	if err != nil || !ready.OK {
		t.Fatalf("offline readiness: %+v, %v", ready, err)
	}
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
		if !filepath.IsLocal(name) || name == "." {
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
