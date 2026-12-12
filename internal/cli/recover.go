package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func (app application) recoverRun(ctx context.Context, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := parseRunFlags(flags, args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	toPause, abort := flagValue[bool](flags, "to-pause"), flagValue[bool](flags, "abort")
	if toPause && abort {
		return commandError(stdout, stderr, "invalid_arguments", "choose one of --to-pause and --abort")
	}
	if !toPause && !abort && flagWasSet(flags, "reason") {
		return commandError(stdout, stderr, "invalid_arguments", "--reason requires a recovery action")
	}
	runID := flagValue[string](flags, "run-id")
	reason := strings.TrimSpace(flagValue[string](flags, "reason"))
	store, err := openStore(flags)
	if err != nil {
		return commandError(stdout, stderr, "state_dir", err.Error())
	}
	lock, err := store.LockRun(runID)
	if err != nil {
		return commandError(stdout, stderr, storageErrorCode(err), err.Error())
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	run, assessment, err := store.AssessRecovery(ctx, runID)
	if err != nil {
		return commandError(stdout, stderr, executorErrorCode(err, "invalid_run_state"), err.Error())
	}
	if toPause || abort {
		if assessment.ResidualProcessActive {
			err = &storage.RecoveryError{
				Code: "residual_process_running", Message: "inherited exec.lock held by " + strings.Join(assessment.ResidualProcessSteps, ", "),
			}
		} else {
			err = store.RequireNoResidualProcesses(runID)
		}
	}
	if err == nil && (toPause || abort) {
		err = app.clearRunAuth(store, run)
	}
	if err == nil && toPause {
		if reason == "" {
			reason = "Restored the committed pause after a crash before execution."
		}
		run, err = store.RecoverToPause(runID, reason, "")
	}
	if err == nil && abort {
		if reason == "" {
			reason = "Aborted the abandoned workflow after a crash."
		}
		attempt, captureErr := captureCrashAttempt(ctx, store, run, assessment, reason)
		if captureErr != nil {
			assessment.BlockingReasons = append(assessment.BlockingReasons, "crash_patch_capture_failed")
		}
		assessment.FailedAttempt = attempt
		run, err = store.RecoverAbort(runID, reason, attempt)
	}
	if err != nil {
		assessment.Error = &workflow.ErrorInfo{Code: executorErrorCode(err, "storage_error"), Message: err.Error()}
	} else if toPause || abort {
		assessment.Status, assessment.CrashAborted = run.Status, run.CrashAborted
		assessment.CanRecoverToPause, assessment.CanAbort = false, false
	}
	if !writeJSON(stdout, stderr, assessment) || err != nil {
		return 1
	}
	return 0
}

func captureCrashAttempt(ctx context.Context, store *storage.Store, run storage.RunMetadata, assessment storage.RecoveryAssessment, reason string) (*workflow.FailedAttemptRecord, error) {
	if !assessment.WorktreeOwnershipIntact {
		return nil, nil
	}
	spec, err := savedWorktreeSpec(store, run)
	if err != nil {
		return nil, err
	}
	stepID := run.LastStepID
	if run.PreResumeBoundary.Active && run.NextStepSeq == run.PreResumeBoundary.BoundaryStepSeq {
		stepID = ""
	}
	record := workflow.FailedAttemptRecord{
		StepID: stepID, PlanVersion: run.StateSnapshot.PlanVersion, ExecutionMode: run.StateSnapshot.ExecutionMode,
		FailureCategory: workflow.FaultNonRetryable, FailureCode: "crash_aborted", Message: reason,
	}
	for _, previous := range run.FailedAttempts {
		if previous.FailureCode == record.FailureCode {
			return &previous, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	saved, err := captureFailedAttempt(ctx, store, spec, run, record)
	if err == nil && saved == nil {
		return nil, errors.New("crash evidence was not saved")
	}
	return saved, err
}

func (app application) clearRunAuth(store *storage.Store, run storage.RunMetadata) error {
	record, ok := app.pluginRecords[run.ExecutorSelection.Builder]
	if !ok || record.ManifestSHA256 != run.BuilderPlugin.ManifestSHA256 {
		return nil
	}
	scope := run.ExecutorSelection.BuilderInstance
	if scope == "" {
		scope = run.ExecutorSelection.Builder
	}
	dir, err := store.RunDir(run.RunID)
	if err != nil {
		return err
	}
	return pluginhost.ClearAbandonedAuth(dir, scope, pluginhost.SessionAuthFiles(record.Manifest))
}

// Recovery diagnostics remain read-only. A new run can collect abandoned
// copies only after obtaining both the run lock and proof of process exit.
func (app application) reapAbandonedAuth(ctx context.Context, store *storage.Store, stderr io.Writer) {
	if len(app.pluginRecords) == 0 {
		return
	}
	runs, err := store.ListRuns(storage.ListRunsOptions{Status: workflow.StatusRunning})
	if err != nil {
		return
	}
	for _, item := range runs.Runs {
		if ctx.Err() != nil {
			return
		}
		if item.ActiveLock || !item.Compatible || len(pluginhost.SessionAuthFiles(app.pluginRecords[item.BuilderExecutor].Manifest)) == 0 {
			continue
		}
		lock, err := store.LockRun(item.RunID)
		if err != nil {
			continue
		}
		run, assessment, err := store.AssessRecovery(ctx, item.RunID)
		if err == nil && run.Status == workflow.StatusRunning && !assessment.ResidualProcessActive && store.RequireNoResidualProcesses(item.RunID) == nil {
			if err := app.clearRunAuth(store, run); err != nil {
				fmt.Fprintf(stderr, "[CSM] Could not clean staged authentication for run %s\n", item.RunID)
			}
		}
		lock.Close()
	}
}
