//go:build test5

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// TestTest5HistoricalComparison replays the historical test5 repository commits
// in isolated temporary repos/state dirs when CSM_TEST5_REPO is set (read-only
// against CSM_TEST5_REPO). Skips cleanly in CI when CSM_TEST5_REPO is unset.
func TestTest5HistoricalComparison(t *testing.T) {
	srcRepo := os.Getenv("CSM_TEST5_REPO")
	if srcRepo == "" {
		t.Fatal("set CSM_TEST5_REPO=/Users/hiya/csm-test5 when running with -tags=test5")
	}

	gitShow := func(revPath string) []byte {
		cmd := exec.Command("git", "-C", srcRepo, "show", revPath)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git show %s failed: %v", revPath, err)
		}
		return out
	}
	gitTreeID := func(repoDir, rev string) string {
		return worktreeFixtureGit(t, repoDir, "rev-parse", rev+"^{tree}")
	}

	baseFiles := map[string][]byte{
		".gitignore":           gitShow("b9066f6:.gitignore"),
		"CONTRACT.md":          gitShow("b9066f6:CONTRACT.md"),
		"EXECUTION_REPORT.md":  gitShow("b9066f6:EXECUTION_REPORT.md"),
		"checks.json":          gitShow("b9066f6:checks.json"),
		"checks/test_forum.py": gitShow("b9066f6:checks/test_forum.py"),
	}
	dbV1 := gitShow("2dd5baa:db.py")
	dbV2 := gitShow("d67ef34:db.py")
	feIndex := gitShow("51ddd02:public/index.html")
	feStyle := gitShow("51ddd02:public/style.css")
	feApp := gitShow("51ddd02:public/app.js")
	beV1Server := gitShow("bbf4910:server.py")
	beV1Readme := gitShow("bbf4910:README.md")
	beV2Server := gitShow("ca9b63e:server.py")
	beV2Readme := gitShow("ca9b63e:README.md")

	runScenario := func(t *testing.T, label string, enableRevalidate bool) {
		t.Helper()
		stateDir := filepath.Join(t.TempDir(), "runs")
		t.Setenv("CSM_STATE_DIR", stateDir)
		repo := t.TempDir()
		worktreeFixtureGit(t, repo, "init", "-b", "main")
		worktreeFixtureGit(t, repo, "config", "user.name", "CSM Test")
		worktreeFixtureGit(t, repo, "config", "user.email", "csm-test@example.com")
		for rel, content := range baseFiles {
			full := filepath.Join(repo, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, content, 0600); err != nil {
				t.Fatal(err)
			}
		}
		worktreeFixtureGit(t, repo, "add", ".")
		worktreeFixtureGit(t, repo, "commit", "-m", "Baseline b9066f6")

		checksFile := writeResponseFile(t, string(baseFiles["checks.json"]))
		p := workflow.DefaultTaskPlan()
		p.Version = 2
		p.MaxParallel = 2
		p.Budgets.Run.MaxAttempts = 6
		p.Budgets.Run.MaxReplans = 1
		p.Budgets.PerTask = workflow.TaskBudget{Verify: 0, Review: 1, Env: 0, Protocol: 0}
		p.Verification.Checks = []workflow.PlanCheck{
			{ID: "forum-flow"},
			{ID: "frontend-syntax"},
		}
		backendTask := workflow.PlanTask{
			ID: "backend", Role: "builder", Executor: "fake", Workspace: "worktree",
			Depends: []string{"database"}, Task: "Implement server.py and README.md per CONTRACT.md",
			Inputs: []string{"db.py"}, Outputs: []string{"server.py", "README.md"},
		}
		if enableRevalidate {
			p.Verification.GlobalPaths = []string{"CONTRACT.md", "checks.json", "checks/"}
			backendTask.RevalidateWith = []string{"forum-flow"}
		}
		p.Tasks = []workflow.PlanTask{
			{ID: "database", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "Implement db.py per CONTRACT.md", Outputs: []string{"db.py"}},
			{ID: "frontend", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "Implement public/ per CONTRACT.md", Outputs: []string{"public/"}},
			backendTask,
			{ID: "join", Kind: "join", Depends: []string{"backend", "frontend"}},
			{ID: "verify", Role: "verifier", Depends: []string{"join"}, Checks: []string{"forum-flow", "frontend-syntax"}},
			{ID: "review", Role: "reviewer", Executor: "external", Depends: []string{"verify"}, Task: "Review integrated commit"},
		}

		var mu sync.Mutex
		counts := map[string]int{}
		f := &planFixture{t: t, repo: repo, instances: filepath.Join(t.TempDir(), "instances"), p: p}
		f.probe = &planProbe{
			Executor: fake.New(fake.Config{}),
			write: func(_ string, _ int, req executor.ExecuteRequest) error {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(req.Prompt, "Task ID: database\n"):
					counts["database"]++
					if counts["database"] == 1 {
						return os.WriteFile(filepath.Join(req.Workspace, "db.py"), dbV1, 0600)
					}
					return os.WriteFile(filepath.Join(req.Workspace, "db.py"), dbV2, 0600)
				case strings.Contains(req.Prompt, "Task ID: frontend\n"):
					counts["frontend"]++
					if err := os.MkdirAll(filepath.Join(req.Workspace, "public"), 0700); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(req.Workspace, "public", "index.html"), feIndex, 0600); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(req.Workspace, "public", "style.css"), feStyle, 0600); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(req.Workspace, "public", "app.js"), feApp, 0600)
				case strings.Contains(req.Prompt, "Task ID: backend\n"):
					counts["backend"]++
					if counts["backend"] == 1 {
						if err := os.WriteFile(filepath.Join(req.Workspace, "server.py"), beV1Server, 0600); err != nil {
							return err
						}
						return os.WriteFile(filepath.Join(req.Workspace, "README.md"), beV1Readme, 0600)
					}
					if enableRevalidate {
						return fmt.Errorf("experimental group unexpectedly re-dispatched backend (attempt %d)", counts["backend"])
					}
					if err := os.WriteFile(filepath.Join(req.Workspace, "server.py"), beV2Server, 0600); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(req.Workspace, "README.md"), beV2Readme, 0600)
				}
				return nil
			},
		}

		planJSON, _ := json.Marshal(p)
		r1 := f.call(10, "run", "--plan", writeResponseFile(t, string(planJSON)), "--verify-spec", checksFile, "--run-id", "test5-"+label, "--workspace", repo, "--instances-dir", f.instances)
		if r1.Interrupt == nil || r1.Interrupt.Kind != "review_required" || len(f.probe.calls) != 3 {
			t.Fatalf("[%s] round 1 unexpected: calls=%d interrupt=%+v", label, len(f.probe.calls), r1.Interrupt)
		}

		// Independent Reviewer check on Round 1: reproduces foreign-key bug on db.py.
		checkSQLiteContract := func(worktreePath string) (missingPostNone bool, invalidAuthorRaises bool) {
			py := `import sqlite3, tempfile, os, db
with tempfile.TemporaryDirectory() as td:
    s = db.Store(os.path.join(td, "forum.sqlite3"))
    u = s.create_user("alice", "hash")
    p = s.create_post(u["id"], "hello", "world")
    res_missing = s.create_reply(999999, u["id"], "body")
    missing_ok = (res_missing is None)
    fk_raised = False
    try:
        s.create_reply(p["id"], 999999, "body")
    except sqlite3.IntegrityError:
        fk_raised = True
    print(f"{missing_ok} {fk_raised}")
`
			cmd := exec.Command("python3", "-B", "-c", py)
			cmd.Dir = worktreePath
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("[%s] sqlite contract probe failed: %v\n%s", label, err, out)
			}
			fields := strings.Fields(strings.TrimSpace(string(out)))
			return len(fields) == 2 && fields[0] == "True", len(fields) == 2 && fields[1] == "True"
		}
		r1Tree := r1.Trees[r1.Results["join"].Source]
		missingOK1, fkRaised1 := checkSQLiteContract(r1Tree.Spec.WorktreePath)
		if !missingOK1 || fkRaised1 {
			t.Fatalf("[%s] expected round 1 bug (missing_ok=true fk_raised=false), got %v %v", label, missingOK1, fkRaised1)
		}

		// Reviewer issues targeted revise on database.
		r2 := f.resume(10, r1, "revise", "--target", "database", "--feedback", "Preserve reply author foreign-key errors per CONTRACT.md")
		wantCalls := 5
		if enableRevalidate {
			wantCalls = 4
		}
		if len(f.probe.calls) != wantCalls || len(r2.Attempts) != wantCalls {
			t.Fatalf("[%s] round 2 dispatches=%d attempts=%d, want %d (counts=%v)", label, len(f.probe.calls), len(r2.Attempts), wantCalls, counts)
		}

		// Independent Reviewer check on Round 2 integrated commit (same criterion for both groups).
		r2Tree := r2.Trees[r2.Results["join"].Source]
		missingOK2, fkRaised2 := checkSQLiteContract(r2Tree.Spec.WorktreePath)
		if !missingOK2 || !fkRaised2 {
			t.Fatalf("[%s] round 2 sqlite contract check failed: missing=%v fk=%v", label, missingOK2, fkRaised2)
		}

		// Inspect raw unittest logs from round 2 verification reports.
		store, err := storage.New(stateDir, storage.PlanGraph)
		if err != nil {
			t.Fatal(err)
		}
		var rawUnitLog string
		var structuredTotal int
		for _, ref := range r2.Results["verify"].Reports {
			rep, err := store.LoadVerificationReport(r2.ID, ref)
			if err != nil {
				t.Fatal(err)
			}
			if !rep.Passed || !rep.GitCommitBound || rep.VerifiedCommit != r2.Interrupt.Commit {
				t.Fatalf("[%s] invalid report %s: %+v", label, ref.VerifyID, rep)
			}
			if len(rep.Results) == 1 && rep.Results[0].ID == "forum-flow" {
				structuredTotal = rep.Results[0].TestStats.Executed
				for _, logPath := range []string{rep.Results[0].StderrLog, rep.Results[0].StdoutLog} {
					if logPath != "" {
						fullPath := logPath
						if !filepath.IsAbs(fullPath) {
							fullPath = filepath.Join(stateDir, r2.ID, "artifacts", ref.VerifyID, logPath)
						}
						if b, err := os.ReadFile(fullPath); err == nil {
							rawUnitLog += string(b)
						}
					}
				}
			}
		}
		if !strings.Contains(rawUnitLog, "OK") {
			t.Fatalf("[%s] forum-flow raw unittest log did not contain OK:\n%s", label, rawUnitLog)
		}
		t.Logf("[%s] forum-flow structured test_stats.total=%d, raw unittest log verified:\n%s", label, structuredTotal, strings.TrimSpace(rawUnitLog))

		// Approve & deliver.
		end := f.resume(0, r2, "approve")
		if end.Delivery == nil || end.Delivery.FinalCommit != end.Delivery.VerifiedCommit {
			t.Fatalf("[%s] delivery failed: %+v", label, end.Delivery)
		}

		finalTreeID := gitTreeID(r2Tree.Spec.WorktreePath, end.Delivery.FinalCommit)
		if enableRevalidate {
			const wantCandidateTree = "f025c87fff5489b464845c0442496c67543b6c45"
			if finalTreeID != wantCandidateTree {
				t.Fatalf("[%s] experimental tree ID=%s, want %s", label, finalTreeID, wantCandidateTree)
			}
			// Diff between round 1 integration and round 2 integration must be ONLY db.py.
			diffFiles := worktreeFixtureGit(t, r2Tree.Spec.WorktreePath, "diff", "--name-only", r1.Interrupt.Commit, end.Delivery.FinalCommit)
			if strings.TrimSpace(diffFiles) != "db.py" {
				t.Fatalf("[%s] expected only db.py changed between integrations, got %q", label, diffFiles)
			}
		} else {
			wantCtrlTree := gitTreeID(srcRepo, "3bfbc16")
			if finalTreeID != wantCtrlTree {
				t.Fatalf("[%s] control tree ID=%s, want %s", label, finalTreeID, wantCtrlTree)
			}
		}

		var reportSummaries []string
		for _, ref := range r2.Results["verify"].Reports {
			reportSummaries = append(reportSummaries, fmt.Sprintf("%s(sha=%s)", ref.VerifyID, ref.ReportSHA256[:12]))
		}
		var retInfo bytes.Buffer
		if len(end.Retentions) > 0 {
			b, _ := json.Marshal(end.Retentions[0])
			retInfo.Write(b)
		}
		t.Logf("[%s] schema=%d dispatches=%d counts=%v r1_commit=%s final_commit=%s verified_commit=%s tree=%s reports=%v retention=%s",
			label, end.Schema, len(f.probe.calls), counts, r1.Interrupt.Commit[:12], end.Delivery.FinalCommit[:12],
			end.Delivery.VerifiedCommit[:12], finalTreeID, reportSummaries, retInfo.String())
	}

	t.Run("control", func(t *testing.T) { runScenario(t, "control", false) })
	t.Run("experimental", func(t *testing.T) { runScenario(t, "experimental", true) })
}
