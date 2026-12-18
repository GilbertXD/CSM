package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const (
	rpcID             = 1
	cancelWriteBudget = 30 * time.Millisecond
	cancelGrace       = 75 * time.Millisecond
	pipeDrainBudget   = 250 * time.Millisecond
	defaultStderrTail = 16 << 10
)

func (e *pluginExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (result executor.ExecuteResult, err error) {
	result = executor.ExecuteResult{
		Executor: e.Name(), Simulated: e.record.Manifest.Simulated,
		Observed: executor.ObservedExecution{StepID: req.StepID, ExitCode: -1},
	}
	var sessionPaths []string
	if req.Dirs.SessionDataDir != "" {
		sessionPaths = []string{req.Dirs.SessionDataDir, filepath.Clean(req.Dirs.SessionDataDir)}
	}
	redactor := executor.NewRedactorForValues(sessionPaths)
	hostObserved := true
	launched := false
	defer func() {
		if failure, ok := err.(*executor.ExecutionError); ok {
			failure.ReplaySafe = !launched
			failure.Message = redactor.String(failure.Message)
			result.Outcome, result.FailureKind, result.FailureMessage, result.Retryable =
				failure.Outcome, failure.Kind, failure.Message, failure.Retryable
			result.Observed.TimedOut = hostObserved && failure.Kind == executor.FailureTimeout
			result.Observed.IdleTimedOut = hostObserved && failure.Kind == executor.FailureIdleTimeout
			result.Observed.Canceled = hostObserved && failure.Kind == executor.FailureCanceled
		}
	}()
	if ctx.Err() != nil {
		return result, contextFailure(ctx.Err())
	}
	if req.Policy.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Policy.Timeout)
		defer cancel()
	}
	if err := e.validateExecute(req); err != nil {
		return result, err
	}
	if err := e.record.CheckSandboxComposition(); err != nil {
		return result, executionFailure(executor.FailurePolicyUnsupported, err.Error())
	}
	for _, path := range []*string{&req.Workspace, &req.Dirs.InstanceConfigDir, &req.Dirs.SessionDataDir, &req.Dirs.StepArtifactDir} {
		if *path != "" {
			absolute, err := filepath.Abs(*path)
			if err != nil {
				return result, executionFailure(executor.FailureEnvError, "could not resolve an execution directory")
			}
			*path = absolute
		}
	}
	secrets, err := authSecrets(e.opts.Auth)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "cannot safely read the selected authentication file")
	}
	redactor = executor.NewRedactorForValues(append(slices.Clone(secrets), sessionPaths...))
	check := e.inspectResolved(ctx, e.config, e.opts.Auth, redactor)
	if ctx.Err() != nil {
		return result, contextFailure(ctx.Err())
	}
	if !check.AuthPrerequisites.LocalPrerequisitesMet {
		return result, executionFailure(executor.FailureEnvError, "isolated authentication prerequisites were not met")
	}
	snapshot, names, err := verifiedExecutionConfig(req)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "invalid immutable executor configuration: "+err.Error())
	}
	launchEnv, err := e.launchEnv(req.Policy.Env, names, req.Resources.MCPEnabled)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, err.Error())
	}
	for name, value := range launchEnv {
		if isolation.IsProxyEnvName(name) && isolation.ValidateSafeProxyEnvValue(name, value) == nil {
			continue
		}
		secrets = append(secrets, value)
	}
	sessionDir := filepath.Clean(req.Dirs.SessionDataDir)
	if req.Session.Action == "" || req.Session.Action == executor.SessionActionNew {
		err = isolation.EnsurePrivateDir(sessionDir)
	} else {
		var existing *os.Root
		existing, err = openDir(nil, sessionDir, true)
		if err == nil {
			existing.Close()
		}
	}
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "could not open private session data directory")
	}
	sessionInfo, err := os.Lstat(sessionDir)
	if err != nil || sessionInfo.Mode() != os.ModeDir|0o700 {
		return result, executionFailure(executor.FailureEnvError, "invalid private session data directory")
	}
	secrets = append(secrets, sessionPaths...)
	if resolved, err := filepath.EvalSymlinks(sessionDir); err == nil {
		secrets = append(secrets, resolved)
	}
	redactor = executor.NewRedactorForValues(secrets)
	params := executeParams(e, req, launchEnv)
	frame, err := cepp.EncodeRequest(rpcID, cepp.MethodExecuteRun, params)
	if err != nil {
		return result, protocolError(err.Error())
	}

	dir := filepath.Clean(req.Dirs.StepArtifactDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return result, executionFailure(executor.FailureEnvError, "could not create plugin artifact directory")
	}
	root, err := os.OpenRoot(req.Dirs.StepArtifactDir)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "could not open plugin artifact directory")
	}
	defer root.Close()
	// Inspect the final path component even if the request ends in a separator or dot.
	pathInfo, pathErr := os.Lstat(dir)
	rootInfo, rootErr := root.Stat(".")
	if pathErr != nil || rootErr != nil || !pathInfo.IsDir() || !os.SameFile(pathInfo, rootInfo) || rootInfo.Mode().Perm() != 0o700 {
		return result, executionFailure(executor.FailureEnvError, "plugin artifact directory must be a private 0700 directory")
	}
	lock, err := executor.CreateStepProcessLock(filepath.Join(dir, "exec.lock"))
	if err != nil {
		return result, executionFailure(executor.FailureLockConflict, "could not acquire plugin execution lock")
	}
	defer lock.Close()
	stderrLog, err := root.OpenFile("plugin.stderr.log", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "could not create plugin stderr log")
	}
	defer stderrLog.Close()
	result.Observed.Artifacts.Dir = req.Dirs.StepArtifactDir
	result.Observed.Artifacts.StderrLog = filepath.Join(dir, "plugin.stderr.log")
	result.Observed.SecurityBoundary.WorkspacePath = req.Workspace
	result.Observed.SecurityBoundary.Notes = e.isolationDisclosure(req)

	var stdin, stdout, stderr pipe
	for _, p := range []*pipe{&stdin, &stdout, &stderr} {
		p.read, p.write, err = os.Pipe()
		if err != nil {
			return result, executionFailure(executor.FailureEnvError, "could not create plugin pipe")
		}
		defer p.read.Close()
		defer p.write.Close()
	}
	scope := e.record.executionScope(req)
	// AF_UNIX paths are limited to 104 bytes on Darwin. Never grant shared /tmp.
	var runtimeDir string
	if scope != nil {
		runtimeDir, err = os.MkdirTemp("/tmp", "csm-")
		if err != nil {
			return result, executionFailure(executor.FailureEnvError, "cannot allocate private runtime directory")
		}
		defer os.RemoveAll(runtimeDir)
		scope.writes = append(scope.writes, runtimeDir)
	}
	cmd, err := e.executionProtection().command(e.record.EntryPath, scope)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "cannot enforce host isolation: "+err.Error())
	}
	files := SessionAuthFiles(e.record.Manifest)
	if len(files) > 0 {
		session, errOpen := openDir(nil, filepath.Clean(req.Dirs.SessionDataDir), true)
		if errOpen != nil {
			return result, executionFailure(executor.FailureEnvError, "cannot open private authentication staging directory")
		}
		defer session.Close()
		if clearSessionAuth(session, files) != nil {
			return result, executionFailure(executor.FailureEnvError, "could not clear stale authentication copies")
		}
		defer func() {
			if clearSessionAuth(session, files) != nil {
				result.OK = false
				err = executionFailure(executor.FailureEnvError, "could not clear private authentication copies")
			}
		}()
	}
	cmd.Dir = filepath.Dir(e.record.EntryPath)
	cmd.Env = append(minimalEnv(e.opts.VerificationHome), cepp.ExecLockEnv+"="+strconv.Itoa(cepp.ExecLockFD))
	if scope != nil {
		cmd.Env = append(cmd.Env, "TMPDIR="+dir, "XDG_RUNTIME_DIR="+runtimeDir)
		result.Observed.SecurityBoundary.SandboxMode = e.record.Manifest.SecurityDefaults.SandboxMode
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin.read, stdout.write, stderr.write
	cmd.ExtraFiles = []*os.File{lock}
	executor.ConfigureProcessGroup(cmd)
	guard, budgetErr := e.resolveDispatchBudget(ctx)
	if budgetErr != nil {
		return result, &executor.ExecutionError{
			Outcome:   executor.OutcomeBlocked,
			Kind:      executor.FailureRequestBudget,
			Retryable: false,
			Message:   budgetErr.Error(),
		}
	}
	var lease *dispatchbudget.Lease
	if guard != nil && (!e.record.Manifest.Simulated || guard.IncludeSimulated()) {
		lease, budgetErr = guard.Reserve(dispatchbudget.DispatchRequest{
			Executor: e.Name(),
			Instance: e.opts.InstanceName,
			StepID:   req.StepID,
		})
		if budgetErr != nil {
			return result, &executor.ExecutionError{
				Outcome:   executor.OutcomeBlocked,
				Kind:      executor.FailureRequestBudget,
				Retryable: false,
				Message:   budgetErr.Error(),
			}
		}
	}
	var started time.Time
	err = e.store.start(ctx, e.record, func(string) error {
		started = time.Now()
		err := cmd.Start()
		launched = err == nil
		return err
	})
	lock.Close()
	if err != nil {
		if lease != nil {
			_ = lease.ReleaseStartFailed("start_failed")
		}
		if ctx.Err() != nil {
			return result, contextFailure(ctx.Err())
		}
		return result, executionFailure(executor.FailureEnvError, "could not start pinned plugin: "+err.Error())
	}
	if lease != nil {
		defer func() {
			status := string(result.Outcome)
			failureKind := string(result.FailureKind)
			if failure, ok := err.(*executor.ExecutionError); ok {
				if status == "" {
					status = string(failure.Outcome)
				}
				if failureKind == "" {
					failureKind = string(failure.Kind)
				}
			}
			if status == "" {
				if err == nil {
					status = string(executor.OutcomeCompleted)
				} else {
					status = string(executor.OutcomeFailed)
				}
			}
			_ = lease.Finalize(status, result.Observed.ExitCode, failureKind)
		}()
	}
	stdin.read.Close()
	stdout.write.Close()
	stderr.write.Close()

	var startupFailure *executor.ExecutionError
	if err := executor.RecordProcess(req.Dirs.StepArtifactDir, cmd.Process.Pid, started); err != nil {
		startupFailure = executionFailure(executor.FailureEnvError, "could not record plugin process identity")
	}
	emit, finishEvents := executor.DispatchEvents(req.OnEvent, redactor)
	defer finishEvents()
	out, tail, waitErr, failure := runExecution(ctx, cmd, req, frame, stdin.write, stdout.read, stderr.read,
		started, emit, e.Capabilities().StreamingEvents, maxSecretLength(secrets), startupFailure)
	result.Observed.DurationMs = time.Since(started).Milliseconds()
	result.Observed.ExitCode = cmd.ProcessState.ExitCode()
	result.Observed.EffectiveProgressCount = out.progress
	result.Observed.LogEventCount = out.logs
	result.Observed.StderrTail = redactedTail(tail, req.Policy.MaxStderrBytes, redactor)
	if _, err := stderrLog.WriteString(result.Observed.StderrTail); err != nil && failure == nil {
		failure = executionFailure(executor.FailureEnvError, "could not write plugin stderr log")
	}
	if req.Dirs.InstanceConfigDir != "" {
		after, err := isolation.SnapshotPaths([]string{req.Dirs.InstanceConfigDir}, nil, maxConfigEntries)
		if err != nil || len(isolation.DiffSnapshots(snapshot, after).Unexpected) != 0 {
			return result, protocolError("plugin changed the immutable executor configuration")
		}
	}
	if current, err := os.Lstat(sessionDir); err != nil || current.Mode() != sessionInfo.Mode() || !os.SameFile(sessionInfo, current) {
		return result, protocolError("plugin changed the session data directory boundary")
	}
	if failure != nil {
		return result, failure
	}
	// A clean EOF without a reply is a protocol failure. An abnormal Plugin
	// exit with an otherwise intact stream is a process failure.
	if waitErr != nil && (out.err == nil || errors.Is(out.err, errNoRunReply)) {
		return result, executionFailure(executor.FailureExecutionError, "plugin process exited unsuccessfully")
	}
	if out.err != nil {
		return result, protocolError(out.err.Error())
	}
	hostObserved = false
	reconciled, reconcileErr := e.reconcile(result, req, out.reply, redactor)
	if reconcileErr == nil && e.store != nil && out.reply.Reported != nil && req.Dirs.StepArtifactDir != "" {
		extCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cliVer := e.record.Manifest.VersionSupport.MinVersion
		if cliVer == "" && len(e.record.Manifest.VersionSupport.VerifiedVersions) > 0 {
			cliVer = e.record.Manifest.VersionSupport.VerifiedVersions[0]
		}
		if cliVer == "" {
			cliVer = "0.0.0"
		}
		authMode := cepp.AuthMode(e.opts.Auth.Mode)
		if !authMode.Valid() {
			authMode = e.record.Manifest.AuthContract.DefaultMode
		}
		if !authMode.Valid() {
			authMode = cepp.AuthNone
		}
		if caps, ok, capErr := e.store.DescribeCapabilities(extCtx, e.record.Manifest.Name, cepp.DescribeCapabilitiesParams{
			Config:     e.config,
			CLIVersion: cliVer,
			AuthMode:   authMode,
		}); capErr == nil && ok && caps != nil && caps.Usage != nil && caps.Usage.ExtendedUsageMethod {
			usageRedactor := usageDetailRedactor(e.opts.Auth, launchEnv, sessionPaths)
			if detail, detOK, detErr := e.store.FetchUsageDetail(extCtx, e.record, cepp.UsageDetailParams{
				StepID:          req.StepID,
				StepArtifactDir: req.Dirs.StepArtifactDir,
				BaseUsage:       out.reply.Reported.Usage,
			}, usageRedactor, true); detErr == nil && detOK {
				reconciled.Observed.UsageDetail = detail
			}
		}
	}
	return reconciled, reconcileErr
}

