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
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/builtins"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type application struct {
	resolved          *resolution
	registry          *registry.Registry
	plugins           *pluginhost.Store
	pluginRecords     map[string]pluginhost.PluginRecord
	pluginDiagnostics []pluginhost.Diagnostic
	pluginStoreError  error
	dispatchBudget    *dispatchbudget.Guard
}

// Run executes a CLI command with explicit streams and returns its exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return RunWithRegistry(ctx, builtins.NewRegistry(), args, stdout, stderr)
}

// RunWithRegistry executes the same CLI with a caller-supplied executor registry.
func RunWithRegistry(ctx context.Context, reg *registry.Registry, args []string, stdout, stderr io.Writer) int {
	if reg == nil {
		return commandError(stdout, stderr, "executor_registry", "executor registry is required")
	}
	app := application{registry: reg, resolved: new(resolution)}
	if code, handled := reg.RunWorker(args, os.Stdin, stdout, stderr); handled {
		return code
	}
	if len(args) == 0 {
		return ping(stdout, stderr)
	}

	rootCommand := commandTree()
	cmd := &rootCommand
	depth := 0
	for depth < len(args) && len(cmd.Subcommands) > 0 && !strings.HasPrefix(args[depth], "-") {
		cmd = cmd.child(args[depth])
		depth++
		if cmd == nil {
			if depth == 1 && !helpRequested(rootCommand.newFlagSet(), args[depth:]) {
				result := app.cliFailure(workflow.RunRequest{}, "invalid_arguments",
					fmt.Errorf("unknown command %q", args[0]), stderr)
				writeJSON(stdout, stderr, result)
				return 1
			}
			return unknownCommand(stdout, stderr, args[:depth])
		}
	}
	remaining := args[depth:]
	flags := cmd.newFlagSet()
	if flags.Lookup("plugins-dir") != nil {
		dir, err := scanPluginsDir(flags, remaining)
		if err != nil {
			return commandError(stdout, stderr, "invalid_arguments", err.Error())
		}
		app.discoverPlugins(ctx, dir)
	}
	if helpRequested(flags, remaining) {
		return app.showHelp(cmd, false, stdout, stderr)
	}
	if cmd.Name == "help" {
		return app.runHelp(&rootCommand, flags, remaining, stdout, stderr)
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
			if !writeJSON(stdout, stderr, app.versionInfo()) {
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
	case "cancel", "run", "resume", "status", "runs recover", "runs cleanup", "runs checkpoints", "runs verification", "runs diff":
		probe := cmd.newFlagSet()
		if probe.Parse(remaining) == nil && probe.NArg() == 0 {
			store, err := openStore(probe)
			if err == nil && (command == "run" && (flagWasSet(probe, "plan") || flagWasSet(probe, "executor")) || command != "run" && store.IsPlan(flagValue[string](probe, "run-id"))) {
				return app.planCommand(ctx, command, probe, store, stdout, stderr)
			}
			if command == "resume" && (flagWasSet(probe, "challenge-file") || flagWasSet(probe, "target") || flagWasSet(probe, "verify-spec") || flagWasSet(probe, "instances-dir") || flagWasSet(probe, "config")) {
				return commandError(stdout, stderr, "invalid_arguments", "task plan flags require a task plan run")
			}
		}
	}
	switch command {
	case "status":
		result := statusWorkflow(ctx, flags, remaining)
		if !writeJSON(stdout, stderr, result) || result.Trace == nil {
			return 1
		}
		return 0
	case "run":
		result = app.runWorkflow(ctx, flags, remaining, stderr)
		if flagValue[bool](flags, "dry-run") {
			if !writeJSON(stdout, stderr, preview{app.resolved.executor, app.resolved, "dry_run", result.OK, result.Error}) || !result.OK {
				return 1
			}
			return 0
		}
	case "resume":
		result = app.resumeWorkflow(ctx, flags, remaining, stderr)
	case "executors list", "executors inspect", "executors audit", "executors check", "executors verify":
		return app.runExecutors(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "runs verification":
		return runVerificationReports(flags, remaining, stdout, stderr)
	case "runs list":
		return listRuns(flags, remaining, stdout, stderr)
	case "runs recover":
		return app.recoverRun(ctx, flags, remaining, stdout, stderr)
	case "runs checkpoints", "runs diff", "runs cleanup":
		return runWorktreeCommand(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "instances list", "instances create", "instances update", "instances inspect", "instances check", "instances remove":
		return app.runInstances(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "config init", "config show", "config validate":
		return app.runConfig(cmd.Name, flags, remaining, stdout, stderr)
	case "plugins list", "plugins inspect", "plugins verify", "plugins install", "plugins remove":
		return app.runPlugins(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "resources list", "resources inspect", "resources add", "resources update", "resources remove", "resources prune":
		return app.runResources(ctx, cmd.Name, flags, remaining, stdout, stderr)
	default:
		return unknownCommand(stdout, stderr, args[:depth])
	}
	var output any = result
	if command == "run" && app.resolved.Effective != nil {
		output = struct {
			workflow.RunResult
			Executor string `json:"executor"`
			*resolution
		}{result, app.resolved.executor, app.resolved}
	}
	if !writeJSON(stdout, stderr, output) {
		return 1
	}
	switch result.Status {
	case workflow.StatusCompleted:
		return 0
	case workflow.StatusInterrupted, workflow.StatusPausedLimit:
		return 10
	case workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted, workflow.StatusMaxStepsExceeded, workflow.StatusAborted,
		workflow.StatusEnvRetryBudgetExhausted, workflow.StatusProtocolRetryBudgetExhausted:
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

func (app application) runWorkflow(ctx context.Context, flags *flag.FlagSet, args []string, stderr io.Writer) workflow.RunResult {
	parseErr := flags.Parse(args)
	req := workflow.RunRequest{
		Requirement:   flagValue[string](flags, "task"),
		TaskID:        flagValue[string](flags, "task-id"),
		RunID:         flagValue[string](flags, "run-id"),
		WorkspaceMode: workflow.WorkspaceMode(flagValue[string](flags, "workspace-mode")),
		BuilderEnvironment: workflow.EnvironmentVerification{
			AllowUnverified:     flagValue[bool](flags, "allow-unverified-env"),
			RequireLiveVerified: flagValue[bool](flags, "require-live-verified"),
		},
		Limits: workflow.RunLimits{
			MaxVerifyReworks:   flagValue[int](flags, "max-verify-reworks"),
			MaxReviewReworks:   flagValue[int](flags, "max-review-reworks"),
			MaxReplans:         flagValue[int](flags, "max-replans"),
			MaxSteps:           flagValue[int](flags, "max-steps"),
			MaxEnvRetries:      flagValue[int](flags, "max-env-retries"),
			MaxProtocolRetries: flagValue[int](flags, "max-protocol-retries"),
			RetryBackoffMs:     flagValue[time.Duration](flags, "retry-backoff").Milliseconds(),
		},
	}
	if parseErr != nil {
		return app.cliFailure(req, "invalid_arguments", parseErr, stderr)
	}
	if flags.NArg() != 0 {
		return app.cliFailure(req, "invalid_arguments", fmt.Errorf("unexpected positional arguments %q", flags.Args()), stderr)
	}
	if flagWasSet(flags, "max-rework") {
		maxRework := flagValue[int](flags, "max-rework")
		if maxRework < 0 {
			return app.cliFailure(req, "invalid_arguments", errors.New("max-rework must be non-negative"), stderr)
		}
		if !flagWasSet(flags, "max-verify-reworks") {
			req.Limits.MaxVerifyReworks = maxRework
		}
		if !flagWasSet(flags, "max-review-reworks") {
			req.Limits.MaxReviewReworks = maxRework
		}
	}
	if flagValue[time.Duration](flags, "retry-backoff") < 0 {
		return app.cliFailure(req, "invalid_arguments", errors.New("retry-backoff must be non-negative"), stderr)
	}
	timeout := flagValue[time.Duration](flags, "timeout")
	if timeout < 0 {
		return app.cliFailure(req, "invalid_arguments", errors.New("timeout must be non-negative"), stderr)
	}
	plannerMode := flagValue[string](flags, "planner-mode")
	reviewerMode := flagValue[string](flags, "reviewer-mode")
	builderMode := flagValue[string](flags, "builder-mode")
	builderExecutor := flagValue[string](flags, "builder-executor")
	builderInstance := flagValue[string](flags, "builder-instance")
	req.RoleModes = workflow.DefaultRoleModes()
	req.RoleModes.Planner, req.RoleModes.Reviewer = workflow.RoleMode(plannerMode), workflow.RoleMode(reviewerMode)
	req.RoleModes.Builder = workflow.RoleMode(builderMode)
	req.RoleModes.Verifier = workflow.RoleMode(flagValue[string](flags, "verifier-mode"))
	var verifyErr error
	req.VerifierConfig, verifyErr = readVerifierConfig(flags, req.RoleModes.Verifier)
	if verifyErr != nil {
		return app.cliFailure(req, "invalid_arguments", verifyErr, stderr)
	}
	if (builderExecutor != "" || builderInstance != "") && !flagWasSet(flags, "builder-mode") {
		req.RoleModes.Builder = workflow.RoleModeExecutor
	}
	if plannerMode == "" || reviewerMode == "" {
		return app.cliFailure(req, "invalid_arguments", errors.New("planner and reviewer modes must be mock or external"), stderr)
	}
	if builderMode == "" {
		return app.cliFailure(req, "invalid_arguments", errors.New("builder mode must be mock or executor"), stderr)
	}
	if builderInstance == "" && flagWasSet(flags, "builder-instance") {
		return app.cliFailure(req, "invalid_arguments", errors.New("--builder-instance must name an instance"), stderr)
	}
	if req.RoleModes.Builder != workflow.RoleModeExecutor && flagWasSet(flags, "executor-config") {
		return app.cliFailure(req, "invalid_arguments", errors.New("--executor-config requires an executor Builder"), stderr)
	}
	if req.RoleModes.Builder != workflow.RoleModeExecutor {
		for _, option := range authFlags() {
			if flagWasSet(flags, option.Name) {
				return app.cliFailure(req, "invalid_arguments", fmt.Errorf("--%s requires an executor Builder", option.Name), stderr)
			}
		}
	}
	assembly, err := runAssemblyInput(flags)
	if err != nil {
		return app.cliFailure(req, "invalid_arguments", err, stderr)
	}
	resRefs, err := parseResourceRefFlags(flags)
	if err != nil {
		return app.cliFailure(req, "invalid_arguments", err, stderr)
	}
	if (flagWasSet(flags, "builder-permissions") || !assembly.IsZero() || len(resRefs) > 0) && req.RoleModes.Builder != workflow.RoleModeExecutor {
		return app.cliFailure(req, "invalid_arguments", errors.New("Run assembly requires an executor Builder"), stderr)
	}
	if flagValue[time.Duration](flags, "builder-idle-timeout") < 0 {
		return app.cliFailure(req, "invalid_arguments", errors.New("builder idle timeout must be non-negative"), stderr)
	}
	if flagWasSet(flags, "run-id") {
		if err := workflow.ValidateRunID(req.RunID); err != nil {
			return app.cliFailure(req, "invalid_request", err, stderr)
		}
	}

	var selected *instance.Instance
	var def instance.Definition
	if builderInstance != "" {
		if req.RoleModes.Builder != workflow.RoleModeExecutor {
			return app.cliFailure(req, "invalid_arguments", errors.New("--builder-instance requires executor mode"), stderr)
		}
		instances, err := app.openInstanceStore(flags)
		if err != nil {
			return app.cliFailure(req, "instances_dir", err, stderr)
		}
		selected, err = instances.Open(builderInstance)
		if err != nil {
			return app.cliFailure(req, executorErrorCode(err, "invalid_instance"), err, stderr)
		}
		defer selected.Close()
		def = selected.Definition()
		if flagWasSet(flags, "builder-executor") && builderExecutor != def.Executor {
			return app.cliFailure(req, "invalid_arguments", errors.New("--builder-executor conflicts with the selected instance"), stderr)
		}
		builderExecutor = def.Executor
	}
	if req.RoleModes.Builder == workflow.RoleModeExecutor {
		req.ExecutorSelection = workflow.ExecutorSelection{Builder: builderExecutor, BuilderInstance: builderInstance}
		req.Workspace = flagValue[string](flags, "workspace")
	} else if req.RoleModes.Verifier == workflow.RoleModeCommand {
		req.Workspace = flagValue[string](flags, "workspace")
		if req.Workspace == "" {
			req.Workspace = "."
		}
	}
	runtimeCfg, _, err := app.loadRuntimeConfig(flags)
	if err != nil {
		return app.cliFailure(req, "invalid_config", err, stderr)
	}
	if err := req.Validate(); err != nil {
		return app.cliFailure(req, "invalid_request", err, stderr)
	}
	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	repo, err := app.resolveWorkspace(ctx, &req)
	if err != nil {
		return app.cliFailure(req, "invalid_request", err, stderr)
	}
	if req.WorkspaceMode == workflow.WorkspaceModeWorktree {
		if !flagWasSet(flags, "max-env-retries") {
			req.Limits.MaxEnvRetries = 1
		}
		if !flagWasSet(flags, "max-protocol-retries") {
			req.Limits.MaxProtocolRetries = 1
		}
	}
	if err := req.Validate(); err != nil {
		return app.cliFailure(req, "invalid_request", err, stderr)
	}
	if req.RoleModes.Builder == workflow.RoleModeExecutor || req.RoleModes.Verifier == workflow.RoleModeCommand {
		req.Workspace, err = filepath.Abs(req.Workspace)
		if err != nil {
			return app.cliFailure(req, "invalid_request", fmt.Errorf("resolve workspace: %w", err), stderr)
		}
	}
	app.resolved.WorkspaceMode = req.WorkspaceMode
	app.resolved.Deferred = []string{"execution_permissions", "final_workspace", "step_allocation", "builder_preflight"}
	if req.RoleModes.Builder == workflow.RoleModeExecutor {
		var mcpTransports []string
		if len(resRefs) > 0 {
			resStore, storeErr := openResourceStore(flags)
			if storeErr != nil {
				return app.cliFailure(req, "resources_dir", storeErr, stderr)
			}
			var cleanupStage func()
			assembly, _, mcpTransports, cleanupStage, err = resolveAndStageResourceRefs(ctx, resStore, resRefs, nil, assembly)
			if err != nil {
				return app.cliFailure(req, executorErrorCode(err, "resource_error"), err, stderr)
			}
			defer cleanupStage()
		}
		profile, err := readPermissions(flags, "builder-permissions")
		if err != nil {
			return app.cliFailure(req, "invalid_arguments", err, stderr)
		}
		req.BuilderEnvironment.WeakIsolation = flagValue[string](flags, "allow-weak-isolation") == req.ExecutorSelection.Builder && req.ExecutorSelection.Builder != ""
		if err := app.configureBuilder(ctx, &req, runtimeCfg, def, flags, selected, assembly, profile); err != nil {
			return app.cliFailure(req, executorErrorCode(err, "invalid_request"), err, stderr)
		}
		if reg, ok := app.registry.Lookup(req.ExecutorSelection.Builder); ok {
			if err := checkWrites(reg, req); err != nil {
				return app.cliFailure(req, "write_isolation_required", err, stderr)
			}
			if err := app.checkTaskAuditAdmission(ctx, req.TaskID, reg, req.BuilderConfig, req.BuilderAuth, req.VerifierConfig.VerifyRepairSessionAction == workflow.SessionActionContinue, assembly, selected, mcpTransports); err != nil {
				return app.cliFailure(req, executorErrorCode(err, "capability_admission_denied"), err, stderr)
			}
		}
	}
	if _, err := resolveCommandDispatchBudget(flags, "", "run-validate", true); err != nil {
		return app.cliFailure(req, "invalid_arguments", err, stderr)
	}
	ex, err := app.selectedBuilder(req)
	if err != nil {
		return app.cliFailure(req, "invalid_request", err, stderr)
	}
	ex = withTransport(ex, runtimeCfg.Proxy)
	config, err := mockConfig(flagValue[string](flags, "mock-scenario"), flagValue[string](flags, "mock-config"))
	if err != nil {
		return app.cliFailure(req, "invalid_mock_config", err, stderr)
	}
	components, cursors, err := mockagent.NewComponentsWithCursors(config, mockagent.Cursors{})
	if err != nil {
		return app.cliFailure(req, "invalid_mock_config", err, stderr)
	}
	store, err := openStore(flags)
	if err != nil {
		return app.cliFailure(req, "state_dir", err, stderr)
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
		retry, layoutErr := app.validateCandidate(ctx, store, req, repo, generateID)
		if retry {
			continue
		}
		if layoutErr != nil {
			return app.cliFailure(req, executorErrorCode(layoutErr, storageErrorCode(layoutErr)), layoutErr, stderr)
		}
		if flagValue[bool](flags, "dry-run") {
			return workflow.RunResult{OK: true}
		}
		lock, err = store.CreateRun(req.RunID)
		if !generateID || !errors.Is(err, storage.ErrRunExists) {
			break
		}
	}
	if err != nil {
		return app.cliFailure(req, storageErrorCode(err), err, stderr)
	}
	defer lock.Close()
	if runDir, dirErr := store.RunDir(req.RunID); dirErr == nil {
		if err := verifier.PinInputs(runDir, req.VerifierConfig.Commands); err != nil {
			return app.cliFailure(req, "verification_inputs", err, stderr)
		}
		guard, budgetErr := resolveCommandDispatchBudget(flags, filepath.Join(runDir, "dispatch-budget.json"), "run:"+req.RunID, true)
		if budgetErr != nil {
			return app.cliFailure(req, "invalid_arguments", budgetErr, stderr)
		}
		if guard != nil {
			app.dispatchBudget = guard
			ctx = dispatchbudget.WithGuard(ctx, guard)
			if ex != nil && req.BuilderPlugin.IsZero() && guard.IncludeSimulated() {
				ex = dispatchbudget.WrapExecutor(ex, guard, req.ExecutorSelection.BuilderInstance)
			}
		}
	}
	app.reapAbandonedAuth(ctx, store, stderr)
	engine, err := orchestration.NewEngineWithStore(ctx, store.BlobStore())
	if err != nil {
		return app.cliFailure(req, "engine_setup", err, stderr)
	}

	if ex != nil {
		if err := app.prepareRunAssembly(store, &req, selected, assembly); err != nil {
			return app.cliFailure(req, executorErrorCode(err, "invalid_instance_snapshot"), err, stderr)
		}
	}
	meta := storage.RunMetadata{
		RunID: req.RunID, TaskID: req.TaskID, Requirement: req.Requirement, Limits: req.Limits, RoleModes: req.RoleModes,
		VerifierConfig: req.VerifierConfig.Clone(),
		Status:         workflow.StatusRunning, StateSnapshot: initialState(req, workflow.StatusRunning),
		ExecutorMode: req.RoleModes.ExecutorMode(), Simulated: req.RoleModes.AnySimulatedWithBuilder(!app.realBuilder(req)),
		Disclaimer: req.RoleModes.SimulationDisclaimerForBuilder(app.realBuilder(req)), MockConfig: config,
	}
	req.WorkspaceSpec.Mode = req.WorkspaceMode
	if req.WorkspaceMode == workflow.WorkspaceModeWorktree {
		if repo.MainRepoDirtyAtStart {
			fmt.Fprintf(stderr, "%s Warning: main repository has %d uncommitted changes. The worktree starts from committed HEAD %s.\n",
				app.diagnosticPrefix(req), repo.MainRepoDirtyCount, repo.BaseCommit)
		}
		manager, err := createManagedWorktree(ctx, store, req.RunID, repo)
		if err != nil {
			return app.cliFailure(req, executorErrorCode(err, "workspace_setup"), err, stderr)
		}
		req.WorkspaceSpec, req.Workspace = manager.snapshot, manager.spec.WorktreePath
		meta.CodeCheckpointsSHA256, meta.ExpectedWorktreeHEAD = manager.manifestSHA, manager.manifest.ActiveHead
		components.CodeManager = manager
	}
	meta.WorkspaceSpec = req.WorkspaceSpec
	if req.RoleModes.Verifier == workflow.RoleModeCommand {
		meta.Workspace = req.Workspace
		components.Verifier = commandVerifier(req, store, components.CodeManager)
	}
	if ex != nil {
		meta.ExecutorSelection, meta.Workspace, meta.BuilderPolicy = req.ExecutorSelection, req.Workspace, req.BuilderPolicy
		meta.BuilderConfig, meta.BuilderAuth, meta.BuilderResources = req.BuilderConfig, req.BuilderAuth, req.BuilderResources
		meta.BuilderCLIVersion = req.BuilderCLIVersion.Clone()
		meta.BuilderPlugin = req.BuilderPlugin
		meta.BuilderEnvironment = req.BuilderEnvironment
		meta.BuilderTransport = runtimeCfg.Proxy
		components.Builder = app.executorBuilder(req, ex, store, false)
		if components.CodeManager == nil {
			components.FailedBuildHandler = directFailedBuildHandler{store, req.RunID}
		}
	}
	commit := func() error { return store.Commit(meta, workflow.ExecutionTrace{StartedAt: time.Now()}) }
	if req.BuilderPlugin.IsZero() {
		err = commit()
	} else {
		err = app.plugins.WithPinned(ctx, app.pluginRecords[req.BuilderPlugin.Name], commit)
	}
	if err != nil {
		if errors.Is(err, pluginhost.ErrPluginChanged) {
			return app.cliFailure(req, "executor_plugin_changed", err, stderr)
		}
		return app.cliFailure(req, "storage_error", err, stderr)
	}
	if selected != nil {
		if err := selected.Close(); err != nil {
			return app.cliFailure(req, "instance_close", err, stderr)
		}
	}
	result := engine.Run(ctx, req, components, app.diagnosticWriter(stderr, req))
	if err := commitResult(ctx, store, meta, result, cursors()); err != nil {
		return app.cliFailure(req, "storage_error", err, stderr)
	}
	return result
}

func (app application) resumeWorkflow(ctx context.Context, flags *flag.FlagSet, args []string, stderr io.Writer) workflow.RunResult {
	parseErr := parseRunFlags(flags, args)
	req := workflow.RunRequest{RunID: flagValue[string](flags, "run-id")}
	failure := func(code string, err error) workflow.RunResult {
		result := app.failureResult(req, code, err)
		fmt.Fprintf(stderr, "%s Resume failed: %q\n", app.diagnosticPrefix(req), err.Error())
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
		rollbackTo: flagValue[string](flags, "rollback-to"),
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
		return failure(executorErrorCode(err, "invalid_run_state"), err)
	}
	meta := snapshot.Metadata
	if err := store.RequireNoResidualProcesses(req.RunID); err != nil {
		return failure(executorErrorCode(err, "invalid_run_state"), err)
	}
	if meta.Status == workflow.StatusPausedLimit && sessionAction != workflow.SessionActionNew {
		return failure("invalid_resume", errors.New("Builder usage-limit resume requires a new session"))
	}
	req = workflow.RunRequest{
		RunID: meta.RunID, TaskID: meta.TaskID, Requirement: meta.Requirement, RoleModes: meta.RoleModes, Limits: meta.Limits,
		ExecutorSelection: meta.ExecutorSelection, Workspace: meta.Workspace, BuilderPolicy: meta.BuilderPolicy,
		BuilderConfig: meta.BuilderConfig, BuilderAuth: meta.BuilderAuth, BuilderResources: meta.BuilderResources,
		BuilderCLIVersion:  meta.BuilderCLIVersion.Clone(),
		BuilderPlugin:      meta.BuilderPlugin,
		BuilderEnvironment: meta.BuilderEnvironment,
		WorkspaceMode:      meta.WorkspaceSpec.Mode, WorkspaceSpec: meta.WorkspaceSpec,
		VerifierConfig: meta.VerifierConfig.Clone(),
	}
	if err := workflow.ValidateResumePayload(*meta.PendingInterrupt, payload); err != nil {
		return failure("invalid_resume", err)
	}
	if req.RoleModes.Verifier == workflow.RoleModeCommand && payload.PlanOutput != nil {
		dir, err := store.RunDir(req.RunID)
		if err != nil {
			return failure("invalid_run_state", err)
		}
		if err = verifier.PinInputs(dir, payload.PlanOutput.Plan.VerificationCommands); err != nil {
			return failure("verification_inputs", err)
		}
		_, _, err = verifier.MergeCommands(req.VerifierConfig.Commands, payload.PlanOutput.Plan.VerificationCommands)
		if err != nil && !errors.Is(err, verifier.ErrMissingCommands) {
			return failure("invalid_resume", err)
		}
	}
	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	var codeManager workflow.CodeManager
	if snapshot.CodeCheckpoints != nil {
		spec, err := savedWorktreeSpec(store, meta)
		if err != nil {
			return failure("invalid_run_state", err)
		}
		if err := verifySavedWorktree(ctx, spec, meta, *snapshot.CodeCheckpoints, false); err != nil {
			return failure(executorErrorCode(err, "invalid_run_state"), err)
		}
		if payload.RollbackTo != "" {
			if _, _, err := rollbackTarget(*snapshot.CodeCheckpoints, payload.RollbackTo); err != nil {
				return failure("invalid_resume", err)
			}
		}
		codeManager = &worktreeCodeManager{
			store: store, spec: spec, snapshot: meta.WorkspaceSpec,
			manifest: *snapshot.CodeCheckpoints, manifestSHA: meta.CodeCheckpointsSHA256,
		}
	} else if payload.RollbackTo != "" {
		return failure("invalid_resume", errors.New("--rollback-to requires a managed worktree"))
	}
	if err := validateResumeMetadata(req, meta); err != nil {
		return failure("invalid_run_state", err)
	}
	nonBuilder := payload.Abort || (meta.PendingInterrupt.Kind == workflow.InterruptReviewRequired &&
		payload.ReviewOutput != nil && payload.ReviewOutput.Decision == workflow.ReviewDecisionApprove)
	builderResume := req.RoleModes.Builder == workflow.RoleModeExecutor && !nonBuilder
	confirmed, err := confirmTransport(flags, builderResume && meta.StorageSchemaVersion == storage.LegacyStorageSchemaVersion, app.realBuilder(req))
	if err != nil {
		return failure(executorErrorCode(err, "invalid_arguments"), err)
	}
	var ex executor.Executor
	if builderResume {
		if flagWasSet(flags, "builder-session-action") {
			req.BuilderPolicy.SessionAction = sessionAction
		}
		if err := app.verifyBuilderVersion(ctx, req); err != nil {
			return failure(executorErrorCode(err, "executor_version_probe_failed"), err)
		}
		if err := app.verifyBuilderEnvironment(ctx, req); err != nil {
			return failure(executorErrorCode(err, "executor_unverified_environment"), err)
		}
		reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
		if err != nil {
			return failure("unknown_executor", err)
		}
		dir, err := store.RunDir(req.RunID)
		if err != nil {
			return failure("invalid_run_state", err)
		}
		guard, budgetErr := resolveCommandDispatchBudget(flags, filepath.Join(dir, "dispatch-budget.json"), "resume:"+req.RunID, true)
		if budgetErr != nil {
			return failure("invalid_arguments", budgetErr)
		}
		if guard != nil {
			app.dispatchBudget = guard
			ctx = dispatchbudget.WithGuard(ctx, guard)
		}
		if err := store.ValidateResumeAllocation(meta); err != nil {
			return failure("invalid_run_state", err)
		}
		if err := checkResumeBuilder(ctx, reg, req, meta, dir); err != nil {
			return failure(executorErrorCode(err, "executor_not_ready"), err)
		}
		ex, err = app.selectedBuilder(req)
		if err != nil {
			return failure("invalid_run_state", err)
		}
		if confirmed != nil {
			meta.StorageSchemaVersion, meta.BuilderTransport = storage.StorageSchemaVersion, confirmed
		}
		ex = withTransport(ex, meta.BuilderTransport)
	}
	components, cursors, err := mockagent.NewComponentsWithCursors(meta.MockConfig, meta.MockCursors)
	if err != nil {
		return failure("invalid_mock_config", err)
	}
	components.CodeManager = codeManager
	if req.RoleModes.Builder == workflow.RoleModeExecutor && codeManager == nil {
		components.FailedBuildHandler = directFailedBuildHandler{store, req.RunID}
	}
	if req.RoleModes.Verifier == workflow.RoleModeCommand {
		components.Verifier = commandVerifier(req, store, codeManager)
	}
	if req.RoleModes.Builder == workflow.RoleModeExecutor {
		// Approve and abort use a non-executable adapter to preserve the
		// executor's simulation metadata without constructing the executor.
		components.Builder = app.executorBuilder(req, ex, store, flagWasSet(flags, "builder-session-action"))
	}
	engine, err := orchestration.NewEngineWithStore(ctx, store.BlobStore())
	if err != nil {
		return failure("engine_setup", err)
	}
	if err := app.clearRunAuth(store, meta); err != nil {
		return failure("auth_cleanup", err)
	}
	if err := ctx.Err(); err != nil {
		return failure("invalid_resume", err)
	}
	if err := store.MarkRunningWithTransport(req.RunID, confirmed); err != nil {
		return failure(executorErrorCode(err, "storage_error"), err)
	}

	result := engine.Resume(ctx, orchestration.ResumeRequest{
		RunID: req.RunID, RoleModes: req.RoleModes, ExecutorSelection: req.ExecutorSelection, Limits: req.Limits, Pending: *meta.PendingInterrupt,
		Payload: payload, State: meta.StateSnapshot, Trace: snapshot.Trace, ResumeCount: meta.ResumeCount,
	}, components, app.diagnosticWriter(stderr, req))
	if err := commitResult(ctx, store, meta, result, cursors()); err != nil {
		return failure("storage_error", err)
	}
	return result
}

type resumeInput struct {
	planJSON, planFile, reviewJSON, reviewFile      string
	decision, summary, feedback, reason, rollbackTo string
	abort                                           bool
}

func (input resumeInput) payload(flags *flag.FlagSet, interruptID string) (workflow.ResumePayload, error) {
	action := ""
	actions := 0
	for _, option := range []string{"plan-json", "plan-file", "review-json", "review-file", "decision", "resume-build", "abort"} {
		if flagWasSet(flags, option) {
			action = option
			actions++
		}
	}
	if actions != 1 {
		return workflow.ResumePayload{}, errors.New("specify exactly one of --plan-json, --plan-file, --review-json, --review-file, --decision, --resume-build, or --abort")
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
	case "resume-build":
		payload.ResumeBuild = flagValue[bool](flags, "resume-build")
		if !payload.ResumeBuild {
			return payload, errors.New("--resume-build must be true")
		}
	case "abort":
		if !input.abort {
			return payload, errors.New("--abort must be true")
		}
		payload.Abort, payload.AbortReason = true, input.reason
	}
	if flagWasSet(flags, "rollback-to") && (payload.ReviewOutput == nil || payload.ReviewOutput.Decision != workflow.ReviewDecisionReplan) {
		return payload, errors.New("--rollback-to requires a replan review decision")
	}
	payload.RollbackTo = input.rollbackTo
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
	return decodeStrictJSON(data, out)
}

func decodeStrictJSON(data []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("expected a single JSON value")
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
	if req.RoleModes.Builder == workflow.RoleModeExecutor && req.BuilderCLIVersion.IsZero() {
		return errors.New("executor run has no pinned Builder CLI version")
	}
	if meta.ResumeCount == math.MaxInt || !meta.FinishedAt.IsZero() {
		return errors.New("invalid prior resume count or execution trace")
	}
	pending := meta.PendingInterrupt
	var node string
	var mode workflow.RoleMode
	switch pending.Kind {
	case workflow.InterruptBuilderPausedLimit:
		if pending.Node != "builder" || meta.RoleModes.Builder != workflow.RoleModeExecutor ||
			meta.Status != workflow.StatusPausedLimit || pending.PausedLimit == nil ||
			(req.WorkspaceMode == workflow.WorkspaceModeWorktree && !pending.PausedLimit.WorktreeRolledBack) {
			return errors.New("invalid Builder usage-limit pause")
		}
		return nil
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

func commitResult(ctx context.Context, store *storage.Store, meta storage.RunMetadata, result workflow.RunResult, cursors mockagent.Cursors) error {
	if meta.WorkspaceSpec.Mode == workflow.WorkspaceModeWorktree && requiresWorktreeCheckForInspection(result.Status) {
		sha, err := workspace.InspectionDigest(context.WithoutCancel(ctx), meta.WorkspaceSpec.WorktreePath)
		if err != nil {
			return err
		}
		meta.WorktreeInspectionSHA256 = sha
		meta.WorktreeReftableSHA256, err = workspace.InspectionReftableDigest(context.WithoutCancel(ctx), meta.WorkspaceSpec.WorktreeGitDir)
		if err != nil {
			return err
		}
	}
	meta.Status, meta.StateSnapshot, meta.Error = result.Status, result.State, result.Error
	meta.ResumeCount, meta.PendingInterrupt, meta.MockCursors = result.ResumeCount, result.Interrupt, cursors
	meta.ExecutorMode, meta.Simulated, meta.Disclaimer = result.ExecutorMode, result.Simulated, result.Disclaimer
	return store.Commit(meta, result.Trace)
}

func (app application) executorBuilder(req workflow.RunRequest, ex executor.Executor, store *storage.Store, resumeOverride bool) workflow.Builder {
	return &roleadapter.BuilderExecutorAdapter{
		RoleVersion: req.BuilderPolicy.RoleVersion, Permissions: req.BuilderPolicy.Permissions, VerifierMode: req.RoleModes.Verifier, ReviewerMode: req.RoleModes.Reviewer,
		Executor: ex, Workspace: req.Workspace, SessionAction: req.BuilderPolicy.SessionAction, Resources: req.BuilderResources,
		Policy: executionPolicy(req.BuilderPolicy), Simulated: !app.realBuilder(req),
		VerifyRepairSessionAction: req.VerifierConfig.VerifyRepairSessionAction,
		ResumeSessionOverride:     resumeOverride,
		VerifyBinaries: func(ctx context.Context) error {
			if err := app.verifyBuilderVersion(ctx, req); err != nil {
				return err
			}
			return app.verifyBuilderEnvironment(ctx, req)
		},
		AllocateStep: func(name string, mode workflow.ExecutionMode, action workflow.SessionAction, envID string) (workflow.StepAllocation, error) {
			return store.AllocateStepForSession(req.RunID, name, mode, action, envID)
		},
		OnStepUsage: func(stepID, name string, mode workflow.ExecutionMode, ok bool, usage workflow.TokenUsage) error {
			return store.RecordStepUsage(req.RunID, stepID, name, mode, ok, usage)
		},
	}
}

// proxyExecutor grants validated proxy settings at launch. The Builder's
// diagnostic redactor treats policy environment values as credentials.
type proxyExecutor struct {
	executor.Executor
	env map[string]string
}

func (ex proxyExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	env := make(map[string]string, len(req.Policy.Env)+len(ex.env))
	maps.Copy(env, req.Policy.Env)
	maps.Copy(env, ex.env)
	req.Policy.Env = env
	return ex.Executor.Execute(ctx, req)
}

func runAssemblyInput(flags *flag.FlagSet) (instance.RunAssemblyInput, error) {
	instructions, err := instance.LoadSystemInstruction(
		flagValue[string](flags, "run-instructions"), flagValue[string](flags, "run-instructions-file"),
	)
	return instance.RunAssemblyInput{
		Instructions: instructions, RulesDir: flagValue[string](flags, "run-rules-dir"),
		SkillsDir: flagValue[string](flags, "run-skills-dir"), MCPFile: flagValue[string](flags, "run-mcp-file"),
	}, err
}

func (app application) prepareRunAssembly(store *storage.Store, req *workflow.RunRequest, baseline *instance.Instance, input instance.RunAssemblyInput) error {
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return err
	}
	runDir, err := store.RunDir(req.RunID)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	workspace := req.Workspace
	if req.WorkspaceMode == workflow.WorkspaceModeWorktree {
		workspace = filepath.Join(runDir, "worktree")
	}
	if err := req.BuilderAuth.ValidateAgainst(reg.AuthContract, home, reg.EnvironmentContract, workspace, runDir); err != nil {
		return err
	}
	scope := req.ExecutorSelection.BuilderInstance
	if scope == "" {
		scope = req.ExecutorSelection.Builder
		if input.IsZero() {
			return nil
		}
	}
	config := filepath.Join(runDir, "executors", scope, "config")
	if err := isolation.ValidateIsolatedPath(config, home, reg.EnvironmentContract.ProtectedHostPaths, workspace); err != nil {
		return err
	}
	dir, err := store.PrepareInstanceSnapshotDir(req.RunID, scope)
	if err != nil {
		return err
	}
	if baseline == nil && input.IsZero() {
		return nil
	}
	snapshot, err := instance.AssembleRun(dir, baseline, input, reg, req.BuilderAuth)
	if err == nil && snapshot.AssemblyDigest != req.BuilderResources.AssemblyDigest {
		return errors.New("resource sources changed after validation")
	}
	if err == nil {
		req.BuilderResources = workflow.ResourceSnapshot(snapshot)
	}
	return err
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

func (app application) realBuilder(req workflow.RunRequest) bool {
	reg, ok := app.registry.Lookup(req.ExecutorSelection.Builder)
	return req.RoleModes.Builder == workflow.RoleModeExecutor && ok && !reg.Simulated
}

func (app application) diagnosticPrefix(req workflow.RunRequest) string {
	if app.realBuilder(req) {
		return "[CSM]"
	}
	return "[MOCK]"
}

func (app application) diagnosticWriter(stderr io.Writer, req workflow.RunRequest) func(workflow.TraceEvent) {
	prefix := app.diagnosticPrefix(req)
	return func(event workflow.TraceEvent) { logDiagnostic(stderr, prefix, event) }
}

func flagWasSet(flags *flag.FlagSet, name string) bool {
	if flags == nil {
		return false
	}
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

func (app application) cliFailure(req workflow.RunRequest, code string, err error, stderr io.Writer) workflow.RunResult {
	result := app.failureResult(req, code, err)
	now := time.Now()
	event := workflow.TraceEvent{
		Sequence: 1, Timestamp: now, Type: workflow.TraceRunFinished,
		Status: workflow.StatusFailed, Summary: result.Error.Message, Error: result.Error,
	}
	logDiagnostic(stderr, app.diagnosticPrefix(req), event)
	result.Trace = workflow.ExecutionTrace{
		StartedAt: now, FinishedAt: now, NodeSequence: []string{}, Events: []workflow.TraceEvent{event},
	}
	return result
}

func (app application) failureResult(req workflow.RunRequest, code string, err error) workflow.RunResult {
	info := &workflow.ErrorInfo{Code: code, Message: err.Error()}
	state := initialState(req, workflow.StatusFailed)
	state.Error = info
	modes := req.RoleModes.WithDefaults()
	return workflow.RunResult{
		Simulated: modes.AnySimulatedWithBuilder(!app.realBuilder(req)), ExecutorMode: modes.ExecutorMode(), Disclaimer: modes.SimulationDisclaimerForBuilder(app.realBuilder(req)),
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
			MaxEnvRetries:    req.Limits.MaxEnvRetries, MaxProtocolRetries: req.Limits.MaxProtocolRetries,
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
	case workflow.TraceRetryScheduled, workflow.TraceWorktreeRolledBack:
		fmt.Fprintf(stderr, "%s %s\n", prefix, event.Summary)
	case workflow.TraceRunFinished:
		if event.Error != nil {
			fmt.Fprintf(stderr, "%s Run finished with %s (%d ms) %q\n", prefix, event.Status, event.DurationMs, event.Error.Message)
		} else {
			fmt.Fprintf(stderr, "%s Run finished with %s (%d ms)\n", prefix, event.Status, event.DurationMs)
		}
	}
}

func readVerifierConfig(flags *flag.FlagSet, mode workflow.RoleMode) (workflow.VerifierConfig, error) {
	var config workflow.VerifierConfig
	switch mode {
	case workflow.RoleModeMock:
		for _, name := range []string{"verify-spec", "verify-cmd", "verify-timeout", "verify-repair-session-action"} {
			if flagWasSet(flags, name) {
				return config, fmt.Errorf("--%s requires --verifier-mode command", name)
			}
		}
		return config, nil
	case workflow.RoleModeCommand:
	default:
		return config, errors.New("verifier mode must be mock or command")
	}

	timeout := flagValue[time.Duration](flags, "verify-timeout")
	action := workflow.SessionAction(flagValue[string](flags, "verify-repair-session-action"))
	if timeout <= 0 {
		return config, errors.New("--verify-timeout must be positive")
	}
	if action == "" {
		return config, errors.New("--verify-repair-session-action must be new or continue")
	}
	config.DefaultTimeoutMs = max(1, timeout.Milliseconds())
	config.VerifyRepairSessionAction = action
	if flagWasSet(flags, "verify-spec") {
		raw := strings.TrimSpace(flagValue[string](flags, "verify-spec"))
		data := []byte(raw)
		if !strings.HasPrefix(raw, "{") && !strings.HasPrefix(raw, "[") {
			var err error
			data, err = os.ReadFile(raw)
			if err != nil {
				return config, fmt.Errorf("read verification spec: %w", err)
			}
		}
		data = bytes.TrimSpace(data)
		if bytes.HasPrefix(data, []byte{'['}) {
			if err := decodeStrictJSON(data, &config.Commands); err != nil {
				return config, fmt.Errorf("decode verification spec: %w", err)
			}
		} else {
			var command workflow.VerifyCommandSpec
			if err := decodeObject(data, &command); err != nil {
				return config, fmt.Errorf("decode verification spec: %w", err)
			}
			config.Commands = append(config.Commands, command)
		}
	}
	for i, raw := range flagValue[[]string](flags, "verify-cmd") {
		argv, err := verifier.ParseCommandString(raw)
		if err != nil {
			return config, err
		}
		kind := verifier.KindCustom
		base := filepath.Base(argv[0])
		if _, isGoTest := verifier.InstrumentGoTest(argv); isGoTest || base == "pytest" || base == "py.test" {
			kind = verifier.KindTest
		}
		config.Commands = append(config.Commands, workflow.VerifyCommandSpec{
			ID: fmt.Sprintf("cli-%03d", i+1), Kind: kind, Argv: argv, Source: verifier.SourceCLI,
		})
	}
	if err := config.Validate(mode); err != nil {
		return config, err
	}
	for i := range config.Commands {
		config.Commands[i].Source = verifier.SourceCLI
	}
	return config, nil
}

func commandVerifier(req workflow.RunRequest, store *storage.Store, manager workflow.CodeManager) workflow.Verifier {
	worktree, _ := manager.(workflow.VerificationWorktree)
	return &roleadapter.VerifierCommandAdapter{
		Config: req.VerifierConfig.Clone(), Workspace: req.Workspace, Worktree: worktree,
		Allocate: func() (string, string, error) { return store.AllocateVerificationDir(req.RunID) },
		Commit: func(report workflow.VerificationReport) (workflow.VerificationReportRef, error) {
			return store.CommitVerificationReport(req.RunID, report)
		},
	}
}
