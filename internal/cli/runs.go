package cli

import (
	"encoding/json"
	"flag"
	"io"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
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
	RunID             string                         `json:"run_id"`
	Status            workflow.Status                `json:"status"`
	ActiveLock        bool                           `json:"active_lock"`
	RoleModes         workflow.RoleModes             `json:"role_modes"`
	ResumeCount       int                            `json:"resume_count"`
	Interrupt         *workflow.PendingInterrupt     `json:"interrupt"`
	State             workflow.State                 `json:"state"`
	Trace             *workflow.ExecutionTrace       `json:"trace"`
	TokenUsage        *workflow.RunTokenUsageSummary `json:"token_usage,omitempty"`
	Error             *workflow.ErrorInfo            `json:"error"`
	ExecutorSelection workflow.ExecutorSelection     `json:"executor_selection,omitzero"`
	Workspace         string                         `json:"workspace,omitempty"`
	BuilderPolicy     *workflow.BuilderPolicy        `json:"builder_policy,omitempty"`
	BuilderConfig     json.RawMessage                `json:"builder_config,omitempty"`
	BuilderCLIVersion workflow.CLIVersionSnapshot    `json:"builder_cli_version,omitzero"`
	BuilderAuth       workflow.AuthSelector          `json:"builder_auth,omitzero"`
	BuilderResources  workflow.ResourceSnapshot      `json:"builder_resources,omitzero"`
	NextStepSeq       int                            `json:"next_step_seq,omitempty"`
	LastStepID        string                         `json:"last_step_id,omitempty"`
	BuilderSession    *workflow.SessionRef           `json:"builder_session,omitempty"`
	ExecutorMode      string                         `json:"executor_mode,omitempty"`
	Simulated         bool                           `json:"simulated,omitempty"`
	Disclaimer        string                         `json:"disclaimer,omitempty"`
}

func statusWorkflow(flags *flag.FlagSet, args []string) statusResult {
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
		return failure("invalid_run_state", err)
	}
	meta := snapshot.Metadata
	usage := store.SummarizeRunUsage(runID, meta)
	result := statusResult{
		RunID: meta.RunID, Status: meta.Status, ActiveLock: snapshot.ActiveLock, RoleModes: meta.RoleModes,
		ResumeCount: meta.ResumeCount, Interrupt: meta.PendingInterrupt, State: meta.StateSnapshot,
		Trace: &snapshot.Trace, TokenUsage: &usage, Error: meta.Error,
	}
	if meta.RoleModes.Builder == workflow.RoleModeExecutor {
		result.ExecutorSelection, result.Workspace, result.BuilderPolicy = meta.ExecutorSelection, meta.Workspace, &meta.BuilderPolicy
		result.BuilderConfig, result.BuilderAuth, result.BuilderResources = meta.BuilderConfig, meta.BuilderAuth, meta.BuilderResources
		result.BuilderCLIVersion = meta.BuilderCLIVersion.Clone()
		result.NextStepSeq, result.LastStepID, result.BuilderSession = meta.NextStepSeq, meta.LastStepID, meta.BuilderSession
		result.ExecutorMode, result.Simulated, result.Disclaimer = meta.ExecutorMode, meta.Simulated, meta.Disclaimer
	}
	return result
}