func (e *pluginExecutor) validateExecute(req executor.ExecuteRequest) error {
	if err := executor.ValidateExecutionPolicy(e.Capabilities(), req); err != nil {
		return err
	}
	if err := executor.ValidateSecurityDefaults(executor.SecurityBoundary(e.record.Manifest.SecurityDefaults), req.Policy); err != nil {
		return err
	}
	if err := executor.ValidateSessionRequest(e.Capabilities(), req.Session); err != nil {
		return err
	}
	if req.Session.Executor != "" && req.Session.Executor != e.Name() {
		return &executor.ExecutionError{Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
			Message: "session belongs to another executor"}
	}
	if err := executor.ValidateOutputRequest(e.Capabilities(), req.OutputSchema, req.RequireOutputSchema); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return executionFailure(executor.FailureEnvError, "could not resolve host home")
	}
	protected := e.record.Manifest.EnvironmentContract.ProtectedHostPaths
	if err := executor.ValidateExecutionDirsWithProtectedPaths(req.Workspace, req.Dirs, home, protected); err != nil {
		return err
	}
	if e.opts.VerificationHome != "" {
		if err := executor.ValidateExecutionDirsWithProtectedPaths(req.Workspace, req.Dirs, e.opts.VerificationHome, protected); err != nil {
			return err
		}
	}
	auth, err := e.resolveAuth(e.opts, req.Workspace)
	if err != nil || auth != e.opts.Auth {
		return executionFailure(executor.FailureEnvError, "invalid authentication selection for execution")
	}
	if auth.AuthHome != "" {
		if err := isolation.ValidateIsolatedPath(auth.AuthHome, home, protected, req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir, req.Dirs.StepArtifactDir); err != nil {
			return executionFailure(executor.FailureEnvError, "authentication home overlaps executor directories")
		}
	}
	if auth.AuthSource != "" {
		if err := isolation.ValidateIsolatedPath(auth.AuthSource, home, nil, req.Dirs.StepArtifactDir, req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir); err != nil {
			return executionFailure(executor.FailureEnvError, "authentication source overlaps executor directories")
		}
	}
	if req.Dirs.SessionDataDir == "" {
		return executionFailure(executor.FailureEnvError, "plugin execution requires a private session data directory")
	}
	if req.StepID == "" {
		return executionFailure(executor.FailureEnvError, "plugin execution requires a step ID")
	}
	return nil
}

