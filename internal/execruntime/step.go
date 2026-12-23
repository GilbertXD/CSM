// Package execruntime owns a role-independent executor dispatch and receipt.
package execruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// Request carries a single pinned launch. AllocateStep persists the intent under
// the caller's run lock. Validation runs before recording a successful receipt.
type Request struct {
	Executor       executor.Executor
	Workspace      string
	Policy         executor.Policy
	Resources      workflow.ResourceSnapshot
	Session        executor.SessionRef
	Mode           workflow.ExecutionMode
	Prompt         string
	Schema         json.RawMessage
	VerifyBinaries func(context.Context) error
	AllocateStep   func(string, workflow.ExecutionMode, workflow.SessionAction, string) (workflow.StepAllocation, error)
	OnStepUsage    func(string, string, workflow.ExecutionMode, bool, workflow.TokenUsage) error
	Validate       func(*executor.AgentOutput, executor.Redactor) error
}
type Receipt struct {
	Output    executor.AgentOutput
	Observed  *workflow.ObservedSummary
	Simulated bool
}

func (a Request) Execute(ctx context.Context) (output Receipt, buildErr error) {
	// The caller owns the overall Run deadline. Keep an attempt deadline
	// local so a timeout cannot cancel the worktree preservation path.
	parent := ctx
	if a.Policy.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.Policy.Timeout)
		defer cancel()
	}
	redactor := executor.NewRedactor(a.Policy.Env)
	var diagnostics *workflow.FailureDiagnostics
	var retryable bool
	replaySafe := true
	fail := func(code string, err error) (Receipt, error) {
		if ctx.Err() == context.DeadlineExceeded && parent.Err() == nil {
			code = string(executor.FailureTimeout)
			err = &executor.ExecutionError{Kind: executor.FailureTimeout, Outcome: executor.OutcomeTimedOut, Message: "Builder execution deadline exceeded"}
		}
		var executionErr *executor.ExecutionError
		if errors.As(err, &executionErr) && string(executionErr.Kind) == code {
			retryable = retryable || executionErr.Retryable
		}
		category := workflow.ClassifyBuilderFault(code, retryable)
		if diagnostics != nil {
			diagnostics.FaultCategory = category
			diagnostics.Retryable = category == workflow.FaultEnvTransient
		}
		return Receipt{}, &Failure{code: code, message: redactor.String(err.Error()), cause: err, diagnostics: diagnostics, category: category, replaySafe: replaySafe}
	}
	// A panic in an in-process adapter must return through the same receipt
	// path as any other failure. Its value may contain private launch data.
	defer func() {
		if recover() != nil {
			output, buildErr = fail("executor_panic", errors.New("executor panicked during dispatch"))
		}
	}()
	if a.Executor == nil || a.AllocateStep == nil {
		return fail("env_error", errors.New("executor and step allocator are required"))
	}

	caps := a.Executor.Capabilities()
	resources := a.Resources.Clone()
	managed := resources.Managed()
	if err := executor.ValidatePolicy(caps, a.Policy, managed); err != nil {
		return fail(ErrorCode(err, "env_error"), err)
	}
	session := a.Session
	if session.Action == "" {
		session = executor.SessionRef{Executor: a.Executor.Name(), Action: executor.SessionActionNew}
	}
	if session.Executor != a.Executor.Name() {
		return fail("policy_unsupported", errors.New("session belongs to another executor"))
	}
	if err := executor.ValidateSessionRequest(caps, session); err != nil {
		if caps.SessionResume && session.Action == executor.SessionActionContinue && strings.TrimSpace(session.SessionID) == "" {
			return fail("protocol_error", errors.New("no session is available to continue"))
		}
		return fail(ErrorCode(err, "policy_unsupported"), err)
	}
	if session.Action != executor.SessionActionNew {
		if _, valid := workflow.ParseSessionEnvID(session.EnvID); !valid {
			return fail("protocol_error", errors.New("continuation requires a bound session environment"))
		}
	}
	if a.VerifyBinaries != nil {
		if err := a.VerifyBinaries(ctx); err != nil {
			return fail(ErrorCode(err, "executor_version_probe_failed"), err)
		}
	}
	if err := a.Executor.Preflight(ctx, executor.PreflightRequest{Workspace: a.Workspace, Policy: a.Policy}); err != nil {
		return fail(ErrorCode(err, "env_error"), err)
	}
	if err := ctx.Err(); err != nil {
		return fail(ErrorCode(err, "execution_error"), err)
	}
	step, err := a.AllocateStep(a.Executor.Name(), a.Mode, workflow.SessionAction(session.Action), session.EnvID)
	if err != nil {
		code := "env_error"
		if errors.Is(err, os.ErrExist) {
			code = "lock_conflict"
		}
		return fail(ErrorCode(err, code), err)
	}
	dirs := executor.ExecutionDirs{
		InstanceConfigDir: step.InstanceConfigDir, SessionDataDir: step.SessionDataDir, StepArtifactDir: step.StepArtifactDir,
	}
	if session.EnvID != "" && session.EnvID != step.SessionEnvID {
		return fail("env_error", errors.New("step allocation changed the requested session environment"))
	}
	session.EnvID = step.SessionEnvID
	var privatePaths []string
	if dirs.SessionDataDir != "" {
		privatePaths = append(privatePaths, dirs.SessionDataDir)
		if resolved, err := filepath.EvalSymlinks(dirs.SessionDataDir); err == nil && resolved != dirs.SessionDataDir {
			privatePaths = append(privatePaths, resolved)
		}
		redactor = executor.NewRedactorForValues(append(slices.Collect(maps.Values(a.Policy.Env)), privatePaths...))
	}
	diagnostics = &workflow.FailureDiagnostics{StepID: step.StepID, ExitCode: -1, ArtifactDir: step.StepArtifactDir}
	ok := false
	if a.OnStepUsage != nil {
		defer func() {
			if err := a.OnStepUsage(step.StepID, a.Executor.Name(), a.Mode, ok, diagnostics.Usage); err != nil {
				output, buildErr = fail("step_usage_persistence_failed", errors.Join(err, buildErr))
			}
		}()
	}
	if err := validateAllocation(a.Workspace, step, dirs); err != nil {
		return fail(ErrorCode(err, "env_error"), err)
	}
	instruction, err := instance.ReadSnapshotInstruction(step.InstanceConfigDir, resources)
	if err != nil {
		return fail("env_error", err)
	}
	artifactRoot, err := os.Lstat(dirs.StepArtifactDir)
	if err != nil || artifactRoot.Mode() != os.ModeDir|0o700 {
		diagnostics.ArtifactDir = ""
		return fail("env_error", errors.New("step artifact directory must remain a private directory"))
	}

	// Once control leaves the host, malformed output or even an explicit
	// retry hint cannot establish that the operation had no side effects.
	replaySafe = false
	result, err := a.Executor.Execute(ctx, executor.ExecuteRequest{
		StepID: step.StepID, Workspace: a.Workspace, Prompt: a.Prompt,
		Dirs: dirs, Policy: a.Policy, Session: session, Resources: managed, SystemInstruction: instruction,
		OutputSchema: a.Schema, RequireOutputSchema: len(a.Schema) > 0 && caps.OutputSchema,
	})
	observed := result.Observed
	diagnostics.ExitCode = observed.ExitCode
	diagnostics.StderrTail = redactor.String(observed.StderrTail)
	if artifactErr := validateObservedArtifacts(dirs.StepArtifactDir, artifactRoot, observed.Artifacts); artifactErr != nil {
		diagnostics.ArtifactDir = ""
		return fail("protocol_error", artifactErr)
	}
	diagnostics.StdoutLog, diagnostics.StderrLog, diagnostics.OutputFile = observed.Artifacts.StdoutLog, observed.Artifacts.StderrLog, observed.Artifacts.OutputFile
	usage := observed.Usage
	uncached, _ := usage.UncachedInputTokens()
	diagnostics.Usage = workflow.TokenUsage{
		InputTokens: usage.InputTokens, CachedInputTokens: usage.CachedInputTokens, UncachedInputTokens: uncached,
		OutputTokens: usage.OutputTokens, TotalTokens: usage.TotalTokens, ReasoningOutputTokens: usage.ReasoningOutputTokens, Known: usage.Known,
		Detail: convertUsageDetail(observed.UsageDetail, redactor),
	}
	for _, field := range []string{observed.Session.SessionID, observed.Session.RecoveryKind, observed.Session.RecoveryKey} {
		if slices.ContainsFunc(privatePaths, func(path string) bool { return strings.Contains(field, path) }) {
			return fail("protocol_error", errors.New("observed session contains a private runtime path"))
		}
	}
	diagnostics.Session = a.observedSession(observed.Session, step.SessionEnvID)
	if ctx.Err() != nil {
		return fail("execution_error", ctx.Err())
	}
	if err != nil || !result.OK {
		if failure, ok := err.(*executor.ExecutionError); ok && !result.OK && result.Outcome != executor.OutcomeCompleted {
			replaySafe = failure.ReplaySafe
		}
		retryable = result.Retryable
		code := string(result.FailureKind)
		if code == "" || result.FailureKind == executor.FailureNone {
			code = "execution_error"
		}
		if err == nil {
			message := result.FailureMessage
			if message == "" {
				message = "executor returned an unsuccessful result"
			}
			err = errors.New(message)
		}
		return fail(ErrorCode(err, code), err)
	}
	if result.Outcome != executor.OutcomeCompleted || result.FailureKind != executor.FailureNone {
		return fail("protocol_error", errors.New("inconsistent successful executor result"))
	}
	var body executor.AgentOutput
	if a.Validate != nil {
		if err := a.Validate(result.Output, redactor); err != nil {
			return fail(ErrorCode(err, "protocol_error"), err)
		}
	} else {
		if result.Output == nil || len(result.Output.Text)+len(result.Output.Structured) > 4<<20 || !utf8.ValidString(result.Output.Text) || len(result.Output.Structured) == 0 && strings.TrimSpace(result.Output.Text) == "" {
			return fail("protocol_error", errors.New("missing or invalid executor output"))
		}
		if len(result.Output.Structured) > 0 {
			if _, err := executor.ValidateJSONPayload(result.Output.Structured, 4<<20); err != nil {
				return fail("protocol_error", err)
			}
		}
		body = redactor.AgentOutput(*result.Output)
	}
	boundary := workflow.SecurityBoundary(observed.SecurityBoundary)
	boundary.WorkspacePath = a.Workspace
	boundary.SandboxMode = redactor.String(boundary.SandboxMode)
	boundary.ApprovalMode = redactor.String(boundary.ApprovalMode)
	boundary.Notes = slices.Clone(boundary.Notes)
	for index := range boundary.Notes {
		boundary.Notes[index] = redactor.String(boundary.Notes[index])
	}
	summary := &workflow.ObservedSummary{
		StepID: step.StepID, ExitCode: observed.ExitCode, DurationMs: observed.DurationMs,
		EffectiveProgressCount: observed.EffectiveProgressCount, LogEventCount: observed.LogEventCount,
		StdoutBytes: observed.StdoutBytes, StderrBytes: observed.StderrBytes, StderrTruncated: observed.StderrTruncated,
		ArtifactDir: step.StepArtifactDir, StdoutLog: observed.Artifacts.StdoutLog,
		StderrLog: observed.Artifacts.StderrLog, OutputFile: observed.Artifacts.OutputFile,
		SecurityBoundary: boundary,
		Usage:            diagnostics.Usage, Session: diagnostics.Session,
	}

	ok = true
	return Receipt{Observed: summary, Output: body, Simulated: result.Simulated}, nil
}

