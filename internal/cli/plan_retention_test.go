package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

// selfContainedForumFixture builds a minimal CI-friendly repository modeled on
// test5 (database -> backend, frontend -> join -> verify -> review) with real
// Git commits, real worktrees, and real verification commands.
type forumFixture struct {
	*planFixture
	checksFile string
	mu         sync.Mutex
	dbVersion  int
	beCalls    int
	feCalls    int
}

func newForumFixture(t *testing.T, enableRevalidate bool, targets []string, verifyRepairs int) *forumFixture {
	useEmptyCLIConfig(t)
	t.Helper()
	t.Setenv("CSM_STATE_DIR", filepath.Join(t.TempDir(), "runs"))
	repo := t.TempDir()
	worktreeFixtureGit(t, repo, "init", "-b", "main")
	worktreeFixtureGit(t, repo, "config", "user.name", "CSM Test")
	worktreeFixtureGit(t, repo, "config", "user.email", "csm-test@example.com")
	writeWorktreeFixtureFile(t, filepath.Join(repo, "CONTRACT.md"), "# Forum Contract\nreply_missing_author=error\n")
	writeWorktreeFixtureFile(t, filepath.Join(repo, "check_forum.py"), `import sys, db, server
assert db.ping() == "ok"
assert server.handle_request() == "ok:" + db.version_tag()
if hasattr(db, "require_strict_server") and db.require_strict_server:
    assert getattr(server, "supports_strict", False), "backend incompatible with strict db contract"
print("forum-flow passed")
`)
	writeWorktreeFixtureFile(t, filepath.Join(repo, "check_frontend.py"), `import os
data = open("public/app.js").read()
assert "forumReady" in data
print("frontend-syntax passed")
`)
	worktreeFixtureGit(t, repo, "add", ".")
	worktreeFixtureGit(t, repo, "commit", "-m", "init contract and checks")

	checks := []workflow.VerifyCommandSpec{
		{ID: "forum-flow", Kind: "custom", Argv: []string{"python3", "-B", "check_forum.py"}},
		{ID: "frontend-syntax", Kind: "custom", Argv: []string{"python3", "-B", "check_frontend.py"}},
	}
	checksJSON, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	checksFile := writeResponseFile(t, string(checksJSON))

	p := workflow.DefaultTaskPlan()
	p.Version = 2
	p.MaxParallel = 2
	p.Budgets.Run.MaxAttempts = 6
	p.Budgets.Run.MaxReplans = 1
	p.Budgets.PerTask = workflow.TaskBudget{Verify: verifyRepairs, Review: 1, Env: 0, Protocol: 0}
	p.Verification.GlobalPaths = []string{"CONTRACT.md", "check_forum.py", "check_frontend.py"}
	p.Verification.Checks = []workflow.PlanCheck{
		{ID: "forum-flow", Targets: targets},
		{ID: "frontend-syntax"},
	}
	backendTask := workflow.PlanTask{
		ID:        "backend",
		Role:      "builder",
		Executor:  "fake",
		Workspace: "worktree",
		Depends:   []string{"database"},
		Task:      "Implement server.py and README.md per CONTRACT.md",
		Inputs:    []string{"db.py"},
		Outputs:   []string{"server.py", "README.md"},
	}
	if enableRevalidate {
		backendTask.RevalidateWith = []string{"forum-flow"}
	}
	p.Tasks = []workflow.PlanTask{
		{ID: "database", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "Implement db.py", Outputs: []string{"db.py"}},
		{ID: "frontend", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "Implement public/app.js", Outputs: []string{"public/"}},
		backendTask,
		{ID: "join", Kind: "join", Depends: []string{"backend", "frontend"}},
		{ID: "verify", Role: "verifier", Depends: []string{"join"}, Checks: []string{"forum-flow", "frontend-syntax"}},
		{ID: "review", Role: "reviewer", Executor: "external", Depends: []string{"verify"}, Task: "Review integrated commit"},
	}

	ff := &forumFixture{
		planFixture: &planFixture{
			t:         t,
			repo:      repo,
			instances: filepath.Join(t.TempDir(), "instances"),
			p:         p,
		},
		checksFile: checksFile,
	}
	ff.probe = &planProbe{
		Executor: fake.New(fake.Config{}),
		write:    ff.defaultWrite,
	}
	return ff
}

func (ff *forumFixture) defaultWrite(_ string, _ int, req executor.ExecuteRequest) error {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	switch {
	case strings.Contains(req.Prompt, "Task ID: database\n"):
		ff.dbVersion++
		if ff.dbVersion == 1 {
			return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("def ping(): return 'ok'\ndef version_tag(): return 'v1'\n# bug: returns None on invalid author\n"), 0600)
		}
		return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("def ping(): return 'ok'\ndef version_tag(): return 'v1'\n# fixed: raises IntegrityError on invalid author\n"), 0600)
	case strings.Contains(req.Prompt, "Task ID: frontend\n"):
		ff.feCalls++
		if err := os.MkdirAll(filepath.Join(req.Workspace, "public"), 0700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(req.Workspace, "public", "app.js"), []byte("const forumReady = true;\n"), 0600)
	case strings.Contains(req.Prompt, "Task ID: backend\n"):
		ff.beCalls++
		if err := os.WriteFile(filepath.Join(req.Workspace, "server.py"), []byte(fmt.Sprintf("import db\ndef handle_request(): return 'ok:' + db.version_tag()\n# build=%d\n", ff.beCalls)), 0600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(req.Workspace, "README.md"), []byte(fmt.Sprintf("# Forum Backend build %d\n", ff.beCalls)), 0600)
	}
	return nil
}

