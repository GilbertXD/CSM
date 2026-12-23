package roleadapter

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type VerifierCommandAdapter struct {
	Config    workflow.VerifierConfig
	Workspace string
	Worktree  workflow.VerificationWorktree
	Allocate  func() (string, string, error)
	Commit    func(workflow.VerificationReport) (workflow.VerificationReportRef, error)
}

var _ workflow.Verifier = (*VerifierCommandAdapter)(nil)

type verificationError struct {
	code  string
	cause error
}

func (e *verificationError) Error() string     { return e.cause.Error() }
func (e *verificationError) ErrorCode() string { return e.code }
func (e *verificationError) Unwrap() error     { return e.cause }

func (a *VerifierCommandAdapter) Verify(ctx context.Context, in workflow.VerifierInput) (workflow.VerifierOutput, error) {
	fail := func(code string, err error) (workflow.VerifierOutput, error) {
		return workflow.VerifierOutput{}, &verificationError{code: code, cause: err}
	}
	if ctx.Err() != nil {
		return fail("canceled", ctx.Err())
	}
	commands, digest, err := verifier.MergeCommands(a.Config.Commands, in.Plan.VerificationCommands)
	if errors.Is(err, verifier.ErrMissingCommands) {
		return fail("verification_commands_missing", err)
	}
	if err != nil {
		return fail("verification_integrity_error", err)
	}
	if a.Allocate == nil || a.Commit == nil {
		return fail("verification_integrity_error", errors.New("verification artifact storage is required"))
	}

	req := verifier.Request{
		Workspace: a.Workspace, Commands: commands, CommandSetSHA256: digest,
		PlanVersion: in.Plan.Version, DefaultTimeoutMs: a.Config.DefaultTimeoutMs,
		ChangedTestFiles: changedTestFiles(in),
	}
	if a.Worktree != nil {
		if in.CodeCheckpoint == nil {
			return fail("verification_integrity_error", errors.New("command verification requires an active code checkpoint"))
		}
		if err := a.Worktree.BeforeVerify(ctx, in.CodeCheckpoint.Clone()); err != nil {
			if ctx.Err() != nil {
				return fail("canceled", ctx.Err())
			}
			return fail("verification_integrity_error", err)
		}
		req.GitCommitBound = true
		req.CheckpointID = in.CodeCheckpoint.ID
		req.VerifiedCommit = in.CodeCheckpoint.CommitSHA
	}
	var checkedAfter bool
	var afterErr error
	if a.Worktree != nil {
		req.CheckIntegrity = func(checkCtx context.Context) error {
			checkedAfter = true
			afterErr = a.Worktree.AfterVerify(checkCtx)
			return afterErr
		}
	}
	req.VerifyID, req.ArtifactDir, err = a.Allocate()
	if err != nil {
		return fail(errorCode(err, "verification_env_error"), err)
	}

	report, runErr := (verifier.Runner{}).Run(ctx, req)
	if a.Worktree != nil {
		report.Integrity.BeforeChecked = true
		if !checkedAfter {
			_ = req.CheckIntegrity(ctx)
		}
		if err := afterErr; err != nil {
			report.Passed = false
			report.FailureKind = verifier.IntegrityError
			if errorCode(err, "") == "verification_worktree_mutated" {
				report.FailureKind = verifier.WorktreeMutated
				report.Integrity.WorktreeMutated = true
			}
			runErr = err
		} else {
			report.Integrity.AfterChecked = true
		}
	}
	ref, err := a.Commit(report)
	if err != nil {
		if report.Integrity.WorktreeMutated {
			return fail("verification_worktree_mutated", errors.Join(runErr, err))
		}
		return fail("verification_integrity_error", err)
	}
	out := workflow.VerifierOutput{
		PlanVersion: in.Plan.Version, Passed: report.Passed, Report: &report, ReportSHA256: ref.ReportSHA256,
	}
	switch report.FailureKind {
	case "":
		out.Summary = "Command verification passed."
	case verifier.CommandFailed, verifier.CommandTimedOut, verifier.TestSkipped, verifier.ZeroTestsExecuted:
		out.Summary = fmt.Sprintf("Command verification failed (%s).", report.FailureKind)
		out.Feedback = verifier.FormatFailureFeedback(report)
	case verifier.WorktreeMutated:
		return fail("verification_worktree_mutated", runErr)
	case verifier.EnvError:
		// A published failure with an intact bound worktree can be rechecked.
		// Fail closed on unbound checks or missing integrity evidence.
		if !report.GitCommitBound || !report.Integrity.AfterChecked {
			return fail("verification_env_error", runErr)
		}
		out.Summary = "Verification environment unavailable."
	case verifier.Canceled:
		return fail("canceled", runErr)
	default:
		return fail("verification_integrity_error", runErr)
	}
	return out, nil
}

func changedTestFiles(in workflow.VerifierInput) []string {
	files := append([]string{}, in.ChangedTestFiles...)
	if in.CodeCheckpoint != nil {
		for _, name := range in.CodeCheckpoint.DiffStat.Files {
			base := strings.ToLower(filepath.Base(name))
			path := "/" + strings.ToLower(filepath.ToSlash(name)) + "/"
			if strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") ||
				strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
				strings.HasSuffix(base, "_test.py") || strings.Contains(path, "/tests/") ||
				strings.Contains(path, "/test/") || strings.Contains(path, "/__tests__/") {
				files = append(files, name)
			}
		}
	}
	slices.Sort(files)
	return slices.Compact(files)
}
