package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/codex"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Run executes a CLI command with explicit streams and returns its exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if code, handled := fake.MaybeRunWorker(args, os.Stdin, stdout, stderr); handled {
		return code
	}
	if len(args) == 0 {
		return ping(stdout, stderr)
	}

	cmd := &rootCommand
	depth := 0
	for depth < len(args) && len(cmd.Subcommands) > 0 && !strings.HasPrefix(args[depth], "-") {
		cmd = cmd.child(args[depth])
		depth++
		if cmd == nil {
			if depth == 1 && !helpRequested(rootCommand.newFlagSet(), args[depth:]) {
				result := cliFailure(workflow.RunRequest{}, "invalid_arguments",
					fmt.Errorf("unknown command %q", args[0]), stderr)
				writeJSON(stdout, stderr, result)
				return 1
			}
			return unknownCommand(stdout, stderr, args[:depth])
		}
	}
	remaining := args[depth:]
	flags := cmd.newFlagSet()
	if helpRequested(flags, remaining) {
		return showHelp(cmd, false, stdout, stderr)
	}
	if cmd.Name == "help" {
		return runHelp(flags, remaining, stdout, stderr)
	}
	if len(cmd.Subcommands) > 0 || cmd.Name == "ping" || cmd.Name == "version" {
		if err := flags.Parse(remaining); err != nil {
			return commandError(stdout, stderr, "invalid_arguments", err.Error())
		}
		if flags.NArg() != 0 {
			return commandError(stdout, stderr, "invalid_arguments", "unexpected positional arguments")
		}
		switch cmd.Name {
		case "ping":
			return ping(stdout, stderr)
		case "version":
			if !writeJSON(stdout, stderr, versionInfo()) {
				return 1
			}
			return 0
		default:
			return commandError(stdout, stderr, "invalid_arguments", "specify a subcommand. See "+cmd.Usage)
		}
	}

	var result workflow.RunResult
	command := strings.Join(args[:depth], " ")
	if cmd.AliasFor != "" {
		command = cmd.AliasFor
	}
	switch command {
	case "status":
		result := statusWorkflow(flags, remaining)
		if !writeJSON(stdout, stderr, result) || result.Trace == nil {
			return 1
		}
		return 0
	case "run":
		result = runWorkflow(ctx, flags, remaining, stderr)
	case "resume":
		result = resumeWorkflow(ctx, flags, remaining, stderr)
	case "executors list", "executors inspect", "executors check":
		return runExecutors(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "runs list":
		return listRuns(flags, remaining, stdout, stderr)
	case "config show", "config validate":
		return runConfig(cmd.Name, flags, remaining, stdout, stderr)
	default:
		return unknownCommand(stdout, stderr, args[:depth])
	}
	if !writeJSON(stdout, stderr, result) {
		return 1
	}

	switch result.Status {
	case workflow.StatusCompleted:
		return 0
	case workflow.StatusInterrupted:
		return 10
	case workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted, workflow.StatusMaxStepsExceeded, workflow.StatusAborted, workflow.StatusPausedLimit:
		return 2
	case workflow.StatusTimedOut:
		return 124
	case workflow.StatusCanceled:
		return 130
	default:
		return 1
	}
}

func ping(stdout, stderr io.Writer) int {
	if _, err := fmt.Fprintln(stdout, `{"status":"ok","name":"CSM"}`); err != nil {
		fmt.Fprintf(stderr, "[CSM] Write connectivity response: %q\n", err.Error())
		return 1
	}
	return 0
}

func writeJSON(stdout, stderr io.Writer, result any) bool {
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintf(stderr, "[CSM] Write JSON response: %q\n", err.Error())
		return false
	}
	return true
}