func (ff *forumFixture) startForum(code int, id string, extra ...string) planView {
	ff.t.Helper()
	data, err := json.Marshal(ff.p)
	if err != nil {
		ff.t.Fatal(err)
	}
	return ff.call(code, append([]string{"run", "--plan", writeResponseFile(ff.t, string(data)), "--verify-spec", ff.checksFile, "--run-id", id, "--workspace", ff.repo, "--instances-dir", ff.instances}, extra...)...)
}

func TestCandidateRetentionBaselineVsEnabled(t *testing.T) {
	// Control group: revalidate_with omitted -> preserves legacy 5-dispatch behavior in the unified schema.
	ctrl := newForumFixture(t, false, nil, 0)
	c1 := ctrl.startForum(10, "forum-ctrl")
	if c1.Schema != storage.StaticSchema || len(ctrl.probe.calls) != 3 || c1.Interrupt.Kind != "review_required" {
		t.Fatalf("control round 1: schema=%d calls=%d interrupt=%+v", c1.Schema, len(ctrl.probe.calls), c1.Interrupt)
	}
	c2 := ctrl.resume(10, c1, "revise", "--target", "database", "--feedback", "raise IntegrityError on missing author")
	if len(ctrl.probe.calls) != 5 || len(c2.Retentions) != 0 || c2.Schema != storage.StaticSchema {
		t.Fatalf("control round 2: calls=%d retentions=%d schema=%d", len(ctrl.probe.calls), len(c2.Retentions), c2.Schema)
	}
	c3 := ctrl.resume(0, c2, "approve")
	if c3.Delivery == nil || c3.Delivery.FinalCommit != c3.Delivery.VerifiedCommit || len(c3.Attempts) != 5 {
		t.Fatalf("control delivery failed: %+v", c3.Delivery)
	}

	// Experimental group: backend declares revalidate_with -> 4 dispatches, byte-for-byte retained server.py & README.md, re-verified & approved.
	exp := newForumFixture(t, true, nil, 0)
	e1 := exp.startForum(10, "forum-exp")
	if e1.Schema != storage.StaticSchema || len(exp.probe.calls) != 3 || e1.Interrupt.Kind != "review_required" {
		t.Fatalf("exp round 1: schema=%d calls=%d interrupt=%+v", e1.Schema, len(exp.probe.calls), e1.Interrupt)
	}
	origBackendTree := e1.Trees[e1.Results["backend"].Source]
	origServer := worktreeFixtureGit(t, origBackendTree.Spec.WorktreePath, "show", e1.Results["backend"].Commit+":server.py")
	origReadme := worktreeFixtureGit(t, origBackendTree.Spec.WorktreePath, "show", e1.Results["backend"].Commit+":README.md")

	e2 := exp.resume(10, e1, "revise", "--target", "database", "--feedback", "raise IntegrityError on missing author")
	if len(exp.probe.calls) != 4 || len(e2.Attempts) != 4 || exp.beCalls != 1 || exp.feCalls != 1 || exp.dbVersion != 2 {
		t.Fatalf("expected 4 dispatches (db=2 fe=1 be=1), got calls=%d attempts=%d db=%d fe=%d be=%d",
			len(exp.probe.calls), len(e2.Attempts), exp.dbVersion, exp.feCalls, exp.beCalls)
	}
	if e2.Interrupt == nil || e2.Interrupt.Kind != "review_required" || e2.Interrupt.Commit == e1.Interrupt.Commit {
		t.Fatalf("expected fresh review_required on new integration commit, got %+v", e2.Interrupt)
	}
	if e2.Results["backend"].PendingRevalidation {
		t.Fatal("backend should be confirmed after passing revalidation")
	}
	if e2.Nodes["frontend"].Disposition != "direct_reuse" || e2.Nodes["backend"].Disposition != "confirmed" {
		t.Fatalf("unexpected dispositions: fe=%+v be=%+v", e2.Nodes["frontend"], e2.Nodes["backend"])
	}
	if len(e2.Retentions) != 1 || e2.Retentions[0].Disposition != "confirmed" || e2.Retentions[0].VerifiedCommit != e2.Interrupt.Commit || len(e2.Retentions[0].Reports) != 2 {
		t.Fatalf("unexpected retention record: %+v", e2.Retentions)
	}
	// Candidate commit message must not claim "accepted".
	candTree := e2.Trees[e2.Results["backend"].Source]
	candMsg := worktreeFixtureGit(t, candTree.Spec.WorktreePath, "log", "-1", "--pretty=%s", e2.Results["backend"].Commit)
	if strings.Contains(strings.ToLower(candMsg), "accepted") {
		t.Fatalf("candidate commit mislabeled as accepted: %q", candMsg)
	}
	// Retained server.py and README.md must match v1 byte-for-byte, and original worktree must remain intact.
	newServer := worktreeFixtureGit(t, candTree.Spec.WorktreePath, "show", e2.Results["backend"].Commit+":server.py")
	newReadme := worktreeFixtureGit(t, candTree.Spec.WorktreePath, "show", e2.Results["backend"].Commit+":README.md")
	if newServer != origServer || newReadme != origReadme {
		t.Fatalf("retained files drifted")
	}
	if worktreeFixtureGit(t, origBackendTree.Spec.WorktreePath, "rev-parse", "HEAD") != e1.Results["backend"].Commit {
		t.Fatal("original backend worktree was modified")
	}
	// Old interrupt cannot approve the new commit.
	exp.resume(1, e1, "approve")
	e3 := exp.resume(0, e2, "approve")
	if e3.Delivery == nil || e3.Delivery.FinalCommit != e2.Interrupt.Commit || e3.Delivery.VerifiedCommit != e3.Delivery.FinalCommit || len(exp.probe.calls) != 4 {
		t.Fatalf("unexpected delivery: %+v calls=%d", e3.Delivery, len(exp.probe.calls))
	}
}