func (e *pluginExecutor) launchEnv(explicit map[string]string, mcpNames []string, enableMCP bool) (map[string]string, error) {
	authEnv := e.opts.Auth.EnvVar
	reserved := append(slices.Clone(e.record.Manifest.EnvironmentContract.ConfigRedirectEnvVars), authEnv)
	env := make(map[string]string, len(explicit)+len(mcpNames)+1)
	for name, value := range explicit {
		if isolation.ValidateEnvVar(name, reserved...) != nil || strings.ContainsRune(value, '\x00') {
			return nil, errors.New("invalid or reserved plugin launch environment variable")
		}
		env[name] = value
	}
	for _, name := range mcpNames {
		if err := isolation.ValidateEnvVar(name, reserved...); err != nil {
			return nil, err
		}
		if value, ok := os.LookupEnv(name); enableMCP && ok {
			if _, exists := env[name]; !exists {
				env[name] = value
			}
		}
	}
	if authEnv != "" {
		value, ok := os.LookupEnv(authEnv)
		if !ok || value == "" {
			return nil, errors.New("selected authentication environment variable is unset")
		}
		env[authEnv] = value
	}
	return env, nil
}

const maxConfigEntries = 4096

func verifiedExecutionConfig(req executor.ExecuteRequest) (isolation.Snapshot, []string, error) {
	r := req.Resources
	if req.Dirs.InstanceConfigDir == "" {
		if r.InstructionsFile != "" || r.InstructionsDigest != "" || r.RulesDir != "" || len(r.RuleDigests) > 0 ||
			r.SkillsDir != "" || len(r.SkillDigests) > 0 || r.MCPFile != "" || r.MCPDigest != "" || r.MCPEnabled || len(r.MCPServerNames) > 0 {
			return isolation.Snapshot{}, nil, errors.New("managed resources require a configuration directory")
		}
		return isolation.Snapshot{}, nil, nil
	}
	path := req.Dirs.InstanceConfigDir
	root, err := openDir(nil, path, true)
	if err != nil {
		return isolation.Snapshot{}, nil, err
	}
	defer root.Close()
	before, err := isolation.SnapshotPaths([]string{path}, nil, maxConfigEntries)
	if err != nil {
		return isolation.Snapshot{}, nil, err
	}
	if err := validateConfigEntries(root, r); err != nil {
		return isolation.Snapshot{}, nil, err
	}
	instructions, err := readConfigFile(root, "instructions.md", r.InstructionsFile, r.InstructionsDigest, 256<<10)
	if err != nil {
		return isolation.Snapshot{}, nil, err
	}
	if instructions != nil && string(instructions) != req.SystemInstruction {
		return isolation.Snapshot{}, nil, errors.New("system instruction differs from its verified snapshot")
	}
	for _, tree := range []struct {
		name, path string
		digests    map[string]string
	}{{"rules", r.RulesDir, r.RuleDigests}, {"skills", r.SkillsDir, r.SkillDigests}} {
		if err := verifyResourceTree(root, tree.name, tree.path, tree.digests); err != nil {
			return isolation.Snapshot{}, nil, err
		}
	}
	mcp, err := readConfigFile(root, "mcp.json", r.MCPFile, r.MCPDigest, 1<<20)
	if err != nil {
		return isolation.Snapshot{}, nil, err
	}
	names, err := managedMCPEnv(mcp, r)
	if err != nil {
		return isolation.Snapshot{}, nil, err
	}
	current, err := isolation.SnapshotPaths([]string{path}, nil, maxConfigEntries)
	if err != nil || len(isolation.DiffSnapshots(before, current).Unexpected) != 0 {
		return isolation.Snapshot{}, nil, errors.New("executor configuration changed while verifying resources")
	}
	return current, names, nil
}

