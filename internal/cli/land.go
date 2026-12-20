package cli

import (
	"context"
	"errors"
	"flag"
	"io"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

// planCommand has locked and reloaded the Run before both preview and apply.
func (r *planRun) land(ctx context.Context, f *flag.FlagSet, out, stderr io.Writer) int {
	fail := func(err error) int { return commandError(out, stderr, "land_blocked", err.Error()) }
	branch, expected := flagValue[string](f, "branch"), flagValue[string](f, "expected-head")
	commit, apply := flagValue[string](f, "commit"), flagValue[bool](f, "apply")
	cleanup := flagValue[bool](f, "cleanup")
	if branch == "" || apply && (expected == "" || commit == "") ||
		!apply && (cleanup || flagWasSet(f, "expected-head") || flagWasSet(f, "commit")) {
		return fail(errors.New("preview with --branch NAME, then use --apply with both --expected-head SHA and --commit SHA; --cleanup requires --apply"))
	}
	s := &r.Record
	for _, req := range s.AllRequests() {
		if err := r.Tasks.RequireNoResidualProcesses(req.RunID); err != nil {
			return fail(err)
		}
	}
	if err := r.VerifyLanding(ctx); err != nil {
		return fail(err)
	}
	tree := s.Trees[s.Results[r.DAG.Final].Source]
	l := workspace.Landing{Spec: tree.Spec, Branch: branch, Base: s.Base, Commit: s.Delivery.FinalCommit}
	head, err := l.Check(ctx)
	if err != nil {
		return fail(err)
	}
	if apply && (commit != l.Commit || expected != head && !(head == l.Commit && expected == l.Base)) {
		return fail(errors.New("target HEAD or verified commit differs from preview; preview again"))
	}
	status := "ready"
	if head == l.Commit {
		status = "already_landed"
	} else if apply {
		if err := l.Apply(ctx); err != nil {
			return fail(err)
		}
		status = "landed"
	}
	reply := map[string]any{
		"ok": true, "status": status, "run_id": s.ID, "repo": s.Repo, "branch": branch, "expected_head": head,
		"commit": l.Commit, "delivery_branch": tree.Spec.Branch, "diff_stat": s.Delivery.DiffStat,
	}
	if cleanup {
		if err := r.Cleanup(ctx, false); err != nil {
			reply["ok"], reply["cleanup_error"] = false, err.Error()
			reply["error"] = workflow.ErrorInfo{Code: "cleanup_blocked", Message: err.Error()}
			writeJSON(out, stderr, reply)
			return 1
		}
		reply["cleaned"] = true
	}
	return reportJSON(out, stderr, reply)
}