func TestCandidateRetentionCompatibilityFailureAndRepair(t *testing.T) {
	// Unique owner (backend) with verify_repairs=1: repairs in place on retained candidate code once, then passes full revalidation.
	ff := newForumFixture(t, true, []string{"backend"}, 1)
	var repairPrompt string
	var sawRetainedServer bool
	ff.probe.write = func(mod string, n int, req executor.ExecuteRequest) error {
		ff.mu.Lock()
		defer ff.mu.Unlock()
		switch {
		case strings.Contains(req.Prompt, "Task ID: database\n"):
			ff.dbVersion++
			if ff.dbVersion == 1 {
				return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("def ping(): return 'ok'\ndef version_tag(): return 'v1'\n"), 0600)
			}
			// Breaking change: requires supports_strict = True in server.py
			return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("require_strict_server = True\ndef ping(): return 'ok'\ndef version_tag(): return 'v1'\n"), 0600)
		case strings.Contains(req.Prompt, "Task ID: frontend\n"):
			ff.feCalls++
			_ = os.MkdirAll(filepath.Join(req.Workspace, "public"), 0700)
			return os.WriteFile(filepath.Join(req.Workspace, "public", "app.js"), []byte("const forumReady = true;\n"), 0600)
		case strings.Contains(req.Prompt, "Task ID: backend\n"):
			ff.beCalls++
			if ff.beCalls == 1 {
				_ = os.WriteFile(filepath.Join(req.Workspace, "README.md"), []byte("# v1 readme\n"), 0600)
				return os.WriteFile(filepath.Join(req.Workspace, "server.py"), []byte("import db\ndef handle_request(): return 'ok:' + db.version_tag()\n# v1-marker\n"), 0600)
			}
			// Targeted repair on retained candidate: verify retained v1 server.py is already present!
			repairPrompt = req.Prompt
			existing, err := os.ReadFile(filepath.Join(req.Workspace, "server.py"))
			if err == nil && strings.Contains(string(existing), "v1-marker") {
				sawRetainedServer = true
			}
			return os.WriteFile(filepath.Join(req.Workspace, "server.py"), []byte(string(existing)+"supports_strict = True\n"), 0600)
		}
		return nil
	}
	r1 := ff.startForum(10, "compat-repair")
	r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "enable strict mode")
	if len(ff.probe.calls) != 5 || ff.beCalls != 2 || r2.Used["backend"].Verify != 1 || r2.ReworkCount != 2 {
		t.Fatalf("expected 1 targeted repair on backend: calls=%d be=%d used=%+v reworks=%d", len(ff.probe.calls), ff.beCalls, r2.Used, r2.ReworkCount)
	}
	if !sawRetainedServer {
		t.Fatal("targeted verify_repair did not run on retained candidate worktree")
	}
	for _, want := range []string{"forum-flow", "report SHA-256", "server.py", "retained candidate outputs in place"} {
		if !strings.Contains(repairPrompt, want) {
			t.Fatalf("repair prompt missing %q:\n%.1200s", want, repairPrompt)
		}
	}
	if len(r2.Retentions) != 1 || r2.Retentions[0].Disposition != "repaired" || r2.Retentions[0].RepairAttemptID != 5 {
		t.Fatalf("expected repaired retention record: %+v", r2.Retentions)
	}
	r3 := ff.resume(0, r2, "approve")
	if r3.Delivery == nil || r3.Delivery.FinalCommit != r3.Delivery.VerifiedCommit {
		t.Fatalf("repair delivery failed: %+v", r3.Delivery)
	}
}