func runWorkflow(ctx context.Context, flags *flag.FlagSet, args []string, stderr io.Writer) workflow.RunResult {
	parseErr := flags.Parse(args)
	req := workflow.RunRequest{
		Requirement: flagValue[string](flags, "task"),
		TaskID:      flagValue[string](flags, "task-id"),
		RunID:       flagValue[string](flags, "run-id"),
		Limits: workflow.RunLimits{
			MaxVerifyReworks: flagValue[int](flags, "max-verify-reworks"),
			MaxReviewReworks: flagValue[int](flags, "max-review-reworks"),
			MaxReplans:       flagValue[int](flags, "max-replans"),
			MaxSteps:         flagValue[int](flags, "max-steps"),
		},
	}
	if parseErr != nil {
		return cliFailure(req, "invalid_arguments", parseErr, stderr)
	}
	if flags.NArg() != 0 {
		return cliFailure(req, "invalid_arguments", fmt.Errorf("unexpected positional arguments %q", flags.Args()), stderr)
	}
	if flagWasSet(flags, "max-rework") {
		maxRework := flagValue[int](flags, "max-rework")
		if maxRework < 0 {
			return cliFailure(req, "invalid_arguments", errors.New("max-rework must be non-negative"), stderr)
		}
		if !flagWasSet(flags, "max-verify-reworks") {
			req.Limits.MaxVerifyReworks = maxRework
		}
		if !flagWasSet(flags, "max-review-reworks") {
			req.Limits.MaxReviewReworks = maxRework
		}
	}
	timeout := flagValue[time.Duration](flags, "timeout")
	if timeout < 0 {
		return cliFailure(req, "invalid_arguments", errors.New("timeout must be non-negative"), stderr)
	}
	builderIdleTimeout := flagValue[time.Duration](flags, "builder-idle-timeout")
	if builderIdleTimeout < 0 {
		return cliFailure(req, "invalid_arguments", errors.New("builder idle timeout must be non-negative"), stderr)
	}
	plannerMode := flagValue[string](flags, "planner-mode")
	reviewerMode := flagValue[string](flags, "reviewer-mode")
	builderMode := flagValue[string](flags, "builder-mode")
	builderExecutor := flagValue[string](flags, "builder-executor")
	fakeScenario := flagValue[string](flags, "fake-executor-scenario")
	req.RoleModes = workflow.DefaultRoleModes()
	req.RoleModes.Planner, req.RoleModes.Reviewer = workflow.RoleMode(plannerMode), workflow.RoleMode(reviewerMode)
	req.RoleModes.Builder = workflow.RoleMode(builderMode)
	if builderExecutor != "" && !flagWasSet(flags, "builder-mode") {
		req.RoleModes.Builder = workflow.RoleModeExecutor
	}
	if plannerMode == "" || reviewerMode == "" {
		return cliFailure(req, "invalid_arguments", errors.New("planner and reviewer modes must be mock or external"), stderr)
	}
	if builderMode == "" {
		return cliFailure(req, "invalid_arguments", errors.New("builder mode must be mock or executor"), stderr)
	}
	runtimeCfg, err := resolveRuntimeConfig(flags)
	if err != nil {
		req.ExecutorSelection.Builder = builderExecutor
		return cliFailure(req, "invalid_config", err, stderr)
	}
	if req.RoleModes.Builder == workflow.RoleModeExecutor {
		req.ExecutorSelection.Builder = builderExecutor
		req.Workspace = flagValue[string](flags, "workspace")
		idleTimeout := builderIdleTimeout
		if builderExecutor == fake.Name && fakeScenario == fake.ScenarioIdleTimeout && !flagWasSet(flags, "builder-idle-timeout") {
			idleTimeout = 500 * time.Millisecond
		}
		req.BuilderPolicy = workflow.BuilderPolicy{
			RequireNativeSandbox: flagValue[bool](flags, "require-native-sandbox"), RequireNetworkIsolation: flagValue[bool](flags, "require-network-isolation"),
			ApprovalMode: flagValue[string](flags, "builder-approval-mode"), IdleTimeoutMs: idleTimeout.Milliseconds(),
			SessionAction: workflow.SessionActionNew, Model: runtimeCfg.BuilderModel, Effort: runtimeCfg.BuilderEffort,
		}
		if builderExecutor == codex.Name {
			req.BuilderExecutorConfig = runtimeCfg.Codex
		}
		if idleTimeout > 0 && req.BuilderPolicy.IdleTimeoutMs == 0 {
			req.BuilderPolicy.IdleTimeoutMs = 1
		}
	}
	if flagWasSet(flags, "run-id") {
		if err := workflow.ValidateRunID(req.RunID); err != nil {
			return cliFailure(req, "invalid_request", err, stderr)
		}
	}
	if err := req.Validate(); err != nil {
		return cliFailure(req, "invalid_request", err, stderr)
	}
	if realBuilder(req) {
		path, err := codex.ResolveBinary(req.BuilderExecutorConfig.BinaryPath)
		if err != nil {
			return cliFailure(req, string(executor.FailureBinaryNotFound), err, stderr)
		}
		req.BuilderExecutorConfig.BinaryPath = path
	}
	ex, err := selectedBuilder(req, fakeScenario)
	if err != nil {
		return cliFailure(req, "invalid_request", err, stderr)
	}
	if ex != nil {
		req.Workspace, err = filepath.Abs(req.Workspace)
		if err != nil {
			return cliFailure(req, "invalid_request", fmt.Errorf("resolve workspace: %w", err), stderr)
		}
	}
	config, err := mockConfig(flagValue[string](flags, "mock-scenario"), flagValue[string](flags, "mock-config"))
	if err != nil {
		return cliFailure(req, "invalid_mock_config", err, stderr)
	}
	components, cursors, err := mockagent.NewComponentsWithCursors(config, mockagent.Cursors{})
	if err != nil {
		return cliFailure(req, "invalid_mock_config", err, stderr)
	}
	store, err := openStore(flags)
	if err != nil {
		return cliFailure(req, "state_dir", err, stderr)
	}
	engine, err := orchestration.NewEngineWithStore(ctx, store.BlobStore())
	if err != nil {
		return cliFailure(req, "engine_setup", err, stderr)
	}

	if req.TaskID == "" {
		req.TaskID = newID()
	}
	generateID := req.RunID == ""
	var lock *storage.RunLock
	for {
		if generateID {
			req.RunID = newID()
		}
		lock, err = store.CreateRun(req.RunID)
		if !generateID || !errors.Is(err, storage.ErrRunExists) {
			break
		}
	}
	if err != nil {
		return cliFailure(req, storageErrorCode(err), err, stderr)
	}
	defer lock.Close()

	meta := storage.RunMetadata{
		RunID: req.RunID, TaskID: req.TaskID, Requirement: req.Requirement, Limits: req.Limits, RoleModes: req.RoleModes,
		Status: workflow.StatusRunning, StateSnapshot: initialState(req, workflow.StatusRunning),
		ExecutorMode: req.RoleModes.ExecutorMode(), Simulated: req.RoleModes.AnySimulated(),
		Disclaimer: req.RoleModes.SimulationDisclaimerForBuilder(realBuilder(req)), MockConfig: config,
	}
	if ex != nil {
		meta.ExecutorSelection, meta.Workspace, meta.BuilderPolicy = req.ExecutorSelection, req.Workspace, req.BuilderPolicy
		meta.BuilderExecutorConfig = req.BuilderExecutorConfig
		if ex.Name() == fake.Name {
			meta.FakeScenario = fakeScenario
		}
		components.Builder = executorBuilder(req, ex, store, stderr)
	}
	if err := store.Commit(meta, workflow.ExecutionTrace{StartedAt: time.Now()}); err != nil {
		return cliFailure(req, "storage_error", err, stderr)
	}
	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	result := engine.Run(ctx, req, components, diagnosticWriter(stderr, req))
	if err := commitResult(store, meta, result, cursors()); err != nil {
		return cliFailure(req, "storage_error", err, stderr)
	}
	return result
}