func validateConfigEntries(root *os.Root, r executor.ManagedResources) error {
	allowed := map[string]bool{
		"assembly.json":   true,
		"instructions.md": r.InstructionsFile != "",
		"rules":           r.RulesDir != "",
		"skills":          r.SkillsDir != "",
		"mcp.json":        r.MCPFile != "",
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(len(allowed) + 1)
	if err != nil && err != io.EOF {
		return err
	}
	for _, entry := range entries {
		if !allowed[entry.Name()] {
			return errors.New("unexpected entry in the immutable executor configuration")
		}
		if entry.Name() == "assembly.json" {
			file, err := openRegular(root, entry.Name(), privateFile)
			if err != nil {
				return err
			}
			file.Close()
		}
	}
	return nil
}

func readConfigFile(root *os.Root, name, path, digest string, limit int64) ([]byte, error) {
	if path == "" && digest == "" {
		return nil, nil
	}
	if filepath.Clean(path) != filepath.Join(root.Name(), name) || !validSHA256(digest) {
		return nil, fmt.Errorf("invalid %s path or digest", name)
	}
	file, err := openRegular(root, name, privateFile)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("could not read bounded %s snapshot", name)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return nil, fmt.Errorf("%s snapshot digest mismatch", name)
	}
	return data, nil
}