func TestCandidateRetentionAmbiguousZeroBudgetAndConsecutiveFailures(t *testing.T) {
	breakingWrite := func(ff *forumFixture) {
		ff.probe.write = func(mod string, n int, req executor.ExecuteRequest) error {
			ff.mu.Lock()
			defer ff.mu.Unlock()
			switch {
			case strings.Contains(req.Prompt, "Task ID: database\n"):
				ff.dbVersion++
				if ff.dbVersion == 1 {
					return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("def ping(): return 'ok'\ndef version_tag(): return 'v1'\n"), 0600)
				}
				return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("require_strict_server = True\ndef ping(): return 'ok'\ndef version_tag(): return 'v1'\n"), 0600)
			case strings.Contains(req.Prompt, "Task ID: frontend\n"):
				ff.feCalls++
				_ = os.MkdirAll(filepath.Join(req.Workspace, "public"), 0700)
				return os.WriteFile(filepath.Join(req.Workspace, "public", "app.js"), []byte("const forumReady = true;\n"), 0600)
			case strings.Contains(req.Prompt, "Task ID: backend\n"):
				ff.beCalls++
				_ = os.WriteFile(filepath.Join(req.Workspace, "README.md"), []byte("# v1\n"), 0600)
				return os.WriteFile(filepath.Join(req.Workspace, "server.py"), []byte("import db\ndef handle_request(): return 'ok:' + db.version_tag()\n"), 0600)
			}
			return nil
		}
	}

	// 1. Ambiguous owner (targets omitted, like test5) -> pauses with plan_required, no repair dispatch.
	t.Run("ambiguous_owner_pauses", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		breakingWrite(ff)
		r1 := ff.startForum(10, "ambiguous")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "strict")
		if r2.Interrupt == nil || r2.Interrupt.Kind != "plan_required" || len(ff.probe.calls) != 4 || r2.Delivery != nil {
			t.Fatalf("expected plan_required pause with 4 dispatches: calls=%d interrupt=%+v", len(ff.probe.calls), r2.Interrupt)
		}
		if !r2.Results["backend"].PendingRevalidation || r2.Retentions[0].Disposition != "failed_revalidation" || r2.Retentions[0].Reason != "verify_failed_ambiguous" {
			t.Fatalf("expected failed_revalidation record: res=%+v ret=%+v", r2.Results["backend"], r2.Retentions)
		}
		// Cannot approve an unvalidated candidate.
		ff.resume(1, r2, "approve")
	})

	// 2. Unique owner with verify_repairs=0 -> exhausts budget (exit 2), never bypasses budget.
	t.Run("zero_verify_budget_exhausts", func(t *testing.T) {
		ff := newForumFixture(t, true, []string{"backend"}, 0)
		breakingWrite(ff)
		r1 := ff.startForum(10, "zero-budget")
		r2 := ff.resume(2, r1, "revise", "--target", "database", "--feedback", "strict")
		if r2.Status != workflow.StatusMaxStepsExceeded || len(ff.probe.calls) != 4 || r2.Delivery != nil {
			t.Fatalf("expected budget exhaustion with 4 calls: status=%s calls=%d", r2.Status, len(ff.probe.calls))
		}
		if !r2.Results["backend"].PendingRevalidation {
			t.Fatal("failed candidate must stay pending_revalidation after budget exhaustion")
		}
	})

	// 3. Consecutive failures reach verify_repairs=1 and stop without looping.
	t.Run("consecutive_failures_stop", func(t *testing.T) {
		ff := newForumFixture(t, true, []string{"backend"}, 1)
		breakingWrite(ff) // backend repair still doesn't set supports_strict
		r1 := ff.startForum(10, "consec-fail")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "strict")
		if r2.Status != workflow.StatusInterrupted || r2.Interrupt.Kind != "verification_blocked" || len(ff.probe.calls) != 5 || r2.Used["backend"].Verify != 1 || r2.Delivery != nil {
			t.Fatalf("expected a no-progress pause after 1 failed repair: status=%s calls=%d used=%+v", r2.Status, len(ff.probe.calls), r2.Used)
		}
	})
}