type statusResult struct {
	RunID                 string                         `json:"run_id"`
	Status                workflow.Status                `json:"status"`
	ActiveLock            bool                           `json:"active_lock"`
	RoleModes             workflow.RoleModes             `json:"role_modes"`
	ResumeCount           int                            `json:"resume_count"`
	Interrupt             *workflow.PendingInterrupt     `json:"interrupt"`
	State                 workflow.State                 `json:"state"`
	Trace                 *workflow.ExecutionTrace       `json:"trace"`
	TokenUsage            *workflow.RunTokenUsageSummary `json:"token_usage,omitempty"`
	Error                 *workflow.ErrorInfo            `json:"error"`
	ExecutorSelection     workflow.ExecutorSelection     `json:"executor_selection,omitzero"`
	Workspace             string                         `json:"workspace,omitempty"`
	BuilderPolicy         *workflow.BuilderPolicy        `json:"builder_policy,omitempty"`
	BuilderExecutorConfig workflow.ExecutorRuntimeConfig `json:"builder_executor_config,omitzero"`
	NextStepSeq           int                            `json:"next_step_seq,omitempty"`
	LastStepID            string                         `json:"last_step_id,omitempty"`
	BuilderSession        *workflow.SessionRef           `json:"builder_session,omitempty"`
	ExecutorMode          string                         `json:"executor_mode,omitempty"`
	Simulated             bool                           `json:"simulated,omitempty"`
	Disclaimer            string                         `json:"disclaimer,omitempty"`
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
		result.BuilderExecutorConfig = meta.BuilderExecutorConfig
		result.NextStepSeq, result.LastStepID, result.BuilderSession = meta.NextStepSeq, meta.LastStepID, meta.BuilderSession
		result.ExecutorMode, result.Simulated, result.Disclaimer = meta.ExecutorMode, meta.Simulated, meta.Disclaimer
	}
	return result
}

