package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type observedBuilder struct {
	dummyCLIExecutor
	preflight, executed []executor.Policy
}

func (o *observedBuilder) Preflight(_ context.Context, r executor.PreflightRequest) error {
	o.preflight = append(o.preflight, r.Policy)
	return nil
}
func (o *observedBuilder) Execute(ctx context.Context, r executor.ExecuteRequest) (executor.ExecuteResult, error) {
	o.executed = append(o.executed, r.Policy)
	return o.dummyCLIExecutor.Execute(ctx, r)
}

func TestUsabilityInputs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	state, work := t.TempDir(), t.TempDir()
	t.Setenv("CSM_STATE_DIR", state)
	t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_model":"test-model","default_effort":"high","proxy":{"https_proxy":"http://127.0.0.1:7897"}}`))
	reg := dummyRegistration(t)
	var checks []registry.CheckRequest
	var prepared []registry.RunConfig
	check := reg.Check
	reg.Check = func(ctx context.Context, r registry.CheckRequest) registry.ReadinessReport {
		checks = append(checks, r)
		return check(ctx, r)
	}
	reg.PrepareRun = func(ctx context.Context, r registry.RunConfig) (registry.RunConfig, error) {
		prepared = append(prepared, r)
		return r, nil
	}
	obs := new(observedBuilder)
	reg.Build = func(json.RawMessage, registry.BuildOptions) (executor.Executor, error) { return obs, nil }
	regs := registry.New()
	if err := regs.Register(reg); err != nil {
		t.Fatal(err)
	}
	call := func(want int, args ...string) []byte {
		t.Helper()
		var out, diagnostics bytes.Buffer
		code := RunWithRegistry(t.Context(), regs, args, &out, &diagnostics)
		if code != want || bytes.Contains(append(out.Bytes(), diagnostics.Bytes()...), []byte("127.0.0.1:7897")) {
			t.Fatalf("%v exit=%d: %s %s", args, code, &out, &diagnostics)
		}
		return out.Bytes()
	}
	call(0, "instances", "create", "--name", "fixture", "--executor", "dummy")
	call(0, "executors", "check", "dummy")
	call(0, "instances", "check", "fixture")
	for _, c := range checks {
		if c.Policy.Model != "test-model" || c.Policy.Effort != "high" {
			t.Fatalf("lost inherited settings: %+v", c.Policy)
		}
	}
	call(0, "executors", "check", "dummy", "--effort=high")
	call(0, "instances", "check", "fixture", "--model=", "--effort=")
	if len(checks) != 4 || checks[3].Policy.Model != "" || checks[3].Policy.Effort != "" {
		t.Fatal("check did not preserve explicit empty flags")
	}
	run := []string{"run", "--task", "fixture", "--workspace", work, "--builder-executor", "dummy"}
	call(0, run...)
	call(0, append(run, "--builder-model=", "--builder-effort=")...)
	var p workflow.RunResult
	if err := json.Unmarshal(call(10, append(run, "--planner-mode", "external", "--builder-instance", "fixture")...), &p); err != nil {
		t.Fatal(err)
	}
	call(0, "resume", "--run-id", p.RunID, "--interrupt-id", p.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
	if len(obs.executed) != 3 || len(obs.preflight) != 3 || len(prepared) < 3 {
		t.Fatal("unexpected call counts")
	}
	for i, v := range obs.executed {
		model, effort := "test-model", "high"
		if i == 1 {
			model, effort = "", ""
		}
		if v.Model != model || v.Effort != effort || obs.preflight[i].Model != model || v.Env["HTTPS_PROXY"] != "http://127.0.0.1:7897" {
			t.Fatalf("invocation %d: %+v", i, v)
		}
	}
	t.Setenv("CSM_STATE_DIR", filepath.Join(work, "runs"))
	call(1, append(run, "--run-id", "nested")...)
	if _, err := os.Stat(filepath.Join(work, "runs", "nested")); !os.IsNotExist(err) || len(obs.executed) != 3 {
		t.Fatalf("late overlap: %v", err)
	}
}

func TestPreviewAndLaunchBoundaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	root := t.TempDir()
	direct := filepath.Join(root, "project")
	if err := os.Mkdir(direct, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(direct, alias); err != nil {
		t.Fatal(err)
	}
	repo, _ := initWorktreeFixtureRepo(t)
	refs := worktreeFixtureGit(t, repo, "show-ref")
	for _, tc := range []struct {
		mode, work, state, reason string
		extra                     []string
	}{
		{"direct", direct, filepath.Join(direct, "runs"), "path_overlap", nil},
		{"direct", direct, filepath.Join(alias, "runs"), "path_overlap", nil},
		{"direct", direct, filepath.Join(root, "project2"), "", nil},
		{"direct", direct, filepath.Join(root, "state"), "policy_unsupported", []string{"--builder-session-action=continue"}},
		{"direct", direct, filepath.Join(root, "skills"), "policy_unsupported", []string{"--run-skills-dir", root}},
		{"worktree", repo, filepath.Join(root, "git"), "", nil},
	} {
		args := append([]string{"run", "--task", "preview", "--run-id", "test", "--workspace", tc.work, "--workspace-mode", tc.mode, "--state-dir", tc.state, "--builder-executor=fake"}, tc.extra...)
		for _, dry := range []bool{true, false} {
			if !dry && tc.reason == "" {
				continue
			}
			var out, diag bytes.Buffer
			opts := args
			if dry {
				opts = append(args, "--dry-run")
			}
			code := Run(t.Context(), opts, &out, &diag)
			if tc.reason == "" && (code != 0 || !bytes.Contains(out.Bytes(), []byte("dry_run"))) || tc.reason != "" && (code != 1 || !bytes.Contains(out.Bytes(), []byte(tc.reason))) {
				t.Fatalf("%v: %d %s %s", opts, code, &out, &diag)
			}
			assertWorktreeFixtureAbsent(t, tc.state)
		}
	}
	if worktreeFixtureGit(t, repo, "show-ref") != refs {
		t.Fatal("preview changed Git refs")
	}
}