func TestCandidateRetentionFallbackAndBlockingMatrix(t *testing.T) {
	// 1. Global/contract file changed upstream -> falls back to rebuild (5 dispatches).
	t.Run("global_path_changed_rebuilds", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		ff.p.Tasks[0].Outputs = []string{"db.py", "CONTRACT.md"}
		ff.probe.write = func(mod string, n int, req executor.ExecuteRequest) error {
			if err := ff.defaultWrite(mod, n, req); err != nil {
				return err
			}
			if strings.Contains(req.Prompt, "Task ID: database\n") && ff.dbVersion == 2 {
				return os.WriteFile(filepath.Join(req.Workspace, "CONTRACT.md"), []byte("# Updated Contract\n"), 0600)
			}
			return nil
		}
		r1 := ff.startForum(10, "global-change")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "update contract")
		if len(ff.probe.calls) != 5 || len(r2.Retentions) != 1 || r2.Retentions[0].Strategy != "rebuild" || r2.Retentions[0].Reason != "global_path_changed" {
			t.Fatalf("expected rebuild on global path change: calls=%d ret=%+v", len(ff.probe.calls), r2.Retentions)
		}
	})

	// 2. Unmapped upstream change outside declared inputs -> falls back to rebuild.
	t.Run("unmapped_upstream_change_rebuilds", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		ff.p.Tasks[0].Outputs = []string{"db.py", "extra.py"}
		ff.probe.write = func(mod string, n int, req executor.ExecuteRequest) error {
			if err := ff.defaultWrite(mod, n, req); err != nil {
				return err
			}
			if strings.Contains(req.Prompt, "Task ID: database\n") {
				return os.WriteFile(filepath.Join(req.Workspace, "extra.py"), []byte(fmt.Sprintf("v=%d\n", ff.dbVersion)), 0600)
			}
			return nil
		}
		r1 := ff.startForum(10, "unmapped-change")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "change extra")
		if len(ff.probe.calls) != 5 || len(r2.Retentions) != 1 || r2.Retentions[0].Strategy != "rebuild" || r2.Retentions[0].Reason != "unmapped_upstream_change" {
			t.Fatalf("expected rebuild on unmapped change: calls=%d ret=%+v", len(ff.probe.calls), r2.Retentions)
		}
	})

	// 3. Input/output overlap -> falls back to rebuild.
	t.Run("input_output_overlap_rebuilds", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		ff.p.Tasks[2].Outputs = []string{"server.py", "README.md", "db.py"}
		r1 := ff.startForum(10, "io-overlap")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "change db")
		if len(ff.probe.calls) != 5 || len(r2.Retentions) != 1 || r2.Retentions[0].Strategy != "rebuild" || r2.Retentions[0].Reason != "input_output_overlap" {
			t.Fatalf("expected rebuild on input/output overlap: calls=%d ret=%+v", len(ff.probe.calls), r2.Retentions)
		}
	})

	// 4. Missing declared input on new upstream -> blocked (exit 1), never retains.
	t.Run("missing_input_blocks", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		ff.p.Tasks[0].Outputs = nil
		ff.probe.write = func(mod string, n int, req executor.ExecuteRequest) error {
			if strings.Contains(req.Prompt, "Task ID: database\n") {
				ff.mu.Lock()
				ff.dbVersion++
				ver := ff.dbVersion
				ff.mu.Unlock()
				if ver == 1 {
					return os.WriteFile(filepath.Join(req.Workspace, "db.py"), []byte("def ping(): return 'ok'\ndef version_tag(): return 'v1'\n"), 0600)
				}
				return os.Remove(filepath.Join(req.Workspace, "db.py"))
			}
			return ff.defaultWrite(mod, n, req)
		}
		r1 := ff.startForum(10, "missing-input")
		r2 := ff.resume(1, r1, "revise", "--target", "database", "--feedback", "delete db.py")
		if r2.Status != workflow.StatusFailed || len(ff.probe.calls) != 4 || r2.Delivery != nil {
			t.Fatalf("expected failure on missing input: status=%s calls=%d", r2.Status, len(ff.probe.calls))
		}
	})

	// 5. Replan changing binding/task -> refuses retention, rebuilds.
	t.Run("replan_binding_change_rebuilds", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "replan-binding")
		ff.p.Tasks[2].Task = "Updated backend requirement per CONTRACT.md"
		planJSON, _ := json.Marshal(ff.p)
		r2 := ff.resume(10, r1, "replan", "--plan-file", writeResponseFile(t, string(planJSON)))
		if r2.Revision != 2 || len(ff.probe.calls) != 4 || ff.beCalls != 2 {
			t.Fatalf("expected backend rebuild on replan: rev=%d calls=%d be=%d", r2.Revision, len(ff.probe.calls), ff.beCalls)
		}
	})

	// 6. Corrupted ref or dirty original worktree -> blocks run instead of silently rebuilding.
	t.Run("corrupted_origin_worktree_blocks", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "dirty-origin")
		origTree := r1.Trees[r1.Results["backend"].Source]
		writeWorktreeFixtureFile(t, filepath.Join(origTree.Spec.WorktreePath, "server.py"), "tampered\n")
		r2 := ff.resume(1, r1, "revise", "--target", "database", "--feedback", "fix db")
		if r2.Status != workflow.StatusFailed || len(ff.probe.calls) != 4 || r2.Delivery != nil {
			t.Fatalf("expected integrity block on dirty origin worktree: status=%s calls=%d", r2.Status, len(ff.probe.calls))
		}
	})

	t.Run("corrupted_origin_ref_blocks", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "corrupt-ref")
		origTree := r1.Trees[r1.Results["backend"].Source]
		worktreeFixtureGit(t, ff.repo, "update-ref", "-d", origTree.Refs[0].Ref)
		r2 := ff.resume(1, r1, "revise", "--target", "database", "--feedback", "fix db")
		if r2.Status != workflow.StatusFailed || len(ff.probe.calls) != 4 || r2.Delivery != nil {
			t.Fatalf("expected integrity block on missing checkpoint ref: status=%s calls=%d", r2.Status, len(ff.probe.calls))
		}
	})
}