func resumeWorkflow(ctx context.Context, flags *flag.FlagSet, args []string, stderr io.Writer) workflow.RunResult {
	parseErr := parseRunFlags(flags, args)
	req := workflow.RunRequest{RunID: flagValue[string](flags, "run-id")}
	failure := func(code string, err error) workflow.RunResult {
		result := failureResult(req, code, err)
		fmt.Fprintf(stderr, "%s Resume failed: %q\n", diagnosticPrefix(req), err.Error())
		return result
	}
	if parseErr != nil {
		return failure("invalid_arguments", parseErr)
	}
	interruptID := flagValue[string](flags, "interrupt-id")
	if strings.TrimSpace(interruptID) == "" {
		return failure("invalid_arguments", errors.New("--interrupt-id is required"))
	}
	timeout := flagValue[time.Duration](flags, "timeout")
	if timeout < 0 {
		return failure("invalid_arguments", errors.New("timeout must be non-negative"))
	}
	sessionAction := workflow.SessionAction(flagValue[string](flags, "builder-session-action"))
	switch sessionAction {
	case workflow.SessionActionNew, workflow.SessionActionContinue:
	default:
		return failure("invalid_arguments", errors.New("--builder-session-action must be new or continue"))
	}
	input := resumeInput{
		planJSON:   flagValue[string](flags, "plan-json"),
		planFile:   flagValue[string](flags, "plan-file"),
		reviewJSON: flagValue[string](flags, "review-json"),
		reviewFile: flagValue[string](flags, "review-file"),
		decision:   flagValue[string](flags, "decision"),
		summary:    flagValue[string](flags, "summary"),
		feedback:   flagValue[string](flags, "feedback"),
		abort:      flagValue[bool](flags, "abort"),
		reason:     flagValue[string](flags, "reason"),
	}
	payload, err := input.payload(flags, interruptID)
	if err != nil {
		return failure("invalid_arguments", err)
	}

	store, err := openStore(flags)
	if err != nil {
		return failure("state_dir", err)
	}
	lock, err := store.LockRun(req.RunID)
	if err != nil {
		return failure(storageErrorCode(err), err)
	}
	defer lock.Close()
	snapshot, err := store.ValidateForResume(req.RunID, orchestration.GraphVersion)
	if err != nil {
		return failure("invalid_run_state", err)
	}
	meta := snapshot.Metadata
	req = workflow.RunRequest{
		RunID: meta.RunID, TaskID: meta.TaskID, Requirement: meta.Requirement, RoleModes: meta.RoleModes, Limits: meta.Limits,
		ExecutorSelection: meta.ExecutorSelection, Workspace: meta.Workspace, BuilderPolicy: meta.BuilderPolicy,
		BuilderExecutorConfig: meta.BuilderExecutorConfig,
	}
	if err := workflow.ValidateResumePayload(*meta.PendingInterrupt, payload); err != nil {
		return failure("invalid_resume", err)
	}
	if err := validateResumeMetadata(req, meta); err != nil {
		return failure("invalid_run_state", err)
	}
	ex, err := selectedBuilder(req, meta.FakeScenario)
	if err != nil {
		return failure("invalid_run_state", err)
	}
	components, cursors, err := mockagent.NewComponentsWithCursors(meta.MockConfig, meta.MockCursors)
	if err != nil {
		return failure("invalid_mock_config", err)
	}
	if ex != nil {
		req.BuilderPolicy.SessionAction = sessionAction
		components.Builder = executorBuilder(req, ex, store, stderr)
	}
	engine, err := orchestration.NewEngineWithStore(ctx, store.BlobStore())
	if err != nil {
		return failure("engine_setup", err)
	}
	if err := store.MarkRunning(req.RunID); err != nil {
		return failure("storage_error", err)
	}

	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	result := engine.Resume(ctx, orchestration.ResumeRequest{
		RunID: req.RunID, RoleModes: req.RoleModes, ExecutorSelection: req.ExecutorSelection, Limits: req.Limits, Pending: *meta.PendingInterrupt,
		Payload: payload, State: meta.StateSnapshot, Trace: snapshot.Trace, ResumeCount: meta.ResumeCount,
	}, components, diagnosticWriter(stderr, req))
	if err := commitResult(store, meta, result, cursors()); err != nil {
		return failure("storage_error", err)
	}
	return result
}

