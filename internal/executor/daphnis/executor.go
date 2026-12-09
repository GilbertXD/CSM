package daphnis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
)

type Executor struct{ config Config }

var _ executor.Executor = (*Executor)(nil)

func New(config Config) *Executor { return &Executor{config: config} }

func (*Executor) Name() string { return Name }

func (*Executor) Capabilities() executor.Capabilities {
	return executor.Capabilities{
		SessionResume:           true,
		InterruptedTurnRecovery: true,
		StreamingEvents:         true,
		PausedLimit:             true,
		ManagedSkills:           true,
		ManagedMCP:              true,
	}
}

func (ex *Executor) Preflight(ctx context.Context, req executor.PreflightRequest) error {
	if err := validatePolicy(req.Policy, ex.Capabilities()); err != nil {
		return err
	}
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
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
	if err := cfg.checkConnectivity(ctx, env, policy); err != nil {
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

	if err := cfg.validatePolicy(req.Policy, ex.Capabilities(), req.Resources); err != nil {
		return fail(err)
	}
	if err := executor.ValidateSessionRequest(ex.Capabilities(), req.Session); err != nil {
		return fail(err)
	}
	if (req.Session.Action == executor.SessionActionContinue || req.Session.Action == executor.SessionActionRecoverTurn) &&
		!sessionIDPattern.MatchString(req.Session.SessionID) {
		return fail(protocolError(req.Session.Action, "Daphnis session continuation requires a valid session ID"))
	}
	if req.Session.Action == executor.SessionActionRecoverTurn {
		if err := validateRecoveryRef(req.Session); err != nil {
			return fail(protocolError(req.Session.Action, err.Error()))
		}
	}
	if req.Session.Action == "" {
		req.Session.Action = executor.SessionActionNew
	}
	if req.Session.Executor != "" && req.Session.Executor != ex.Name() {
		return fail(&executor.ExecutionError{
			Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
			Message: "session belongs to another executor",
		})
	}
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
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

	provider, model := resolveProviderAndModel(cfg, env, req.Policy)
	args := cfg.args(req, files, provider, model)

	// Daphnis recovery actions (--continue/--retry) reject any prompt on stdin.
	if req.Session.Action == executor.SessionActionRecoverTurn {
		req.Prompt = ""
	}

	stream := eventStream{}
	callback := req.OnEvent
	if callback != nil {
		req.OnEvent = func(event executor.Event) {
			event.Message, event.RawType = sanitize(event.Message), sanitize(event.RawType)
			callback(event)
		}
	}

	// Policy overrides have already been filtered into base.
	req.Policy.Env = nil
	observed, runErr := executor.RunProcess(ctx, executor.ProcessRequest{
		ProcessLockPath:    filepath.Join(req.Dirs.StepArtifactDir, "exec.lock"),
		ExecuteRequest:     req,
		Path:               binary,
		Args:               args,
		BaseEnv:            env.sortedBase(),
		ClassifyLine:       stream.classify,
		ClassifyStderrLine: stream.classifyStderr,
	})
	observed.Artifacts.Dir = req.Dirs.StepArtifactDir
	observed.StderrTail = sanitize(observed.StderrTail)
	if observed.DurationMs > 0 || observed.ExitCode >= 0 || observed.StdoutBytes > 0 || observed.StderrBytes > 0 {
		observed.SecurityBoundary = cfg.boundary(req)
	}
	observed.Usage = stream.usage
	if sessionIDPattern.MatchString(stream.session) && sanitize(stream.session) == stream.session {
		observed.Session = executor.SessionRef{
			Executor:  ex.Name(),
			SessionID: stream.session,
			Action:    req.Session.Action,
		}
	}
	if stream.result != nil && stream.result.Recovery != nil {
		observed.Session.RecoveryKind = sanitize(stream.result.Recovery.Kind)
		observed.Session.RecoveryKey = sanitize(stream.result.Recovery.Key)
	}
	if info, statErr := os.Lstat(files.output); statErr == nil && singleLinkRegular(info) {
		if chmodErr := os.Chmod(files.output, 0o600); chmodErr != nil {
			result.Observed = observed
			return fail(chmodErr)
		}
		observed.Artifacts.OutputFile = files.output
	}
	result.Observed = observed

	if ctx.Err() != nil {
		return fail(contextError(ctx.Err()))
	}
	if stream.protocolError != "" {
		return fail(protocolError(req.Session.Action, stream.protocolError))
	}
	if stream.result != nil && stream.result.Status == "PAUSED_LIMIT" {
		summary := sanitize(firstNonEmpty(stream.result.Notice, stream.result.OutputText, stream.result.Error, "Daphnis paused after reaching a usage limit"))
		report := initialRedactor.Reported(redactor.Reported(executor.ReportedOutcome{
			Summary:     summary,
			ErrorType:   "paused_limit",
			ErrorDetail: summary,
		}))
		result.Reported = &report
		return fail(&executor.ExecutionError{
			Outcome: executor.OutcomePausedLimit,
			Kind:    executor.FailurePausedLimit,
			Message: summary,
		})
	}
	if transportErr := classifyTransportFailure(stream.result, observed); transportErr != nil {
		return fail(transportErr)
	}
	if observed.IdleTimedOut && stream.result != nil && stream.result.Status != "COMPLETED" && stream.result.Error != "" {
		return fail(executionError(executor.FailureExecutionError, stream.result.Error))
	}
	if runErr != nil {
		var typed *executor.ExecutionError
		if errors.As(runErr, &typed) && typed.Kind == executor.FailureExecutionError {
			if stream.result != nil && stream.result.Error != "" {
				kind := executor.FailureExecutionError
				if observed.ExitCode == 4 {
					kind = executor.FailureLockConflict
				}
				return fail(executionError(kind, sanitize(stream.result.Error)))
			}
			if tail := observed.StderrTail; tail != "" {
				return fail(executionError(executor.FailureExecutionError, sanitize(fmt.Sprintf("%s. Daphnis stderr tail: %s", runErr, tail))))
			}
		}
		if errors.As(runErr, &typed) && typed.Kind == executor.FailureProtocolError && req.Session.Action == executor.SessionActionContinue {
			return fail(protocolError(req.Session.Action, sanitize(typed.Message)))
		}
		return fail(runErr)
	}
	if stream.result == nil {
		return fail(protocolError(req.Session.Action, "Daphnis exited without a cli.result event"))
	}
	if stream.result.Status != "COMPLETED" || stream.result.ExitCode != 0 {
		msg := firstNonEmpty(stream.result.Error, stream.result.Notice, "Daphnis did not report a completed turn")
		return fail(executionError(executor.FailureExecutionError, sanitize(msg)))
	}
	if stream.sessionMismatch || observed.Session.SessionID == "" ||
		((req.Session.Action == executor.SessionActionContinue || req.Session.Action == executor.SessionActionRecoverTurn) &&
			observed.Session.SessionID != req.Session.SessionID) {
		return fail(protocolError(req.Session.Action, "Daphnis emitted a missing or mismatched session ID"))
	}
	summary := strings.TrimSpace(stream.result.OutputText)
	if summary == "" {
		return fail(protocolError(req.Session.Action, "Daphnis completed without assistant output text"))
	}
	report := initialRedactor.Reported(redactor.Reported(executor.ReportedOutcome{
		Summary: stream.result.OutputText,
	}))
	result.Reported = &report
	result.OK = true
	result.Outcome = executor.OutcomeCompleted
	result.FailureKind = executor.FailureNone
	result.Observed.Canceled = false
	return result, nil
}

func validateRecoveryRef(session executor.SessionRef) error {
	if session.RecoveryKind != "" && session.RecoveryKind != "INTERRUPTED_TURN" && session.RecoveryKind != "FAILED_USER" {
		return errors.New("Daphnis turn recovery received an unsupported recovery kind")
	}
	key := session.RecoveryKey
	if key == "" || len(key) > 256 || strings.HasPrefix(key, "-") || strings.ContainsAny(key, "\x00\r\n\t ") {
		return errors.New("Daphnis turn recovery requires a valid recovery key")
	}
	return nil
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
		return &executor.ExecutionError{Outcome: executor.OutcomeTimedOut, Kind: executor.FailureTimeout, Message: "Daphnis execution deadline exceeded"}
	}
	return &executor.ExecutionError{Outcome: executor.OutcomeCanceled, Kind: executor.FailureCanceled, Message: "Daphnis execution canceled"}
}