func TestCandidateRetentionMultiBranchAndRepeatedRework(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", filepath.Join(t.TempDir(), "runs"))
	repo := t.TempDir()
	worktreeFixtureGit(t, repo, "init", "-b", "main")
	worktreeFixtureGit(t, repo, "config", "user.name", "CSM Test")
	worktreeFixtureGit(t, repo, "config", "user.email", "csm-test@example.com")
	writeWorktreeFixtureFile(t, filepath.Join(repo, "CONTRACT.md"), "contract\n")
	writeWorktreeFixtureFile(t, filepath.Join(repo, "check_all.py"), `import os
for f in ("db.txt", "a.txt", "b.txt", "slow.txt"):
    assert os.path.exists(f), f"missing {f}"
`)
	worktreeFixtureGit(t, repo, "add", ".")
	worktreeFixtureGit(t, repo, "commit", "-m", "init")

	checksJSON, _ := json.Marshal([]workflow.VerifyCommandSpec{
		{ID: "all", Kind: "custom", Argv: []string{"python3", "-B", "check_all.py"}},
	})
	checksFile := writeResponseFile(t, string(checksJSON))

	p := workflow.DefaultTaskPlan()
	p.Version = 2
	p.MaxParallel = 3
	p.Budgets.Run.MaxAttempts = 10
	p.Budgets.PerTask = workflow.TaskBudget{Verify: 0, Review: 2}
	p.Verification.GlobalPaths = []string{"CONTRACT.md", "check_all.py"}
	p.Verification.Checks = []workflow.PlanCheck{{ID: "all"}}
	p.Tasks = []workflow.PlanTask{
		{ID: "db", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "write db.txt", Outputs: []string{"db.txt"}},
		{ID: "slow", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "write slow.txt", Outputs: []string{"slow.txt"}},
		{ID: "candA", Role: "builder", Executor: "fake", Workspace: "worktree", Depends: []string{"db"}, Task: "write a.txt", Inputs: []string{"db.txt"}, Outputs: []string{"a.txt"}, RevalidateWith: []string{"all"}},
		{ID: "candB", Role: "builder", Executor: "fake", Workspace: "worktree", Depends: []string{"db"}, Task: "write b.txt", Inputs: []string{"db.txt"}, Outputs: []string{"b.txt"}, RevalidateWith: []string{"all"}},
		{ID: "join", Kind: "join", Depends: []string{"candA", "candB", "slow"}},
		{ID: "verify", Role: "verifier", Depends: []string{"join"}, Checks: []string{"all"}},
		{ID: "review", Role: "reviewer", Executor: "external", Depends: []string{"verify"}, Task: "review"},
	}

	var mu sync.Mutex
	dbVer := 0
	candAStarted := make(chan struct{})
	f := &planFixture{t: t, repo: repo, instances: filepath.Join(t.TempDir(), "instances"), p: p}
	f.probe = &planProbe{
		Executor: fake.New(fake.Config{}),
		write: func(_ string, _ int, req executor.ExecuteRequest) error {
			switch {
			case strings.Contains(req.Prompt, "Task ID: db\n"):
				mu.Lock()
				dbVer++
				v := dbVer
				mu.Unlock()
				return os.WriteFile(filepath.Join(req.Workspace, "db.txt"), []byte(fmt.Sprintf("db-v%d\n", v)), 0600)
			case strings.Contains(req.Prompt, "Task ID: candA\n"):
				select {
				case <-candAStarted:
				default:
					close(candAStarted)
				}
				return os.WriteFile(filepath.Join(req.Workspace, "a.txt"), []byte("a-v1\n"), 0600)
			case strings.Contains(req.Prompt, "Task ID: candB\n"):
				return os.WriteFile(filepath.Join(req.Workspace, "b.txt"), []byte("b-v1\n"), 0600)
			case strings.Contains(req.Prompt, "Task ID: slow\n"):
				// Proves dependency-ready scheduling: candA starts while slow is still running.
				select {
				case <-candAStarted:
				case <-time.After(5 * time.Second):
					return fmt.Errorf("candA blocked waiting for unrelated slow branch")
				}
				return os.WriteFile(filepath.Join(req.Workspace, "slow.txt"), []byte("slow-v1\n"), 0600)
			}
			return nil
		},
	}

	planJSON, _ := json.Marshal(f.p)
	r1 := f.call(10, "run", "--plan", writeResponseFile(t, string(planJSON)), "--verify-spec", checksFile, "--run-id", "multi-cand", "--workspace", repo, "--instances-dir", f.instances)
	if len(f.probe.calls) != 4 {
		t.Fatalf("round 1 calls=%d, want 4", len(f.probe.calls))
	}
	// First db rework: both candA and candB retain -> only 1 new dispatch (db). Total = 5.
	r2 := f.resume(10, r1, "revise", "--target", "db", "--feedback", "db v2")
	if len(f.probe.calls) != 5 || r2.Interrupt.Commit == r1.Interrupt.Commit {
		t.Fatalf("round 2 calls=%d commit=%s", len(f.probe.calls), r2.Interrupt.Commit)
	}
	// Second db rework: both candA and candB retain AGAIN onto db v3 -> only 1 new dispatch (db). Total = 6.
	r3 := f.resume(10, r2, "revise", "--target", "db", "--feedback", "db v3")
	if len(f.probe.calls) != 6 || r3.Interrupt.Commit == r2.Interrupt.Commit {
		t.Fatalf("round 3 calls=%d commit=%s", len(f.probe.calls), r3.Interrupt.Commit)
	}
	// Verify every integration commit got its own distinct verification report (no cross-commit reuse).
	if r3.Results["verify"].Reports[0].VerifyID == r2.Results["verify"].Reports[0].VerifyID || r3.Results["verify"].Reports[0].VerifiedCommit != r3.Interrupt.Commit {
		t.Fatalf("verification evidence reused across commits: r2=%+v r3=%+v", r2.Results["verify"].Reports, r3.Results["verify"].Reports)
	}
	end := f.resume(0, r3, "approve")
	if end.Delivery == nil || end.Delivery.FinalCommit != r3.Interrupt.Commit || len(f.probe.calls) != 6 {
		t.Fatalf("final delivery failed: %+v calls=%d", end.Delivery, len(f.probe.calls))
	}
}

