package teststub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/isolation"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

type stub struct {
	config     config
	auth       registry.AuthSelector
	nativeHome string
	// Only package tests can emulate a fixture without schema support.
	disableOutputSchema bool
}

var _ executor.Executor = (*stub)(nil)

func (*stub) Name() string { return Name }
func (s *stub) Capabilities() executor.Capabilities {
	caps := capabilities()
	caps.OutputSchema = !s.disableOutputSchema
	return caps
}

func capabilities() executor.Capabilities {
	return executor.Capabilities{
		NativeSandbox: true, NetworkIsolation: true, OutputSchema: true,
		SessionResume: true, StreamingEvents: true, ManagedSkills: true,
		SystemInstruction: true, ManagedRules: true, ManagedMCP: true,
	}
}

func securityDefaults() executor.SecurityBoundary {
	return executor.SecurityBoundary{
		NativeSandboxEnforced: true, SandboxMode: "workspace-write",
		NetworkIsolated: true, ApprovalMode: "never",
	}
}

func validatePolicy(policy executor.Policy, resources ...executor.ManagedResources) error {
	if err := executor.ValidatePolicy(capabilities(), policy, resources...); err != nil {
		return err
	}
	return executor.ValidateSecurityDefaults(securityDefaults(), policy)
}

func validateWorkspace(path string) error {
	if filepath.Clean(path) == string(filepath.Separator) {
		return errors.New("fixture workspace cannot be the filesystem root")
	}
	return executor.ValidateWorkspace(path)
}