type resumeInput struct {
	planJSON, planFile, reviewJSON, reviewFile string
	decision, summary, feedback, reason        string
	abort                                      bool
}

func (input resumeInput) payload(flags *flag.FlagSet, interruptID string) (workflow.ResumePayload, error) {
	action := ""
	actions := 0
	for _, option := range []string{"plan-json", "plan-file", "review-json", "review-file", "decision", "abort"} {
		if flagWasSet(flags, option) {
			action = option
			actions++
		}
	}
	if actions != 1 {
		return workflow.ResumePayload{}, errors.New("specify exactly one of --plan-json, --plan-file, --review-json, --review-file, --decision, or --abort")
	}
	if action != "decision" && (flagWasSet(flags, "summary") || flagWasSet(flags, "feedback")) {
		return workflow.ResumePayload{}, errors.New("--summary and --feedback require --decision")
	}
	if action != "abort" && flagWasSet(flags, "reason") {
		return workflow.ResumePayload{}, errors.New("--reason requires --abort")
	}

	payload := workflow.ResumePayload{InterruptID: interruptID}
	switch action {
	case "plan-json", "plan-file":
		data, err := resumeJSON(input.planJSON, input.planFile, action == "plan-file")
		if err != nil {
			return payload, err
		}
		output, err := decodePlanOutput(data)
		if err != nil {
			return payload, fmt.Errorf("decode plan JSON: %w", err)
		}
		payload.PlanOutput = &output
	case "review-json", "review-file":
		data, err := resumeJSON(input.reviewJSON, input.reviewFile, action == "review-file")
		if err != nil {
			return payload, err
		}
		var output workflow.ReviewerOutput
		if err := decodeObject(data, &output); err != nil {
			return payload, fmt.Errorf("decode review JSON: %w", err)
		}
		payload.ReviewOutput = &output
	case "decision":
		decision := workflow.ReviewDecision(input.decision)
		switch decision {
		case workflow.ReviewDecisionApprove, workflow.ReviewDecisionRevise, workflow.ReviewDecisionReplan:
		default:
			return payload, fmt.Errorf("unsupported review decision %q", decision)
		}
		payload.ReviewOutput = &workflow.ReviewerOutput{Decision: decision, Summary: input.summary, Feedback: input.feedback}
	case "abort":
		if !input.abort {
			return payload, errors.New("--abort must be true")
		}
		payload.Abort, payload.AbortReason = true, input.reason
	}
	return payload, nil
}

func decodePlanOutput(data []byte) (workflow.PlannerOutput, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return workflow.PlannerOutput{}, err
	}
	var output workflow.PlannerOutput
	if _, wrapped := fields["plan"]; wrapped {
		err := decodeObject(data, &output)
		return output, err
	}
	if err := decodeObject(data, &output.Plan); err != nil {
		return output, err
	}
	output.Summary = output.Plan.Summary
	return output, nil
}

