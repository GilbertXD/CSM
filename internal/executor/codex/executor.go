package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

type Executor struct{ config Config }

var _ executor.Executor = (*Executor)(nil)

func New(config Config) *Executor { return &Executor{config: config} }

func (*Executor) Name() string { return Name }

func (*Executor) Capabilities() executor.Capabilities {
	return executor.Capabilities{
		NativeSandbox: true, NetworkIsolation: true, OutputSchema: true, SessionResume: true, StreamingEvents: true,
		ManagedSkills: true,
	}
}

func (ex *Executor) Preflight(ctx context.Context, req executor.PreflightRequest) error {
	if err := validatePolicy(req.Policy, ex.Capabilities()); err != nil {
		return err
	}
	if _, err := ex.config.writableDirs(req.Workspace); err != nil {
		return err
	}
	_, _, err := ex.resolve(ctx, req.Policy)
	return err
}

func (ex *Executor) resolve(ctx context.Context, policy executor.Policy) (string, runtimeEnv, error) {
	cfg := ex.config
	var env runtimeEnv
	if err := ctx.Err(); err != nil {
		return "", env, contextError(err)
	}
	if err := cfg.validate(); err != nil {
		return "", env, executionError(executor.FailureEnvError, err.Error())
	}
	binary, err := ResolveBinary(cfg.BinaryPath)
	if err != nil {
		return "", env, err
	}
	env = cfg.resolveEnv(policy)
	if err := cfg.checkConnectivity(ctx, env); err != nil {
		if ctx.Err() != nil {
			err = contextError(ctx.Err())
		}
		return "", env, err
	}
	return binary, env, nil
}