func verifyResourceTree(parent *os.Root, name, path string, digests map[string]string) error {
	if path == "" && len(digests) == 0 {
		return nil
	}
	if filepath.Clean(path) != filepath.Join(parent.Name(), name) {
		return fmt.Errorf("invalid %s snapshot directory", name)
	}
	root, err := openDir(parent, name, true)
	if err != nil {
		return err
	}
	defer root.Close()
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		digest, ok := digests[path]
		if !ok || !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected file in %s snapshot", name)
		}
		count++
		_, err = readConfigFile(root, path, filepath.Join(root.Name(), path), digest, 8<<20)
		return err
	})
	if err == nil && count != len(digests) {
		return fmt.Errorf("missing file from %s snapshot", name)
	}
	return err
}

func managedMCPEnv(data []byte, resources executor.ManagedResources) ([]string, error) {
	if data == nil {
		if resources.MCPEnabled || len(resources.MCPServerNames) > 0 {
			return nil, errors.New("managed MCP requires a verified mcp.json")
		}
		return nil, nil
	}
	// Read the shared declaration format without importing Instance storage.
	var config struct {
		SchemaVersion int `json:"schema_version"`
		Servers       map[string]struct {
			Transport string   `json:"transport"`
			Command   string   `json:"command"`
			Args      []string `json:"args"`
			URL       string   `json:"url"`
			EnvVars   []string `json:"env_vars"`
		} `json:"servers"`
	}
	if registry.DecodeConfig(data, &config) != nil || config.SchemaVersion != 1 || config.Servers == nil {
		return nil, errors.New("invalid mcp.json declaration")
	}
	names := slices.Sorted(maps.Keys(config.Servers))
	declaredNames := slices.Clone(resources.MCPServerNames)
	slices.Sort(declaredNames)
	if !slices.Equal(names, declaredNames) {
		return nil, errors.New("MCP server names differ from the verified snapshot")
	}
	var env []string
	for _, name := range names {
		server := config.Servers[name]
		if !registry.ValidName(name) || (server.Transport != "stdio" && server.Transport != "http") {
			return nil, errors.New("invalid MCP server in the snapshot")
		}
		env = append(env, server.EnvVars...)
	}
	slices.Sort(env)
	return slices.Compact(env), nil
}

