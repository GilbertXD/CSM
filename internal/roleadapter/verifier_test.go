package roleadapter

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type verifierWorktreeFixture struct {
	before, after int
	afterErr      error
}

func (f *verifierWorktreeFixture) BeforeVerify(_ context.Context, cp *workflow.CodeCheckpoint) error {
	f.before++
	if cp.ID != "cp-001" {
		return errors.New("unexpected checkpoint")
	}
	return nil
}

func (f *verifierWorktreeFixture) AfterVerify(context.Context) error {
	f.after++
	return f.afterErr
}

func TestCommandAdapterClassifiesAndPublishesEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, binary, code string
		failure            verifier.FailureKind
		changed            bool
	}{
		{"pass", "true", "", "", false},
		{"repair", "false", "", verifier.CommandFailed, false},
		{"environment", "csm-fixture-no-such-command", "verification_env_error", verifier.EnvError, false},
		{"mutation", "true", "verification_worktree_mutated", verifier.WorktreeMutated, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worktree := &verifierWorktreeFixture{}
			if tc.changed {
				worktree.afterErr = &verificationError{code: tc.code, cause: errors.New("fixture changed")}
			}
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			var saved workflow.VerificationReport
			adapter := &VerifierCommandAdapter{
				Workspace: t.TempDir(), Worktree: worktree,
				Config:   workflow.VerifierConfig{Commands: []workflow.VerifyCommandSpec{{ID: "locked", Kind: "custom", Argv: []string{tc.binary}}}},
				Allocate: func() (string, string, error) { return "verify-001", dir, nil },
				Commit: func(r workflow.VerificationReport) (workflow.VerificationReportRef, error) {
					saved = r
					return workflow.VerificationReportRef{ReportSHA256: strings.Repeat("a", 64)}, r.Validate()
				},
			}
			out, err := adapter.Verify(t.Context(), workflow.VerifierInput{
				Plan: workflow.Plan{Version: 1},
				CodeCheckpoint: &workflow.CodeCheckpoint{
					ID: "cp-001", CommitSHA: strings.Repeat("e", 40),
					DiffStat: workflow.DiffStat{Files: []string{"src/service.go", "src/service_test.go", "tests/spec.py"}},
				},
				ChangedTestFiles: []string{"tests/spec.py"},
			})
			if errorCode(err, "") != tc.code || worktree.before != 1 || worktree.after != 1 ||
				saved.FailureKind != tc.failure || saved.Integrity.WorktreeMutated != tc.changed ||
				!slices.Equal(saved.ChangedTestFiles, []string{"src/service_test.go", "tests/spec.py"}) {
				t.Fatalf("out=%+v saved=%+v err=%v guard=%+v", out, saved, err, worktree)
			}
			if tc.code == "" && (out.Report == nil || out.ReportSHA256 == "" || out.Passed != (tc.failure == "")) {
				t.Fatalf("missing command verification evidence: %+v", out)
			}
			if tc.failure == verifier.CommandFailed && !strings.Contains(out.Feedback, "locked: command_failed (exit 1)") {
				t.Fatalf("missing verification repair feedback: %q", out.Feedback)
			}
		})
	}
}

func TestCommandAdapterNeverUsesBuilderSelfReports(t *testing.T) {
	adapter := VerifierCommandAdapter{}
	_, err := adapter.Verify(t.Context(), workflow.VerifierInput{
		Plan: workflow.Plan{Version: 1}, BuildResult: workflow.BuilderOutput{
			Reported: &workflow.SelfReportedSummary{CommandsRun: []string{"true"}},
		},
	})
	if errorCode(err, "") != "verification_commands_missing" {
		t.Fatalf("verification accepted Builder self-report: %v", err)
	}
}