func (ex *Executor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	cfg := ex.config
	result := executor.ExecuteResult{Executor: ex.Name(), Observed: executor.ObservedExecution{StepID: req.StepID, ExitCode: -1}}
	redactor := executor.NewRedactor(req.Policy.Env)
	fail := func(err error) (executor.ExecuteResult, error) {
		var typed *executor.ExecutionError
		if !errors.As(err, &typed) {
			typed = executionError(executor.FailureEnvError, err.Error())
		}
		clean := *typed
		clean.Message = redactor.String(clean.Message)
		result.Retryable = clean.Retryable
		result.Outcome, result.FailureKind, result.FailureMessage = clean.Outcome, clean.Kind, clean.Message
		result.Observed.Canceled = clean.Kind == executor.FailureCanceled
		result.Observed.TimedOut = clean.Kind == executor.FailureTimeout
		result.Observed.IdleTimedOut = clean.Kind == executor.FailureIdleTimeout
		return result, &clean
	}
	if req.Resources.MCPEnabled {
		return fail(&executor.ExecutionError{Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
			Message: "Codex MCP runtime execution is not implemented yet"})
	}
	if err := validatePolicy(req.Policy, ex.Capabilities()); err != nil {
		return fail(err)
	}
	if req.Session.Action == executor.SessionActionContinue && !sessionIDPattern.MatchString(req.Session.SessionID) {
		return fail(protocolError(req.Session.Action, "Codex continuation requires a valid session ID"))
	}
	if err := executor.ValidateSessionRequest(ex.Capabilities(), req.Session); err != nil {
		return fail(err)
	}
	if req.Session.Action == "" {
		req.Session.Action = executor.SessionActionNew
	}
	if req.Session.Executor != "" && req.Session.Executor != ex.Name() {
		return fail(&executor.ExecutionError{Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
			Message: "session belongs to another executor"})
	}
	writableDirs, err := cfg.writableDirs(req.Workspace)
	if err != nil {
		return fail(err)
	}
	binary, env, err := ex.resolve(ctx, req.Policy)
	if err != nil {
		return fail(err)
	}
	for _, path := range []*string{&req.Workspace, &req.Dirs.InstanceConfigDir, &req.Dirs.SessionDataDir, &req.Dirs.StepArtifactDir} {
		if *path == "" {
			continue
		}
		*path, err = filepath.Abs(*path)
		if err != nil {
			return fail(err)
		}
	}
	files, childRedactor, err := cfg.prepare(req, &env)
	if err != nil {
		return fail(err)
	}
	initialRedactor := redactor
	redactor = childRedactor
	sanitize := func(value string) string { return initialRedactor.String(redactor.String(value)) }
	result.Observed.Artifacts = executor.Artifacts{Dir: req.Dirs.StepArtifactDir, OutputFile: files.output}
	args := cfg.args(req, files, writableDirs)

	child, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stream := eventStream{
		cancel: cancel, turnDone: make(chan struct{}), transportLimit: cfg.MaxConsecutiveTransportErrors,
		continuing: req.Session.Action == executor.SessionActionContinue,
	}
	if stream.transportLimit == 0 {
		stream.transportLimit = 3
	}
	grace := cfg.PostTurnGrace
	if grace == 0 {
		grace = 5 * time.Second
	}
	graceDone := make(chan struct{})
	go func() {
		defer close(graceDone)
		stopAfterTurn(child, stream.turnDone, files, grace, cancel)
	}()

	callback := req.OnEvent
	if callback != nil {
		req.OnEvent = func(event executor.Event) {
			event.Message, event.RawType = sanitize(event.Message), sanitize(event.RawType)
			callback(event)
		}
	}
	// Policy overrides have already been filtered into base. The shared
	// subprocess runtime receives only this executor's allowlisted environment.
	req.Policy.Env = nil
	base := make([]string, 0, len(env.base))
	for key, value := range env.base {
		base = append(base, key+"="+value)
	}
	slices.Sort(base)
	observed, runErr := executor.RunProcess(child, executor.ProcessRequest{
		ProcessLockPath: filepath.Join(req.Dirs.StepArtifactDir, "exec.lock"),
		ExecuteRequest:  req, Path: binary, Args: args, BaseEnv: base, ClassifyLine: stream.classify, ClassifyStderrLine: stream.classifyStderr,
	})
	cause := context.Cause(child)
	cancel(nil)
	<-graceDone
	observed.Artifacts.Dir, observed.Artifacts.OutputFile = req.Dirs.StepArtifactDir, files.output
	observed.StderrTail = sanitize(observed.StderrTail)
	if observed.DurationMs > 0 || observed.ExitCode >= 0 || observed.StdoutBytes > 0 || observed.StderrBytes > 0 {
		observed.SecurityBoundary = cfg.boundary(req.Workspace)
	}
	observed.Usage = stream.usage
	if sessionIDPattern.MatchString(stream.session) && sanitize(stream.session) == stream.session {
		observed.Session = executor.SessionRef{Executor: ex.Name(), SessionID: stream.session, Action: req.Session.Action}
	}
	result.Observed = observed

	if ctx.Err() != nil {
		return fail(contextError(ctx.Err()))
	}
	if errors.Is(cause, errTransport) {
		message := "Codex stopped after consecutive upstream transport failures. Inspect the proxy, upstream connection, and step logs."
		if stream.structuredTransient != "" {
			return fail(executor.TransientUpstreamError(message))
		}
		return fail(executionError(executor.FailureEnvError, message))
	}
	transportMessage := stream.failure
	if transportMessage == "" && !stream.completed &&
		(observed.ExitCode >= 0 || observed.IdleTimedOut) {
		transportMessage = stream.structuredTransient
	}
	if transportErr := classifyTurnTransportFailure(transportMessage, observed); transportErr != nil {
		return fail(transportErr)
	}
	if observed.IdleTimedOut && stream.failure != "" {
		return fail(executionError(executor.FailureExecutionError, stream.failure))
	}
	graceExit := errors.Is(cause, errPostTurn) && errors.Is(runErr, context.Canceled)
	if runErr != nil && !graceExit {
		var typed *executor.ExecutionError
		if errors.As(runErr, &typed) && typed.Kind == executor.FailureExecutionError {
			if stream.failure != "" {
				return fail(executionError(executor.FailureExecutionError, sanitize(stream.failure)))
			}
			if tail := observed.StderrTail; tail != "" {
				return fail(executionError(executor.FailureExecutionError, sanitize(fmt.Sprintf("%s. Codex stderr tail: %s", runErr, tail))))
			}
		}
		if errors.As(runErr, &typed) && typed.Kind == executor.FailureProtocolError && req.Session.Action == executor.SessionActionContinue {
			return fail(protocolError(req.Session.Action, sanitize(typed.Message)))
		}
		return fail(runErr)
	}
	if stream.failure != "" {
		return fail(executionError(executor.FailureExecutionError, sanitize(stream.failure)))
	}
	if !stream.completed {
		return fail(protocolError(req.Session.Action, "Codex exited without a completed turn event"))
	}
	if stream.sessionMismatch || observed.Session.SessionID == "" ||
		(req.Session.Action == executor.SessionActionContinue && observed.Session.SessionID != req.Session.SessionID) {
		return fail(protocolError(req.Session.Action, "Codex emitted a missing or mismatched thread ID"))
	}
	status, report, err := readResult(files.output)
	if err != nil {
		return fail(protocolError(req.Session.Action, err.Error()))
	}
	// Codex versions that replace the output rather than truncating it may
	// select their own permissions. Keep the observed output file private.
	if err := os.Chmod(files.output, 0o600); err != nil {
		return fail(err)
	}
	report = initialRedactor.Reported(redactor.Reported(report))
	result.Reported = &report
	if status != "completed" {
		outcome := executor.OutcomeFailed
		if status == "blocked" && req.Session.Action != executor.SessionActionContinue {
			outcome = executor.OutcomeBlocked
		}
		return fail(&executor.ExecutionError{Outcome: outcome, Kind: executor.FailureExecutionError, Message: report.Summary})
	}
	result.OK, result.Outcome, result.FailureKind = true, executor.OutcomeCompleted, executor.FailureNone
	result.Observed.Canceled = false
	return result, nil
}

func executionError(kind executor.FailureKind, message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeFailed, Kind: kind, Message: message}
}

func protocolError(action executor.SessionAction, message string) *executor.ExecutionError {
	outcome := executor.OutcomeInvalidResult
	if action == executor.SessionActionContinue {
		outcome = executor.OutcomeFailed
	}
	return &executor.ExecutionError{Outcome: outcome, Kind: executor.FailureProtocolError, Message: message}
}

func contextError(err error) *executor.ExecutionError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &executor.ExecutionError{Outcome: executor.OutcomeTimedOut, Kind: executor.FailureTimeout, Message: "Codex execution deadline exceeded"}
	}
	return &executor.ExecutionError{Outcome: executor.OutcomeCanceled, Kind: executor.FailureCanceled, Message: "Codex execution canceled"}
}