func executeParams(e *pluginExecutor, req executor.ExecuteRequest, env map[string]string) cepp.ExecuteRunParams {
	session := cepp.SessionRef{
		Executor: req.Session.Executor, SessionID: req.Session.SessionID, EnvID: req.Session.EnvID, Action: cepp.SessionAction(req.Session.Action),
		RecoveryKind: req.Session.RecoveryKind, RecoveryKey: req.Session.RecoveryKey,
	}
	if session.Action == "" {
		session.Action = cepp.SessionNew
	}
	schema := req.OutputSchema
	if !e.Capabilities().OutputSchema || jsontext.Value(schema).Kind() == 0 {
		schema = nil
	}
	return cepp.ExecuteRunParams{
		HostSandbox: e.record.Manifest.EffectiveSandboxOwner() == cepp.SandboxHost,
		Config:      e.config, InstanceName: e.opts.InstanceName, Auth: cepp.AuthSelector(e.opts.Auth),
		StepID: req.StepID, Workspace: req.Workspace, Prompt: req.Prompt, Dirs: cepp.ExecutionDirs(req.Dirs),
		Policy: wirePolicy(req.Policy), Session: session, Resources: cepp.ManagedResources(req.Resources), SystemInstruction: req.SystemInstruction,
		OutputSchema: schema, RequireOutputSchema: req.RequireOutputSchema, LaunchEnv: env,
	}
}

type pipe struct{ read, write *os.File }

type executionOutput struct {
	reply          cepp.ExecuteRunResult
	progress, logs int64
	err            error
}

var errNoRunReply = errors.New("plugin output ended without an execution result")