func (a Request) observedSession(ref executor.SessionRef, envID string) *workflow.SessionRef {
	if ref.SessionID == "" {
		return nil
	}
	return &workflow.SessionRef{
		Executor: a.Executor.Name(), SessionID: ref.SessionID, EnvID: envID, Action: workflow.SessionAction(ref.Action),
		RecoveryKind: ref.RecoveryKind, RecoveryKey: ref.RecoveryKey,
	}
}

func validateAllocation(workspace string, step workflow.StepAllocation, dirs executor.ExecutionDirs) error {
	if step.StepSeq < 1 || step.StepID == "" || dirs.InstanceConfigDir == "" || dirs.SessionDataDir == "" {
		return errors.New("step allocator returned incomplete execution directories or identity")
	}
	if _, valid := workflow.ParseSessionEnvID(step.SessionEnvID); !valid || filepath.Base(dirs.SessionDataDir) != step.SessionEnvID {
		return errors.New("step allocator returned an invalid session environment")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := executor.ValidateExecutionDirsWithProtectedPaths(workspace, dirs, home, nil); err != nil {
		return err
	}
	file, err := isolation.OpenNoFollowRegular(filepath.Join(dirs.StepArtifactDir, "intent.json"))
	if err != nil {
		return fmt.Errorf("inspect pre-launch step intent: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Mode() != 0o600 || info.Size() > 64<<10 {
		return errors.New("pre-launch step intent must be a private 0600 file")
	}
	var intent struct {
		StepID       string `json:"step_id"`
		SessionEnvID string `json:"session_env_id"`
	}
	data, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil || len(data) > 64<<10 || json.Unmarshal(data, &intent) != nil ||
		intent.StepID != step.StepID || intent.SessionEnvID != step.SessionEnvID {
		return errors.New("step intent does not match the allocated session environment")
	}
	return nil
}

func validateObservedArtifacts(dir string, before os.FileInfo, artifacts executor.Artifacts) error {
	if current, err := os.Lstat(dir); err != nil || current.Mode() != before.Mode() || !os.SameFile(before, current) {
		return errors.New("executor changed the allocated step artifact directory")
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return errors.New("could not inspect the step artifact directory")
	}
	if artifacts.Dir != "" {
		if actual, err := filepath.EvalSymlinks(artifacts.Dir); err != nil || actual != resolved {
			return errors.New("executor returned an artifact directory outside the allocated step")
		}
	}
	for _, path := range []string{artifacts.StdoutLog, artifacts.StderrLog, artifacts.OutputFile} {
		if path == "" {
			continue
		}
		actual, err := filepath.EvalSymlinks(path)
		if err != nil {
			return errors.New("could not resolve an executor artifact")
		}
		rel, err := filepath.Rel(resolved, actual)
		if err != nil || rel == "." || !fs.ValidPath(filepath.ToSlash(rel)) {
			return errors.New("executor returned an artifact outside the allocated step")
		}
		file, err := isolation.OpenNoFollowRegular(path)
		if err != nil {
			return errors.New("executor returned an unsafe artifact")
		}
		file.Close()
	}
	return nil
}

type Failure struct {
	code        string
	message     string
	cause       error
	diagnostics *workflow.FailureDiagnostics
	category    workflow.FaultCategory
	replaySafe  bool
}

func (e *Failure) Error() string                                    { return e.message }
func (e *Failure) ErrorCode() string                                { return e.code }
func (e *Failure) FailureDiagnostics() *workflow.FailureDiagnostics { return e.diagnostics }
func (e *Failure) ReplaySafe() bool                                 { return e.replaySafe }
func (e *Failure) FaultCategory() workflow.FaultCategory            { return e.category }
func (e *Failure) Unwrap() error {
	switch e.code {
	case "timed_out", "idle_timeout":
		return context.DeadlineExceeded
	case "canceled":
		return context.Canceled
	default:
		return e.cause
	}
}

func convertUsageDetail(d *executor.UsageDetail, redactor executor.Redactor) *workflow.UsageDetail {
	if d == nil {
		return nil
	}
	cloneBool := func(p *bool) *bool {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	cloneInt := func(p *int64) *int64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	return &workflow.UsageDetail{
		InputIncludesCached:      cloneBool(d.InputIncludesCached),
		InputIncludesCacheWrite:  cloneBool(d.InputIncludesCacheWrite),
		OutputIncludesReasoning:  cloneBool(d.OutputIncludesReasoning),
		CachedInputTokens:        cloneInt(d.CachedInputTokens),
		CacheWriteTokens:         cloneInt(d.CacheWriteTokens),
		ReasoningTokens:          cloneInt(d.ReasoningTokens),
		ProviderRequests:         cloneInt(d.ProviderRequests),
		ProviderRequestScope:     redactor.String(d.ProviderRequestScope),
		Source:                   redactor.String(d.Source),
		Scope:                    redactor.String(d.Scope),
		SessionID:                redactor.String(d.SessionID),
		Provider:                 redactor.String(d.Provider),
		Model:                    redactor.String(d.Model),
		BillingMode:              redactor.String(d.BillingMode),
		ProviderReportedCost:     redactor.String(d.ProviderReportedCost),
		ProviderReportedCurrency: redactor.String(d.ProviderReportedCurrency),
	}
}

func ErrorCode(err error, fallback string) string {
	var coded workflow.CodedError
	switch {
	case errors.As(err, &coded) && coded.ErrorCode() != "":
		return coded.ErrorCode()
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fallback
	}
}

func Reject(code, message string) error { return &Failure{code: code, message: message} }
