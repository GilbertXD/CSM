package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

func listRuns(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := flags.Parse(args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	if flags.NArg() != 0 {
		return commandError(stdout, stderr, "invalid_arguments", "unexpected positional arguments. See csm runs list --help.")
	}
	limit := flagValue[int](flags, "limit")
	if limit < 0 {
		return commandError(stdout, stderr, "invalid_arguments", "--limit must be non-negative")
	}
	store, err := openStore(flags)
	if err != nil {
		return commandError(stdout, stderr, "state_dir", err.Error())
	}
	result, err := store.ListRuns(storage.ListRunsOptions{
		Status: workflow.Status(flagValue[string](flags, "status")),
		Limit:  limit,
	})
	if err != nil {
		return commandError(stdout, stderr, "storage_error", err.Error())
	}
	if !writeJSON(stdout, stderr, result) {
		return 1
	}
	return 0
}

type statusResult struct {
	StorageSchemaVersion int                             `json:"storage_schema_version"`
	GraphVersion         string                          `json:"graph_version"`
	FailedAttempts       []workflow.FailedAttemptRecord  `json:"failed_attempts,omitempty"`
	CrashAborted         bool                            `json:"crash_aborted,omitempty"`
	VerifierConfig       workflow.VerifierConfig         `json:"verifier_config,omitzero"`
	LastVerification     *workflow.VerificationReportRef `json:"last_verification,omitempty"`
	RunID                string                          `json:"run_id"`
	Status               workflow.Status                 `json:"status"`
	ActiveLock           bool                            `json:"active_lock"`
	RoleModes            workflow.RoleModes              `json:"role_modes"`
	ResumeCount          int                             `json:"resume_count"`
	Interrupt            *workflow.PendingInterrupt      `json:"interrupt"`
	State                workflow.State                  `json:"state"`
	Trace                *workflow.ExecutionTrace        `json:"trace"`
	TokenUsage           *workflow.RunTokenUsageSummary  `json:"token_usage,omitempty"`
	UsageSummary         *usage.Summary                  `json:"usage_summary,omitempty"`
	CostReport           *usage.CostReport               `json:"cost_report,omitempty"`
	Error                *workflow.ErrorInfo             `json:"error"`
	ExecutorSelection    workflow.ExecutorSelection      `json:"executor_selection,omitzero"`
	Workspace            string                          `json:"workspace,omitempty"`
	WorkspaceSpec        workflow.WorkspaceSnapshot      `json:"workspace_spec,omitzero"`
	CodeCheckpoint       *workflow.CodeCheckpoint        `json:"code_checkpoint,omitempty"`
	Delivery             *workflow.DeliverySummary       `json:"delivery,omitempty"`
	WorktreeCleanedAt    time.Time                       `json:"worktree_cleaned_at,omitzero"`
	BuilderTransport     *transportStatus                `json:"builder_transport,omitempty"`
	BuilderPolicy        *workflow.BuilderPolicy         `json:"builder_policy,omitempty"`
	BuilderConfig        json.RawMessage                 `json:"builder_config,omitempty"`
	BuilderCLIVersion    workflow.CLIVersionSnapshot     `json:"builder_cli_version,omitzero"`
	BuilderPlugin        workflow.PluginSnapshot         `json:"builder_plugin,omitzero"`
	BuilderAuth          workflow.AuthSelector           `json:"builder_auth,omitzero"`
	BuilderResources     workflow.ResourceSnapshot       `json:"builder_resources,omitzero"`
	NextStepSeq          int                             `json:"next_step_seq,omitempty"`
	LastStepID           string                          `json:"last_step_id,omitempty"`
	BuilderSession       *workflow.SessionRef            `json:"builder_session,omitempty"`
	ExecutorMode         string                          `json:"executor_mode,omitempty"`
	Simulated            bool                            `json:"simulated,omitempty"`
	Disclaimer           string                          `json:"disclaimer,omitempty"`
}

func statusWorkflow(ctx context.Context, flags *flag.FlagSet, args []string) statusResult {
	parseErr := parseRunFlags(flags, args)
	runID := flagValue[string](flags, "run-id")
	failure := func(code string, err error) statusResult {
		return statusResult{RunID: runID, Status: workflow.StatusFailed, Error: &workflow.ErrorInfo{Code: code, Message: err.Error()}}
	}
	if parseErr != nil {
		return failure("invalid_arguments", parseErr)
	}
	store, err := openStore(flags)
	if err != nil {
		return failure("state_dir", err)
	}
	snapshot, err := store.LoadStatus(runID)
	if err != nil {
		return failure(executorErrorCode(err, "invalid_run_state"), err)
	}
	meta := snapshot.Metadata
	var checkpoint *workflow.CodeCheckpoint
	if snapshot.CodeCheckpoints != nil {
		if !meta.CrashAborted && requiresWorktreeCheckForInspection(meta.Status) {
			spec, err := savedWorktreeSpec(store, meta)
			if err != nil {
				return failure("invalid_run_state", err)
			}
			if err := workspace.VerifySavedInspection(ctx, spec, meta.ExpectedWorktreeHEAD, meta.WorktreeInspectionSHA256, meta.WorktreeReftableSHA256,
				!meta.WorktreeCleanedAt.IsZero(), checkpointRefExpectations(*snapshot.CodeCheckpoints)); err != nil {
				return failure(executorErrorCode(err, "invalid_run_state"), err)
			}
		}
		checkpoint = snapshot.CodeCheckpoints.LastActiveCheckpoint()
	}
	legacyUsage := store.SummarizeRunUsage(runID, meta)
	unifiedUsage := buildFixedRunUsageSummary(runID, legacyUsage, meta)
	costReport, costErr := loadAndEstimateCost(flagValue[string](flags, "rates"), unifiedUsage)
	if costErr != nil {
		return failure("invalid_rates", costErr)
	}
	result := statusResult{
		FailedAttempts: meta.FailedAttempts, CrashAborted: meta.CrashAborted,
		StorageSchemaVersion: meta.StorageSchemaVersion, GraphVersion: meta.GraphVersion, RunID: meta.RunID, Status: meta.Status, ActiveLock: snapshot.ActiveLock, RoleModes: meta.RoleModes,
		ResumeCount: meta.ResumeCount, Interrupt: meta.PendingInterrupt, State: meta.StateSnapshot,
		Trace: &snapshot.Trace, TokenUsage: &legacyUsage, UsageSummary: &unifiedUsage, CostReport: costReport, Error: meta.Error,
		WorkspaceSpec: meta.WorkspaceSpec, CodeCheckpoint: checkpoint, Delivery: meta.Delivery,
		WorktreeCleanedAt: meta.WorktreeCleanedAt, Workspace: meta.Workspace,
		VerifierConfig: meta.VerifierConfig, LastVerification: meta.LastVerification,
		ExecutorMode: meta.ExecutorMode, Simulated: meta.Simulated, Disclaimer: meta.Disclaimer,
	}
	if meta.RoleModes.Builder == workflow.RoleModeExecutor {
		result.ExecutorSelection, result.Workspace, result.BuilderPolicy = meta.ExecutorSelection, meta.Workspace, &meta.BuilderPolicy
		result.BuilderConfig, result.BuilderAuth, result.BuilderResources = meta.BuilderConfig, meta.BuilderAuth, meta.BuilderResources
		result.BuilderCLIVersion = meta.BuilderCLIVersion.Clone()
		result.BuilderPlugin = meta.BuilderPlugin
		result.BuilderTransport = new(describeTransport(meta.BuilderTransport))
		result.NextStepSeq, result.LastStepID, result.BuilderSession = meta.NextStepSeq, meta.LastStepID, meta.BuilderSession
	}
	return result
}

func requiresWorktreeCheckForInspection(status workflow.Status) bool {
	// These statuses can have in-progress or leftover Builder edits. Inspection
	// uses the committed snapshot that LoadStatus has already validated.
	switch status {
	case workflow.StatusRunning, workflow.StatusFailed, workflow.StatusTimedOut,
		workflow.StatusCanceled, workflow.StatusEnvRetryBudgetExhausted, workflow.StatusProtocolRetryBudgetExhausted:
		return false
	default:
		return true
	}
}

func cleanupStatusAllowed(status workflow.Status) (string, string, bool) {
	if status.AllowsWorktreeCleanup() {
		return "", "", true
	}
	switch status {
	case workflow.StatusRunning:
		return "run_running", "cannot clean up a running workflow", false
	case workflow.StatusPausedLimit:
		return "run_paused_limit", "abort the paused workflow via resume --abort before cleanup", false
	case workflow.StatusInterrupted:
		return "run_interrupted", "cannot clean up an interrupted workflow; abort it via resume --abort first, then run cleanup", false
	default:
		return "cleanup_not_allowed", fmt.Sprintf("cannot clean up a workflow with non-terminal status %q", status), false
	}
}

func runWorktreeCommand(ctx context.Context, command string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := parseRunFlags(flags, args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	runID := flagValue[string](flags, "run-id")
	store, err := openStore(flags)
	if err != nil {
		return commandError(stdout, stderr, "state_dir", err.Error())
	}
	if command == "cleanup" {
		lock, err := store.LockRun(runID)
		if err != nil {
			return commandError(stdout, stderr, storageErrorCode(err), err.Error())
		}
		defer lock.Close()
		if err := store.RequireNoResidualProcesses(runID); err != nil {
			return commandError(stdout, stderr, executorErrorCode(err, "invalid_run_state"), err.Error())
		}
	}
	snapshot, err := store.LoadStatus(runID)
	if err != nil {
		return commandError(stdout, stderr, "invalid_run_state", err.Error())
	}
	meta, manifest := snapshot.Metadata, snapshot.CodeCheckpoints
	if manifest == nil {
		return commandError(stdout, stderr, "worktree_required", "this command requires a managed worktree run")
	}
	discardDirty := command == "cleanup" && flagValue[bool](flags, "discard-dirty")
	if command == "cleanup" {
		if code, message, ok := cleanupStatusAllowed(meta.Status); !ok {
			return commandError(stdout, stderr, code, message)
		}
		if discardDirty && !meta.Status.AllowsDiscardDirtyCleanup() {
			return commandError(stdout, stderr, "discard_dirty_not_allowed", "--discard-dirty requires a terminal failure or abort")
		}
	}
	spec, err := savedWorktreeSpec(store, meta)
	if err != nil {
		return commandError(stdout, stderr, "invalid_run_state", err.Error())
	}
	if (command == "cleanup" && !meta.WorktreeCleanedAt.IsZero()) ||
		(command != "cleanup" && !meta.CrashAborted && requiresWorktreeCheckForInspection(meta.Status)) {
		if err := verifySavedWorktree(ctx, spec, meta, *manifest, true); err != nil {
			return commandError(stdout, stderr, executorErrorCode(err, "invalid_run_state"), err.Error())
		}
	}

	var result any
	switch command {
	case "checkpoints":
		result = manifest
	case "diff":
		from, to := flagValue[string](flags, "from"), flagValue[string](flags, "to")
		fromSHA, err := diffEndpoint(*manifest, from, "base", manifest.BaseCommit)
		if err != nil {
			return commandError(stdout, stderr, "invalid_arguments", err.Error())
		}
		toSHA, err := diffEndpoint(*manifest, to, "head", manifest.ActiveHead)
		if err != nil {
			return commandError(stdout, stderr, "invalid_arguments", err.Error())
		}
		diff, err := workspace.DiffBetween(ctx, spec, fromSHA, toSHA)
		if err != nil {
			return commandError(stdout, stderr, "git_diff", err.Error())
		}
		result = runDiffResult{
			RunID: runID, From: from, To: to, FromSHA: fromSHA, ToSHA: toSHA,
			Patch: diff.Patch, DiffStat: workflow.DiffStat(diff.DiffStat),
		}
	case "cleanup":
		if meta.WorktreeCleanedAt.IsZero() {
			if err := workspace.CleanupWorktreeWithOptions(ctx, spec, meta.ExpectedWorktreeHEAD, discardDirty, checkpointRefExpectations(*manifest)...); err != nil {
				return commandError(stdout, stderr, executorErrorCode(err, "worktree_cleanup"), err.Error())
			}
			if err := store.MarkWorktreeCleaned(runID); err != nil {
				return commandError(stdout, stderr, "storage_error", err.Error())
			}
			snapshot, err := store.LoadStatus(runID)
			if err != nil {
				return commandError(stdout, stderr, "storage_error", err.Error())
			}
			meta = snapshot.Metadata
		}
		result = runCleanupResult{
			OK: true, RunID: runID, WorktreePath: spec.WorktreePath, Branch: spec.Branch, WorktreeCleanedAt: meta.WorktreeCleanedAt,
		}
	}
	if !writeJSON(stdout, stderr, result) {
		return 1
	}
	return 0
}

type runDiffResult struct {
	RunID    string            `json:"run_id"`
	From     string            `json:"from"`
	To       string            `json:"to"`
	FromSHA  string            `json:"from_sha"`
	ToSHA    string            `json:"to_sha"`
	Patch    string            `json:"patch"`
	DiffStat workflow.DiffStat `json:"diff_stat"`
}

type runCleanupResult struct {
	OK                bool      `json:"ok"`
	RunID             string    `json:"run_id"`
	WorktreePath      string    `json:"worktree_path"`
	Branch            string    `json:"branch"`
	WorktreeCleanedAt time.Time `json:"worktree_cleaned_at"`
}

func diffEndpoint(manifest workflow.CodeCheckpointManifest, endpoint, defaultName, defaultSHA string) (string, error) {
	if endpoint == defaultName {
		return defaultSHA, nil
	}
	for _, checkpoint := range manifest.Checkpoints {
		if checkpoint.ID == endpoint {
			return checkpoint.CommitSHA, nil
		}
	}
	return "", fmt.Errorf("unknown diff endpoint %q. Expected %s or a code checkpoint ID", endpoint, defaultName)
}

func runVerificationReports(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	if err := parseRunFlags(flags, args); err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	runID := flagValue[string](flags, "run-id")
	store, err := openStore(flags)
	if err != nil {
		return commandError(stdout, stderr, "state_dir", err.Error())
	}
	reports, latest, err := store.VerificationReports(runID)
	if err != nil {
		return commandError(stdout, stderr, executorErrorCode(err, "invalid_run_state"), err.Error())
	}
	if !writeJSON(stdout, stderr, struct {
		RunID            string                          `json:"run_id"`
		Reports          []workflow.VerificationReport   `json:"reports"`
		LastVerification *workflow.VerificationReportRef `json:"last_verification"`
	}{runID, reports, latest}) {
		return 1
	}
	return 0
}