func readExecution(stdout io.Reader, started time.Time, idle time.Duration, streaming bool, lastProgress *atomic.Int64, emit func(executor.Event)) (out executionOutput) {
	reader := cepp.NewReader(stdout)
	replied := false
	for {
		message, err := reader.Read(cepp.MethodExecuteRun)
		if errors.Is(err, io.EOF) {
			if !replied {
				out.err = errNoRunReply
			}
			return out
		}
		if err != nil {
			out.err = err
			return out
		}
		if replied {
			out.err = errors.New("unexpected data after plugin execution result")
			return out
		}
		switch {
		case message.Method == cepp.MethodExecuteEvent && streaming:
			var event cepp.ExecuteEventParams
			if cepp.DecodeObject(message.Params, &event) != nil || !event.Kind.Valid() || event.Timestamp.IsZero() {
				out.err = errors.New("invalid plugin execution event")
				return out
			}
			effective := event.EffectiveProgress && event.Kind.ProgressEligible()
			if effective {
				out.progress++
				arrival := time.Since(started)
				if idle == 0 || arrival-time.Duration(lastProgress.Load()) < idle {
					lastProgress.Store(int64(arrival))
				}
			} else if event.Kind == cepp.EventLog {
				out.logs++
			}
			emit(executor.Event{Timestamp: event.Timestamp.Time, Kind: executor.EventKind(event.Kind),
				EffectiveProgress: effective, Message: event.Message, RawType: event.RawType})
		case message.Method != "" || message.ID != rpcID || message.Error != nil:
			out.err = errors.New("unexpected plugin execution message")
			return out
		default:
			replied = true
			if err := decodeRunResult(message.Result, &out.reply); err != nil {
				out.err = err
				return out
			}
		}
	}
}

func decodeRunResult(raw json.RawMessage, result *cepp.ExecuteRunResult) error {
	if err := cepp.DecodeObject(raw, result); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := cepp.DecodeObject(raw, &fields); err != nil {
		return err
	}
	if err := cepp.RequireMembers(fields, []string{"ok", "outcome", "failure_kind", "message", "retryable", "reported"}); err != nil {
		return err
	}
	if fields["output"] == nil {
		return errors.New("plugin result omitted output member")
	}
	var report map[string]json.RawMessage
	if err := cepp.DecodeObject(fields["reported"], &report); err != nil {
		return err
	}
	if err := cepp.RequireMembers(report, []string{"stdout_bytes", "stderr_bytes", "stderr_truncated", "artifacts", "security_boundary", "usage"}); err != nil {
		return err
	}
	if report["target_exit_code"] == nil {
		return errors.New("plugin report omitted target_exit_code member")
	}
	return result.ValidateOutcome()
}

func runExecution(ctx context.Context, cmd *exec.Cmd, req executor.ExecuteRequest, frame []byte,
	stdin, stdout, stderr *os.File, started time.Time, emit func(executor.Event), streaming bool, secretPadding int,
	failure *executor.ExecutionError,
) (out executionOutput, tail []byte, waitErr error, outcome *executor.ExecutionError) {
	var lastProgress atomic.Int64
	writeDone := make(chan error, 1)
	outDone := make(chan executionOutput, 1)
	tailDone := make(chan []byte, 1)
	waitDone := make(chan error, 1)
	startedOK := failure == nil
	go func() {
		if !startedOK {
			writeDone <- os.ErrClosed
			return
		}
		_, err := stdin.Write(frame)
		writeDone <- err
	}()
	go func() {
		outDone <- readExecution(stdout, started, req.Policy.IdleTimeout, streaming, &lastProgress, emit)
	}()
	go func() { tailDone <- captureTail(stderr, req.Policy.MaxStderrBytes, secretPadding) }()
	go func() { waitDone <- cmd.Wait() }()

	var idleTimer *time.Timer
	var idleDone <-chan time.Time
	if req.Policy.IdleTimeout > 0 {
		idleTimer = time.NewTimer(req.Policy.IdleTimeout - time.Since(started))
		idleDone = idleTimer.C
		defer idleTimer.Stop()
	}
	writing := writeDone
	sent := false
	idleRemaining := func() time.Duration {
		return req.Policy.IdleTimeout - (time.Since(started) - time.Duration(lastProgress.Load()))
	}
	for waitDone != nil && failure == nil {
		select {
		case <-ctx.Done():
			failure = contextFailure(ctx.Err())
		case <-idleDone:
			if remaining := idleRemaining(); remaining > 0 {
				idleTimer.Reset(remaining)
			} else {
				failure = idleFailure()
			}
		case waitErr = <-waitDone:
			waitDone = nil
			if ctx.Err() != nil {
				failure = contextFailure(ctx.Err())
			} else if idleTimer != nil && idleRemaining() <= 0 {
				failure = idleFailure()
			}
		case out = <-outDone:
			outDone = nil
			if out.err != nil && !errors.Is(out.err, errNoRunReply) {
				failure = protocolError(out.err.Error())
			}
		case writeErr := <-writing:
			writing = nil
			sent = writeErr == nil
			if writeErr != nil {
				failure = executionFailure(executor.FailureExecutionError, "could not send plugin execution request")
			}
		}
		if failure != nil && ctx.Err() != nil {
			failure = contextFailure(ctx.Err())
		}
	}

	if reason := cancelReason(failure); reason != "" && waitDone != nil {
		if tellCancel(stdin, writing, sent, cepp.ExecuteCancelParams{StepID: req.StepID, Reason: reason}) {
			writing = nil
		}
		timer := time.NewTimer(cancelGrace)
		select {
		case waitErr = <-waitDone:
			waitDone = nil
		case <-timer.C:
		}
		timer.Stop()
	}
	stdin.Close()
	if err := executor.TerminateProcessGroup(cmd.Process.Pid); err != nil && failure == nil {
		failure = executionFailure(executor.FailureExecutionError, "could not terminate plugin process group")
	}
	if waitDone != nil {
		waitErr = <-waitDone
	}
	if writing != nil {
		<-writing
	}
	drain := time.AfterFunc(pipeDrainBudget, func() { stdout.Close(); stderr.Close() })
	defer drain.Stop()
	if outDone != nil {
		out = <-outDone
	}
	tail = <-tailDone
	return out, tail, waitErr, failure
}