func (s *stub) Preflight(ctx context.Context, req executor.PreflightRequest) error {
	if err := validatePolicy(req.Policy); err != nil {
		return err
	}
	if err := validateWorkspace(req.Workspace); err != nil {
		return err
	}
	binary, err := resolveBinary(valueOr(s.config.BinaryPath, ""))
	if err != nil || !*s.config.PreflightEnabled {
		return err
	}
	root, err := os.MkdirTemp("", "csm-stub-preflight-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	env, redactor, err := s.isolatedEnv(executor.ExecuteRequest{Policy: req.Policy}, filepath.Join(root, "home"), filepath.Join(root, "tmp"))
	if err != nil {
		return err
	}
	observed, err := executor.RunProcess(ctx, executor.ProcessRequest{
		Path: binary, Args: []string{"--preflight"}, BaseEnv: env,
		ExecuteRequest: executor.ExecuteRequest{
			Workspace: root,
			Dirs:      executor.ExecutionDirs{StepArtifactDir: filepath.Join(root, "artifacts")},
			Policy:    executor.Policy{Timeout: time.Duration(*s.config.PreflightTimeoutMs) * time.Millisecond},
		},
	})
	if err != nil {
		return fmt.Errorf("fixture preflight: %w", cleanFailure(err, observed.StderrTail, redactor))
	}
	return nil
}

func (s *stub) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	result := executor.ExecuteResult{Executor: Name, Observed: executor.ObservedExecution{StepID: req.StepID, ExitCode: -1}}
	redactor := executor.NewRedactor(req.Policy.Env)
	fail := func(err error) (executor.ExecuteResult, error) {
		failure := cleanFailure(err, result.Observed.StderrTail, redactor)
		result.Outcome, result.FailureKind, result.FailureMessage = failure.Outcome, failure.Kind, failure.Message
		result.Retryable = failure.Retryable
		return result, failure
	}
	caps := s.Capabilities()
	if err := executor.ValidateOutputRequest(caps, req.OutputSchema, req.RequireOutputSchema); err != nil {
		return fail(err)
	}
	if err := executor.ValidateExecutionPolicy(caps, req); err != nil {
		return fail(err)
	}
	if err := validatePolicy(req.Policy); err != nil {
		return fail(err)
	}
	if err := executor.ValidateSessionRequest(caps, req.Session); err != nil {
		return fail(err)
	}
	if req.Session.Action == "" {
		req.Session.Action = executor.SessionActionNew
	}
	if (req.Session.Executor != "" && req.Session.Executor != Name) ||
		(req.Session.Action == executor.SessionActionContinue && !registry.ValidName(req.Session.SessionID)) {
		return fail(&executor.ExecutionError{
			Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
			Message: "fixture continuation requires a valid stub session reference",
		})
	}
	dirs := req.Dirs
	if dirs.InstanceConfigDir == "" || dirs.SessionDataDir == "" {
		return fail(errors.New("fixture requires separate instance configuration and session directories"))
	}
	if err := executor.ValidateExecutionDirsWithProtectedPaths(req.Workspace, dirs, s.nativeHome, stubEnvironmentContract().ProtectedHostPaths); err != nil {
		return fail(err)
	}
	for _, path := range []*string{&dirs.InstanceConfigDir, &dirs.SessionDataDir, &dirs.StepArtifactDir} {
		var err error
		*path, err = filepath.Abs(*path)
		if err != nil {
			return fail(err)
		}
	}
	req.Dirs = dirs
	binary, err := resolveBinary(valueOr(s.config.BinaryPath, ""))
	if err != nil {
		return fail(err)
	}
	if req.Session.Action == executor.SessionActionContinue {
		info, err := os.Lstat(dirs.SessionDataDir)
		if err != nil || info.Mode() != os.ModeDir|0o700 {
			return fail(errors.New("fixture continuation requires the existing private session directory"))
		}
	}
	if err := s.auth.ValidateAgainst(stubAuthContract(), s.nativeHome, stubEnvironmentContract(),
		req.Workspace, dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir); err != nil {
		return fail(err)
	}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
		if err := requirePrivateDir(dir); err != nil {
			return fail(err)
		}
	}
	before, err := isolation.SnapshotPaths([]string{dirs.InstanceConfigDir}, nil, 4096)
	if err != nil {
		return fail(err)
	}
	env, childRedactor, err := s.isolatedEnv(req, filepath.Join(dirs.SessionDataDir, "home"), filepath.Join(dirs.StepArtifactDir, "tmp"))
	if err != nil {
		return fail(err)
	}
	redactor = childRedactor
	output := filepath.Join(dirs.StepArtifactDir, "output.json")
	if err := writePrivateFile(output, nil); err != nil {
		return fail(err)
	}
	args := []string{
		"--output", output, "--sandbox", securityDefaults().SandboxMode,
		"--network-access=false", "--approval", securityDefaults().ApprovalMode,
		"--project-docs=" + strconv.FormatBool(*s.config.AllowProjectDocs),
		"--model", req.Policy.Model, "--effort", req.Policy.Effort,
	}
	schema := bytes.TrimSpace(req.OutputSchema)
	if !caps.OutputSchema {
		schema = nil
	}
	if len(schema) > 0 {
		path := filepath.Join(dirs.StepArtifactDir, "schema.json")
		if err := writePrivateFile(path, req.OutputSchema); err != nil {
			return fail(err)
		}
		args = append(args, "--output-schema", path)
	}
	if req.Session.Action == executor.SessionActionContinue {
		args = append(args, "--session", req.Session.SessionID)
	}
	env = append(env, "STUB_CONFIG_DIR="+dirs.InstanceConfigDir, "STUB_SESSION_DIR="+dirs.SessionDataDir)
	req.Policy.Env = nil // RunProcess receives the already-filtered environment.
	if callback := req.OnEvent; callback != nil {
		req.OnEvent = func(event executor.Event) {
			event.Message, event.RawType = redactor.String(event.Message), redactor.String(event.RawType)
			callback(event)
		}
	}
	var stream eventStream
	result.Observed, err = executor.RunProcess(ctx, executor.ProcessRequest{
		ExecuteRequest: req, Path: binary, Args: args, BaseEnv: env,
		ProcessLockPath: filepath.Join(dirs.StepArtifactDir, "exec.lock"),
		ClassifyLine:    stream.classify,
		ClassifyStderrLine: func(line string) executor.Event {
			return executor.Event{Kind: executor.EventLog, RawType: "stderr", Message: line}
		},
	})
	observed := &result.Observed
	observed.Artifacts.Dir = dirs.StepArtifactDir
	observed.StderrTail = redactor.String(observed.StderrTail)
	observed.SecurityBoundary = securityDefaults()
	observed.SecurityBoundary.WorkspacePath = req.Workspace
	observed.SecurityBoundary.Notes = []string{"Session data can contain credentials and is excluded from artifact exports.",
		"Directory isolation relies on the adapter. OS filesystem restrictions depend on the native sandbox."}
	observed.Usage = stream.usage
	for _, path := range []*string{&observed.Artifacts.StdoutLog, &observed.Artifacts.StderrLog} {
		if err := scrubArtifact(*path, redactor); err != nil {
			*path = ""
			_ = os.Remove(output)
			return fail(errors.New("could not sanitize fixture diagnostic artifact"))
		}
	}
	// Publish only the validated, redacted agent output.
	defer func() {
		if !result.OK {
			_ = os.Remove(output)
		}
	}()
	after, snapshotErr := isolation.SnapshotPaths([]string{dirs.InstanceConfigDir}, nil, 4096)
	if snapshotErr != nil || len(isolation.DiffSnapshots(before, after).Unexpected) != 0 {
		return fail(protocolError("fixture changed the immutable executor configuration"))
	}
	validSession := registry.ValidName(stream.session) && redactor.String(stream.session) == stream.session &&
		!stream.sessionMismatch && (req.Session.Action != executor.SessionActionContinue || stream.session == req.Session.SessionID)
	if validSession {
		observed.Session = executor.SessionRef{Executor: Name, SessionID: stream.session, EnvID: req.Session.EnvID, Action: req.Session.Action}
	}
	if stream.failure != "" && !observed.TimedOut && !observed.Canceled {
		if executor.IsTransientUpstreamDiagnostic(stream.failure) {
			return fail(executor.TransientUpstreamError(stream.failure))
		}
		return fail(&executor.ExecutionError{Outcome: executor.OutcomeFailed, Kind: executor.FailureExecutionError, Message: stream.failure})
	}
	if err != nil {
		return fail(err)
	}
	if !stream.completed || !validSession {
		return fail(protocolError("fixture exited without a completed turn and matching session"))
	}
	agentOutput, err := readResult(output, schema)
	if err != nil {
		return fail(protocolError(err.Error()))
	}
	clean := redactor.AgentOutput(agentOutput)
	if len(agentOutput.Structured) > 0 && !bytes.Equal(agentOutput.Structured, clean.Structured) {
		if err := executor.ValidateStructuredOutput(schema, clean.Structured); err != nil {
			return fail(protocolError("redacted fixture output schema: " + err.Error()))
		}
	}
	result.Output = &clean
	content := []byte(clean.Text)
	if len(clean.Structured) != 0 {
		content = clean.Structured
	}
	if err := os.WriteFile(output, content, 0o600); err != nil {
		result.Output = nil
		return fail(errors.New("could not publish redacted fixture output"))
	}
	observed.Artifacts.OutputFile = output
	result.OK, result.Outcome, result.FailureKind = true, executor.OutcomeCompleted, executor.FailureNone
	return result, nil
}

func cleanFailure(err error, stderr string, redactor executor.Redactor) *executor.ExecutionError {
	var failure *executor.ExecutionError
	if !errors.As(err, &failure) {
		return &executor.ExecutionError{
			Outcome: executor.OutcomeFailed, Kind: executor.FailureEnvError, Message: redactor.String(err.Error()),
		}
	}
	message := failure.Error()
	if failure.Kind == executor.FailureExecutionError && strings.TrimSpace(stderr) != "" {
		message += ". Fixture stderr: " + stderr
	}
	return &executor.ExecutionError{
		Outcome: failure.Outcome, Kind: failure.Kind, Message: redactor.String(message), Retryable: failure.Retryable,
	}
}