func decodeObject(data []byte, out any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return errors.New("expected a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("expected a single JSON object")
	}
	return nil
}

func resumeJSON(inline, path string, fromFile bool) ([]byte, error) {
	if !fromFile {
		return []byte(inline), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read response JSON file: %w", err)
	}
	return data, nil
}

func validateResumeMetadata(req workflow.RunRequest, meta storage.RunMetadata) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if meta.ResumeCount == math.MaxInt || !meta.FinishedAt.IsZero() {
		return errors.New("invalid prior resume count or execution trace")
	}
	pending := meta.PendingInterrupt
	var node string
	var mode workflow.RoleMode
	switch pending.Kind {
	case workflow.InterruptPlanRequired:
		node, mode = "planner", meta.RoleModes.Planner
	case workflow.InterruptReviewRequired:
		node, mode = "reviewer", meta.RoleModes.Reviewer
	default:
		return fmt.Errorf("unsupported pending interrupt kind %q", pending.Kind)
	}
	if pending.Node != node || mode != workflow.RoleModeExternal {
		return errors.New("pending interrupt does not target an external role")
	}
	return nil
}

func commitResult(store *storage.Store, meta storage.RunMetadata, result workflow.RunResult, cursors mockagent.Cursors) error {
	meta.Status, meta.StateSnapshot, meta.Error = result.Status, result.State, result.Error
	meta.ResumeCount, meta.PendingInterrupt, meta.MockCursors = result.ResumeCount, result.Interrupt, cursors
	meta.ExecutorMode, meta.Simulated, meta.Disclaimer = result.ExecutorMode, result.Simulated, result.Disclaimer
	return store.Commit(meta, result.Trace)
}

func executorBuilder(req workflow.RunRequest, ex executor.Executor, store *storage.Store, stderr io.Writer) workflow.Builder {
	return &roleadapter.BuilderExecutorAdapter{
		Executor: ex, Workspace: req.Workspace, SessionAction: req.BuilderPolicy.SessionAction,
		Policy: executor.Policy{
			RequireNativeSandbox: req.BuilderPolicy.RequireNativeSandbox, RequireNetworkIsolation: req.BuilderPolicy.RequireNetworkIsolation,
			NetworkAccess: req.BuilderPolicy.NetworkAccess, ApprovalMode: req.BuilderPolicy.ApprovalMode,
			Model: req.BuilderPolicy.Model, Effort: req.BuilderPolicy.Effort,
			IdleTimeout: time.Duration(req.BuilderPolicy.IdleTimeoutMs) * time.Millisecond,
		},
		AllocateStep: func(name string, mode workflow.ExecutionMode, action workflow.SessionAction) (workflow.StepAllocation, error) {
			return store.AllocateStepForSession(req.RunID, name, mode, action)
		},
		OnStepUsage: func(stepID, name string, mode workflow.ExecutionMode, ok bool, usage workflow.TokenUsage) {
			if err := store.RecordStepUsage(req.RunID, stepID, name, mode, ok, usage); err != nil {
				fmt.Fprintf(stderr, "%s Record step usage for %s: %q\n", diagnosticPrefix(req), stepID, err.Error())
			}
		},
	}
}

func newID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func parseRunFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments %q", flags.Args())
	}
	runID := flagValue[string](flags, "run-id")
	if runID == "" {
		return errors.New("--run-id is required")
	}
	return workflow.ValidateRunID(runID)
}

func openStore(flags *flag.FlagSet) (*storage.Store, error) {
	stateDir, _, err := resolveStateDir(flags)
	if err != nil {
		return nil, err
	}
	return storage.New(stateDir, orchestration.GraphVersion)
}

func storageErrorCode(err error) string {
	var locked *storage.ErrRunLocked
	switch {
	case errors.As(err, &locked):
		return "run_locked"
	case errors.Is(err, storage.ErrRunExists):
		return "run_exists"
	default:
		return "storage_error"
	}
}

func executionContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

func realBuilder(req workflow.RunRequest) bool {
	return req.RoleModes.Builder == workflow.RoleModeExecutor && req.ExecutorSelection.Builder == codex.Name
}