func TestCandidateRetentionCrashRecoveryAndDeliveryProtection(t *testing.T) {
	mutateState := func(t *testing.T, id string, fn func(*planState, *storage.PlanHeader)) {
		t.Helper()
		store, err := storage.New(os.Getenv("CSM_STATE_DIR"), storage.PlanGraph)
		if err != nil {
			t.Fatal(err)
		}
		lock, err := store.LockRun(id)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		h, err := store.ReadPlan(id)
		if err != nil {
			t.Fatal(err)
		}
		var state planState
		if err := json.Unmarshal(h.State, &state); err != nil {
			t.Fatal(err)
		}
		fn(&state, &h)
		if err := store.SavePlan(h, state); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Crash BEFORE replay (intent saved before checkout, zero disk side effects) -> recovers & replays cleanly (4 dispatches).
	t.Run("crash_before_replay", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "crash-pre-replay")
		var r1Origins map[string]builderOrigin
		mutateState(t, r1.ID, func(s *planState, _ *storage.PlanHeader) {
			r1Origins = s.Origins
		})
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "fix db")
		// Simulate crash right after db finished and pre-replay intent was recorded (before backend candidate tree/branch existed).
		candTreeIdx := r2.Results["backend"].Source
		candTree := r2.Trees[candTreeIdx]
		if err := workspace.CleanupWorktreeWithOptions(t.Context(), candTree.Spec, candTree.Head, true, candTree.Refs...); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(candTree.Spec.RunDir); err != nil {
			t.Fatal(err)
		}
		worktreeFixtureGit(t, ff.repo, "branch", "-D", candTree.Spec.Branch)
		for _, ref := range candTree.Refs {
			worktreeFixtureGit(t, ff.repo, "update-ref", "-d", ref.Ref)
		}
		// Clean up join tree/branch too so round 2 replays cleanly from pre-replay state.
		joinTreeIdx := r2.Results["join"].Source
		joinTree := r2.Trees[joinTreeIdx]
		if err := workspace.CleanupWorktreeWithOptions(t.Context(), joinTree.Spec, joinTree.Head, true, joinTree.Refs...); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(joinTree.Spec.RunDir); err != nil {
			t.Fatal(err)
		}
		worktreeFixtureGit(t, ff.repo, "branch", "-D", joinTree.Spec.Branch)
		for _, ref := range joinTree.Refs {
			worktreeFixtureGit(t, ff.repo, "update-ref", "-d", ref.Ref)
		}
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			s.Status = workflow.StatusRunning
			h.Status = workflow.StatusRunning
			s.Interrupt = nil
			// Restore backend result & verified origin to round 1, drop join/verify/review results from round 2.
			s.Results["backend"] = r1.Results["backend"]
			s.Origins = r1Origins
			delete(s.Results, "join")
			delete(s.Results, "verify")
			delete(s.Results, "review")
			s.Trees = s.Trees[:candTreeIdx]
			s.Retentions = []retentionRecord{{
				ID: 1, Task: "backend", Generation: 1, Revision: 1,
				Strategy: "candidate_retained", Reason: "declared_inputs_changed", Disposition: "replaying",
				OriginSource: r1.Results["backend"].Source, CandidateSource: -1,
			}}
			s.InFlight = "retain backend 1"
		})
		rec := ff.call(0, "runs", "recover", "--run-id", r1.ID, "--to-pause")
		if rec.Interrupt == nil || rec.Interrupt.Kind != "recovered" {
			t.Fatalf("expected recovered pause, got %+v", rec.Interrupt)
		}
		resumed := ff.call(10, "resume", "--run-id", r1.ID, "--interrupt-id", rec.Interrupt.ID, "--resume-build")
		if resumed.Interrupt == nil || resumed.Interrupt.Kind != "review_required" || len(ff.probe.calls) != 4 {
			t.Fatalf("expected clean replay and review_required with 4 calls: calls=%d interrupt=%+v", len(ff.probe.calls), resumed.Interrupt)
		}
		end := ff.resume(0, resumed, "approve")
		if end.Delivery == nil || end.Delivery.FinalCommit != end.Delivery.VerifiedCommit {
			t.Fatalf("delivery failed after pre-replay recovery: %+v", end.Delivery)
		}
	})

	// 2. Crash AFTER creating candidate commit BEFORE saving state -> blocks with recovery_blocked.
	t.Run("crash_after_commit_before_save", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "crash-post-commit")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "fix db")
		candIdx := r2.Results["backend"].Source
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			s.Status = workflow.StatusRunning
			h.Status = workflow.StatusRunning
			s.Interrupt = nil
			// Saved tree.Head is still at newBase while worktree on disk already has candidate commit!
			s.Trees[candIdx].Head = s.Trees[candIdx].Base
			s.Trees[candIdx].Refs = nil
			s.Trees[candIdx].Active = nil
			s.InFlight = "retain backend 1"
		})
		rec := ff.call(1, "runs", "recover", "--run-id", r1.ID, "--to-pause")
		if rec.Interrupt == nil || rec.Interrupt.Kind != "recovery_blocked" {
			t.Fatalf("expected recovery_blocked on unsaved commit, got %+v", rec.Interrupt)
		}
		ff.call(1, "resume", "--run-id", r1.ID, "--interrupt-id", rec.Interrupt.ID, "--resume-build")
		if len(ff.probe.calls) != 4 {
			t.Fatalf("must not dispatch after recovery_blocked: calls=%d", len(ff.probe.calls))
		}
	})

	// 3. Crash DURING verification -> blocks with recovery_blocked.
	t.Run("crash_during_verify", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "crash-verify")
		_ = ff.resume(10, r1, "revise", "--target", "database", "--feedback", "fix db")
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			s.Status = workflow.StatusRunning
			h.Status = workflow.StatusRunning
			s.Interrupt = nil
			s.InFlight = "verify verify forum-flow"
		})
		rec := ff.call(1, "runs", "recover", "--run-id", r1.ID, "--to-pause")
		if rec.Interrupt == nil || rec.Interrupt.Kind != "recovery_blocked" {
			t.Fatalf("expected recovery_blocked during verify, got %+v", rec.Interrupt)
		}
		ff.call(1, "resume", "--run-id", r1.ID, "--interrupt-id", rec.Interrupt.ID, "--resume-build")
	})

	// 4. Crash AFTER revalidation completed, awaiting review -> recovers cleanly without duplicate dispatch or auto-approval.
	t.Run("crash_after_revalidation_before_review", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "crash-post-reval")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "fix db")
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			s.Status = workflow.StatusRunning
			h.Status = workflow.StatusRunning
			s.Interrupt = nil
			delete(s.Results, "review")
		})
		rec := ff.call(0, "runs", "recover", "--run-id", r1.ID, "--to-pause")
		if rec.Interrupt == nil || rec.Interrupt.Kind != "recovered" {
			t.Fatalf("expected recovered pause, got %+v", rec.Interrupt)
		}
		resumed := ff.call(10, "resume", "--run-id", r1.ID, "--interrupt-id", rec.Interrupt.ID, "--resume-build")
		if resumed.Interrupt == nil || resumed.Interrupt.Kind != "review_required" || resumed.Interrupt.Commit != r2.Interrupt.Commit || len(ff.probe.calls) != 4 || resumed.Delivery != nil {
			t.Fatalf("unexpected post-revalidation recovery: calls=%d interrupt=%+v delivery=%+v", len(ff.probe.calls), resumed.Interrupt, resumed.Delivery)
		}
		end := ff.resume(0, resumed, "approve")
		if end.Delivery == nil || end.Delivery.FinalCommit != r2.Interrupt.Commit {
			t.Fatalf("approval after recovery failed: %+v", end.Delivery)
		}
	})

	// 5. Delivery protection: forged pending candidate, swapped old report, or omitted check cannot deliver.
	t.Run("delivery_protections", func(t *testing.T) {
		ff := newForumFixture(t, true, nil, 0)
		r1 := ff.startForum(10, "deliver-guard")
		r2 := ff.resume(10, r1, "revise", "--target", "database", "--feedback", "fix db")

		// Swap verify's report with round 1's old report -> approve must fail!
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			s.Results["verify"].Reports[0] = r1.Results["verify"].Reports[0]
			s.Results["review"].Reports[0] = r1.Results["verify"].Reports[0]
		})
		ff.resume(1, r2, "approve")

		// Restore reports, omit one check -> approve must fail!
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			vr := s.Results["verify"]
			vr.Reports = r2.Results["verify"].Reports[:1]
			s.Results["verify"] = vr
			rr := s.Results["review"]
			rr.Reports = r2.Results["verify"].Reports[:1]
			s.Results["review"] = rr
		})
		ff.resume(1, r2, "approve")

		// Restore reports, forge PendingRevalidation=true on backend -> approve must fail!
		mutateState(t, r1.ID, func(s *planState, h *storage.PlanHeader) {
			vr := s.Results["verify"]
			vr.Reports = r2.Results["verify"].Reports
			s.Results["verify"] = vr
			rr := s.Results["review"]
			rr.Reports = r2.Results["verify"].Reports
			s.Results["review"] = rr
			be := s.Results["backend"]
			be.PendingRevalidation = true
			s.Results["backend"] = be
		})
		ff.resume(1, r2, "approve")
	})
}