// tellCancel returns whether it consumed the request writer's result.
func tellCancel(stdin *os.File, writing <-chan error, sent bool, params cepp.ExecuteCancelParams) bool {
	if err := stdin.SetWriteDeadline(time.Now().Add(cancelWriteBudget)); err != nil {
		return false
	}
	if writing != nil {
		timer := time.NewTimer(cancelWriteBudget)
		defer timer.Stop()
		select {
		case err := <-writing:
			// Preserve a notification boundary when a request was partially sent.
			if err == nil {
				writeCancel(stdin, params)
			}
			return true
		case <-timer.C:
			return false
		}
	}
	if sent {
		writeCancel(stdin, params)
	}
	return false
}

func writeCancel(stdin *os.File, params cepp.ExecuteCancelParams) {
	if frame, err := cepp.EncodeNotification(cepp.MethodExecuteCancel, params); err == nil {
		_, _ = stdin.Write(frame)
	}
}

func captureTail(stderr io.Reader, limit, padding int) []byte {
	if limit == 0 {
		limit = defaultStderrTail
	}
	// Extra lookbehind lets the redactor see a whole credential at the cut.
	limit = min(limit, cepp.MaxExecuteFrameBytes) + padding
	var tail []byte
	buffer := make([]byte, 32<<10)
	for {
		n, err := stderr.Read(buffer)
		tail = executor.AppendTail(tail, buffer[:n], limit)
		if err != nil {
			return tail
		}
	}
}

func redactedTail(tail []byte, limit int, redactor executor.Redactor) string {
	if limit == 0 {
		limit = defaultStderrTail
	}
	text := redactor.String(string(tail))
	return text[max(0, len(text)-min(limit, cepp.MaxExecuteFrameBytes)):]
}

func maxSecretLength(secrets []string) int {
	size := 0
	for _, value := range secrets {
		size = max(size, len(value))
	}
	return size
}

func protocolError(message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeInvalidResult, Kind: executor.FailureProtocolError, Message: message}
}

func executionFailure(kind executor.FailureKind, message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeFailed, Kind: kind, Message: message}
}

func contextFailure(err error) *executor.ExecutionError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &executor.ExecutionError{Outcome: executor.OutcomeTimedOut, Kind: executor.FailureTimeout, Message: "plugin execution timed out"}
	}
	return &executor.ExecutionError{Outcome: executor.OutcomeCanceled, Kind: executor.FailureCanceled, Message: "plugin execution canceled"}
}

func idleFailure() *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeIdleTimedOut, Kind: executor.FailureIdleTimeout, Retryable: true,
		Message: "plugin reached the effective-progress idle timeout"}
}

func cancelReason(failure *executor.ExecutionError) cepp.CancelReason {
	if failure != nil {
		switch failure.Kind {
		case executor.FailureTimeout:
			return cepp.CancelTimeout
		case executor.FailureIdleTimeout:
			return cepp.CancelIdleTimeout
		case executor.FailureCanceled:
			return cepp.CancelContext
		}
	}
	return ""
}

func (e *pluginExecutor) resolveDispatchBudget(ctx context.Context) (*dispatchbudget.Guard, error) {
	if e.opts.DispatchBudget != nil {
		return e.opts.DispatchBudget, nil
	}
	if g := dispatchbudget.FromContext(ctx); g != nil {
		return g, nil
	}
	return dispatchbudget.FromEnv()
}
