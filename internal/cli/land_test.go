package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func landCall(t *testing.T, code int, id string, extra ...string) map[string]any {
	t.Helper()
	args := append([]string{"runs", "land", "--run-id", id, "--branch", "main"}, extra...)
	return productCommand(t, code, args...)
}

func TestLandPreviewPinApplyAndCleanup(t *testing.T) {
	f := newPlanFixture(t)
	paused := f.start(10, "land")
	landCall(t, 1, paused.ID)
	v := f.resume(0, paused, "approve")
	tip := v.Delivery.FinalCommit
	check := func(want string) {
		t.Helper()
		if got := worktreeFixtureGit(t, f.repo, "rev-parse", "HEAD"); got != want {
			t.Fatalf("HEAD %s, want %s", got, want)
		}
	}
	p := landCall(t, 0, v.ID)
	if p["status"] != "ready" || p["repo"] != f.repo || p["commit"] != tip || p["expected_head"] != v.Base || p["branch"] != "main" {
		t.Fatalf("preview: %v", p)
	}
	landCall(t, 1, v.ID, "--apply")
	landCall(t, 1, v.ID, "--cleanup")
	landCall(t, 1, v.ID, "--apply", "--expected-head", v.Base, "--commit", v.Base)
	landCall(t, 1, v.ID, "--apply", "--expected-head", tip, "--commit", tip)
	check(v.Base)
	assertWorktreeFixtureAbsent(t, filepath.Join(f.repo, "server", "value.txt"))
	ignored := filepath.Join(v.Trees[len(v.Trees)-1].Spec.WorktreePath, "notes.ignored")
	writeWorktreeFixtureFile(t, ignored, "keep")
	args := []string{"--apply", "--expected-head", v.Base, "--commit", tip, "--cleanup"}
	got := landCall(t, 1, v.ID, args...)
	if got["status"] != "landed" || got["cleanup_error"] == nil || got["ok"] != false {
		t.Fatalf("landing and refused cleanup must be distinct: %v", got)
	}
	check(tip)
	if data, err := os.ReadFile(ignored); err != nil || string(data) != "keep" {
		t.Fatalf("ignored file lost: %q %v", data, err)
	}
	for _, tree := range v.Trees {
		if _, err := os.Stat(tree.Spec.WorktreePath); err != nil {
			t.Fatalf("partially cleaned %s: %v", tree.Task, err)
		}
	}
	if err := os.Remove(ignored); err != nil {
		t.Fatal(err)
	}
	if got := landCall(t, 0, v.ID, args...); got["status"] != "already_landed" || got["cleaned"] != true {
		t.Fatalf("replay: %v", got)
	}
	for _, tree := range v.Trees {
		assertWorktreeFixtureAbsent(t, tree.Spec.WorktreePath)
	}
	if got := landCall(t, 0, v.ID); got["status"] != "already_landed" || got["expected_head"] != tip {
		t.Fatalf("after cleanup: %v", got)
	}
	if got := worktreeFixtureGit(t, f.repo, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty checkout: %s", got)
	}
	if data, err := os.ReadFile(filepath.Join(f.repo, "server", "value.txt")); err != nil || string(data) != "ready\n" {
		t.Fatalf("checkout: %q %v", data, err)
	}
}

func TestLandAfterExplicitCleanup(t *testing.T) {
	f := newPlanFixture(t)
	v := f.resume(0, f.start(10, "cleaned"), "approve")
	f.call(0, "runs", "cleanup", "--run-id", v.ID)
	tip := v.Delivery.FinalCommit
	landCall(t, 0, v.ID)
	args := []string{"--apply", "--expected-head", v.Base, "--commit", tip}
	report := filepath.Join(os.Getenv("CSM_STATE_DIR"), v.ID, "artifacts", v.Results["review"].Reports[0].VerifyID, "report.json")
	saved := readExecutorFile(t, report)
	writeWorktreeFixtureFile(t, report, "{}")
	landCall(t, 1, v.ID, args...)
	writeWorktreeFixtureFile(t, report, string(saved))
	worktreeFixtureGit(t, f.repo, "update-ref", "refs/heads/"+v.Delivery.Branch, v.Base, tip)
	landCall(t, 1, v.ID, args...)
	if got := worktreeFixtureGit(t, f.repo, "rev-parse", "HEAD"); got != v.Base {
		t.Fatal("moved target without intact evidence")
	}
	worktreeFixtureGit(t, f.repo, "update-ref", "refs/heads/"+v.Delivery.Branch, tip, v.Base)
	if got := landCall(t, 0, v.ID, args...); got["status"] != "landed" {
		t.Fatalf("landing after cleanup: %v", got)
	}
}