func TestPriorityRespectsRevalidationDependencies(t *testing.T) {
	r := orchestration.Run{DAG: &workflow.TaskGraph{
		CheckOrder: []string{"core", "billing", "api"},
		Checks: map[string]workflow.PlanCheck{
			"core":    {ID: "core", Paths: []string{"core/"}},
			"api":     {ID: "api", Paths: []string{"api/"}, Depends: []string{"core"}},
			"billing": {ID: "billing", Paths: []string{"billing/"}},
		},
	}}
	task := workflow.PlanTask{Checks: r.DAG.CheckOrder}
	prior := map[string]checkRecord{"core": {Passed: new(true)}, "billing": {Passed: new(true)}, "api": {Passed: new(true)}}
	reasons := r.Priority(task, prior, []string{"api/code.go"}, "", map[string]string{"api": "revalidate:backend"})
	if reasons["api"] == "" || reasons["core"] == "" || reasons["billing"] != "" {
		t.Fatalf("expected api and its dependency core in priority phase, got %v", reasons)
	}
	// Verify CheckOrder preserves core before api.
	var phase1 []string
	for _, id := range r.DAG.CheckOrder {
		if reasons[id] != "" {
			phase1 = append(phase1, id)
		}
	}
	if !slices.Equal(phase1, []string{"core", "api"}) {
		t.Fatalf("unexpected phase 1 order: %v", phase1)
	}
}