func diagnosticPrefix(req workflow.RunRequest) string {
	if realBuilder(req) {
		return "[CSM]"
	}
	return "[MOCK]"
}

func diagnosticWriter(stderr io.Writer, req workflow.RunRequest) func(workflow.TraceEvent) {
	prefix := diagnosticPrefix(req)
	return func(event workflow.TraceEvent) { logDiagnostic(stderr, prefix, event) }
}

func flagWasSet(flags *flag.FlagSet, name string) bool {
	found := false
	flags.Visit(func(option *flag.Flag) {
		if option.Name == name {
			found = true
		}
	})
	return found
}

func mockConfig(scenario, source string) (mockagent.Config, error) {
	if source == "" {
		return mockagent.Preset(scenario)
	}
	trimmed := strings.TrimSpace(source)
	if strings.HasPrefix(trimmed, "{") || json.Valid([]byte(trimmed)) {
		return mockagent.ParseConfig([]byte(trimmed))
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return mockagent.Config{}, fmt.Errorf("read mock config: %w", err)
	}
	return mockagent.ParseConfig(data)
}

func cliFailure(req workflow.RunRequest, code string, err error, stderr io.Writer) workflow.RunResult {
	result := failureResult(req, code, err)
	now := time.Now()
	event := workflow.TraceEvent{
		Sequence: 1, Timestamp: now, Type: workflow.TraceRunFinished,
		Status: workflow.StatusFailed, Summary: result.Error.Message, Error: result.Error,
	}
	logDiagnostic(stderr, diagnosticPrefix(req), event)
	result.Trace = workflow.ExecutionTrace{
		StartedAt: now, FinishedAt: now, NodeSequence: []string{}, Events: []workflow.TraceEvent{event},
	}
	return result
}

func failureResult(req workflow.RunRequest, code string, err error) workflow.RunResult {
	info := &workflow.ErrorInfo{Code: code, Message: err.Error()}
	state := initialState(req, workflow.StatusFailed)
	state.Error = info
	modes := req.RoleModes.WithDefaults()
	return workflow.RunResult{
		Simulated: modes.AnySimulated(), ExecutorMode: modes.ExecutorMode(), Disclaimer: modes.SimulationDisclaimerForBuilder(realBuilder(req)),
		RunID: req.RunID, TaskID: req.TaskID, RoleModes: modes, Status: workflow.StatusFailed, Error: info,
		State: state, Trace: workflow.ExecutionTrace{NodeSequence: []string{}, Events: []workflow.TraceEvent{}},
	}
}

func initialState(req workflow.RunRequest, status workflow.Status) workflow.State {
	return workflow.State{
		TaskID: req.TaskID, Requirement: req.Requirement, Status: status, ExecutionMode: workflow.ExecutionModeBuild,
		Quotas: workflow.Quotas{
			MaxVerifyReworks: req.Limits.MaxVerifyReworks,
			MaxReviewReworks: req.Limits.MaxReviewReworks,
			MaxReplans:       req.Limits.MaxReplans,
		},
	}
}

func logDiagnostic(stderr io.Writer, prefix string, event workflow.TraceEvent) {
	switch event.Type {
	case workflow.TraceNodeStarted:
		fmt.Fprintf(stderr, "%s %s started\n", prefix, event.Node)
	case workflow.TraceNodeFinished:
		fmt.Fprintf(stderr, "%s %s finished (%d ms)\n", prefix, event.Node, event.DurationMs)
	case workflow.TraceRouteSelected:
		fmt.Fprintf(stderr, "%s %s -> %s\n", prefix, event.FromNode, event.ToNode)
	case workflow.TraceInterrupted:
		fmt.Fprintf(stderr, "%s Run interrupted at %s\n", prefix, event.Node)
	case workflow.TraceResumed:
		fmt.Fprintf(stderr, "%s Run resumed at %s\n", prefix, event.Node)
	case workflow.TraceRunFinished:
		if event.Error != nil {
			fmt.Fprintf(stderr, "%s Run finished with %s (%d ms) %q\n", prefix, event.Status, event.DurationMs, event.Error.Message)
		} else {
			fmt.Fprintf(stderr, "%s Run finished with %s (%d ms)\n", prefix, event.Status, event.DurationMs)
		}
	}
}
