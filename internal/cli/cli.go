package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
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
	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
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
				return commandError(stdout, stderr, "invalid_arguments", fmt.Sprintf("unknown command %q", args[0]))
			}
			return unknownCommand(stdout, stderr, args[:depth])
		}
	}
	remaining := args[depth:]
	flags := cmd.newFlagSet()
	command := strings.Join(args[:depth], " ")
	if cmd.AliasFor != "" {
		command = cmd.AliasFor
	}
	// A target CLI may be another copy of the host. Do not let an inherited
	// executor lease silently turn that child into a new orchestrator.
	if os.Getenv(cepp.ExecLockEnv) != "" && !helpRequested(flags, remaining) {
		switch command {
		case "help", "ping", "version", "status", "runs list", "runs checkpoints", "runs verification", "runs diff", "storage usage":
		default:
			return commandError(stdout, stderr, "nested_execution", "an executor cannot delegate to CSM or change CSM state. Return the request to the host")
		}
	}
	if flags.Lookup("plugins-dir") != nil {
		dir, err := scanPluginsDir(flags, remaining)
		if err != nil {
			return commandError(stdout, stderr, "invalid_arguments", err.Error())
		}
		if cmd.Name != "resume" && cmd.Name != "recover" {
			app.discoverPlugins(ctx, dir)
		}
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

	switch command {
	case "storage usage", "storage gc":
		return runStorage(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "cancel", "run", "resume", "status", "runs land", "runs export", "runs recover", "runs cleanup", "runs checkpoints", "runs verification", "runs diff":
		if err := flags.Parse(remaining); err != nil {
			return commandError(stdout, stderr, "invalid_arguments", err.Error())
		}
		if flags.NArg() != 0 {
			return commandError(stdout, stderr, "invalid_arguments", "unexpected positional arguments. See csm "+command+" --help")
		}
		if command == "resume" {
			switch flagValue[string](flags, "decision") {
			case "accept", "continue", "rollback", "abort":
				return commandError(stdout, stderr, "invalid_arguments", "manual recovery decisions have been removed. Use runs recover --to-pause for an abandoned run or --abort to terminate a pause")
			}
		}
		if flagValue[bool](flags, "brief") && (flagWasSet(flags, "result") || flagWasSet(flags, "rates") || flagValue[bool](flags, "dry-run")) {
			return commandError(stdout, stderr, "invalid_arguments", "--brief summarizes run progress. Omit it for --dry-run, --result or --rates")
		}
		if flagWasSet(flags, "rates") && flagWasSet(flags, "result") {
			return commandError(stdout, stderr, "invalid_arguments", "use --rates for a run cost report or --result for one node")
		}
		id := flagValue[string](flags, "run-id")
		if command != "run" {
			if id == "" {
				return commandError(stdout, stderr, "invalid_arguments", "--run-id is required")
			}
			if err := workflow.ValidateRunID(id); err != nil {
				return commandError(stdout, stderr, "invalid_arguments", err.Error())
			}
		}
		store, err := openStore(flags)
		if err != nil {
			return commandError(stdout, stderr, "state_dir", err.Error())
		}
		if command == "run" {
			return app.planCommand(ctx, command, flags, store, storage.PlanHeader{}, stdout, stderr)
		}
		header, err := store.ReadPlan(id)
		if errors.Is(err, os.ErrNotExist) {
			return commandError(stdout, stderr, "run_not_found", fmt.Sprintf("run %q was not found. Check --state-dir or use csm runs list", id))
		}
		if err != nil && !errors.Is(err, storage.ErrNotPlan) {
			return commandError(stdout, stderr, "invalid_run_state", err.Error())
		}
		if err == nil {
			if header.Schema == storage.StaticSchema && (command == "resume" || command == "runs recover") {
				app.discoverPlugins(ctx, flagValue[string](flags, "plugins-dir"))
			}
			return app.planCommand(ctx, command, flags, store, header, stdout, stderr)
		}
		if flagWasSet(flags, "result") || flagWasSet(flags, "graph") || flagWasSet(flags, "result-version") {
			if command == "status" || command == "runs verification" || command == "runs diff" || command == "runs checkpoints" {
				return commandError(stdout, stderr, "invalid_result", "historical workflow has no versioned result")
			}
		}
		switch command {
		case "status":
			result := statusWorkflow(ctx, flags, store)
			var view any = result
			if flagValue[bool](flags, "brief") {
				view = result.brief()
			}
			if !writeJSON(stdout, stderr, view) || result.Trace == nil {
				return 1
			}
			return 0
		case "runs verification":
			return runVerificationReports(store, id, stdout, stderr)
		case "runs checkpoints", "runs diff":
			return runWorktreeCommand(ctx, cmd.Name, flags, store, stdout, stderr)
		default:
			return commandError(stdout, stderr, "read_only_run", "historical or incompatible run: use its matching CLI, plugins and state root")
		}
	case "executors list", "executors inspect", "executors audit", "executors check", "executors verify":
		return app.runExecutors(ctx, cmd.Name, flags, remaining, stdout, stderr)
	case "runs list":
		return listRuns(flags, remaining, stdout, stderr)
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

func (app application) executorBuilder(req workflow.RunRequest, ex executor.Executor, store *storage.Store) *roleadapter.BuilderExecutorAdapter {
	return &roleadapter.BuilderExecutorAdapter{
		RoleVersion: req.BuilderPolicy.RoleVersion, Permissions: req.BuilderPolicy.Permissions, VerifierMode: req.RoleModes.Verifier, ReviewerMode: req.RoleModes.Reviewer,
		Executor: ex, Workspace: req.Workspace, SessionAction: req.BuilderPolicy.SessionAction, Resources: req.BuilderResources,
		Policy:                    executionPolicy(req.BuilderPolicy),
		VerifyRepairSessionAction: req.VerifierConfig.VerifyRepairSessionAction,

		VerifyBinaries: func(ctx context.Context) error {
			if err := app.verifyBuilderVersion(ctx, req); err != nil {
				return err
			}
			return app.verifyBuilderEnvironment(ctx, req)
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
		req.BuilderResources = snapshot
	}
	return err
}

func openStore(flags *flag.FlagSet) (*storage.Store, error) {
	stateDir, _, err := resolveStateDir(flags)
	if err != nil {
		return nil, err
	}
	return storage.New(stateDir, storage.LegacyGraph)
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

func readVerifierConfig(flags *flag.FlagSet) (workflow.VerifierConfig, error) {
	var config workflow.VerifierConfig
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
	if flagWasSet(flags, "verify-spec") && len(config.Commands) == 0 {
		return config, errors.New("empty verification spec")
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
	if err := config.Validate(workflow.RoleModeCommand); err != nil {
		return config, err
	}
	for i := range config.Commands {
		config.Commands[i].Source = verifier.SourceCLI
	}
	return config, nil
}
