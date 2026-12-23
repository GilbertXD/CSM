package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
)

// Rechecks are allowed to execute pinned checks, never the builder.
func TestBlockedVerifierRecheck(t *testing.T) {
	f := newPlanFixture(t)
	marker := filepath.Join(t.TempDir(), "ready")
	helper := writeResponseFile(t, `import os,sys
if not os.path.exists(sys.argv[1]):
 print("failed to load config. EPERM: open node_modules/.vite-temp/cache.mjs",file=sys.stderr)
 sys.exit(1)
`)
	v := f.call(10, "run", "--run-id", "blocked", "--workspace", f.repo, "--task", "sample", "--builder-executor", "fake", "--allow-unverified-env", "--verify-cmd", "python3 -B \""+helper+"\" "+marker, "--max-live-turns", "1")
	if v.Interrupt.Kind != "verification_blocked" || len(f.probe.calls) != 1 || v.Checks[0].Action != "pause" || v.Checks[0].Category == "" {
		t.Fatal(v.Interrupt, v.Checks)
	}
	again := f.resume(10, v, "reverify")
	if again.Interrupt.Kind != "verification_blocked" || again.Interrupt.ID == v.Interrupt.ID || len(f.probe.calls) != 1 || len(again.Checks) != 2 {
		t.Fatal(again.Interrupt, again.Checks)
	}
	f.resume(1, v, "reverify")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	done := f.resume(10, again, "reverify")
	if done.Interrupt.Kind != "review_required" || len(f.probe.calls) != 1 || done.Interrupt.Commit != v.Interrupt.Commit || len(done.Checks) != 3 || done.ReworkCount != 0 {
		t.Fatal(done.Interrupt, done.Checks)
	}
	f.resume(0, done, "approve")
}

func TestBlockedVerifierReplacement(t *testing.T) {
	f := newPlanFixture(t)
	v := f.call(10, "run", "--run-id", "blocked", "--workspace", f.repo, "--task", "sample", "--builder-executor", "fake", "--allow-unverified-env", "--verify-cmd", "false")
	if v.Interrupt.Kind != "verification_blocked" || v.Checks[0].Category != "unknown" {
		t.Fatal(v.Interrupt, v.Checks)
	}
	spec := writeResponseFile(t, `[{"id":"`+v.Checks[0].ID+`","kind":"custom","argv":["true"]}]`)
	done := f.resume(10, v, "reverify", "--verify-spec", spec)
	if done.Revision != 2 || done.Interrupt.Kind != "review_required" || len(f.probe.calls) != 1 || done.Interrupt.Commit != v.Interrupt.Commit || len(done.Checks) != 2 || done.Checks[0].Report.CommandSetSHA256 == done.Checks[1].Report.CommandSetSHA256 {
		t.Fatal(done.Interrupt, done.Checks)
	}
	f.resume(0, done, "approve")
}

func TestNoProgressStopsBeforeSecondRepair(t *testing.T) {
	f := newPlanFixture(t)
	f.p.Budgets.PerTask.Verify = 4
	f.p.Verification.Checks[2].Targets = []string{"api"}
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		if name == "server" {
			return os.WriteFile(filepath.Join(req.Workspace, name, "value.txt"), []byte("broken"), 0600)
		}
		return nil
	}
	v := f.start(10, "no-progress")
	if v.Interrupt.Kind != "verification_blocked" || len(f.probe.calls) != 3 || v.ReworkCount != 1 || !strings.Contains(v.Interrupt.Reason, "progress") {
		t.Fatal(v.Interrupt, v.Checks)
	}
}

func TestMissingVerifierStops(t *testing.T) {
	f := newPlanFixture(t)
	v := f.call(10, "run", "--run-id", "missing-check", "--workspace", f.repo, "--task", "sample", "--builder-executor", "fake", "--allow-unverified-env", "--verify-cmd", "csm-fixture-no-such-command")
	if v.Interrupt.Kind != "verification_blocked" || v.Checks[0].Category != "env_error" || len(f.probe.calls) != 1 {
		t.Fatal(v.Interrupt, v.Checks)
	}
	f.resume(1, v, "approve")
}
