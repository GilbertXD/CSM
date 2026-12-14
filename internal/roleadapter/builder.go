// Package roleadapter adapts role-independent executors to workflow components.
package roleadapter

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
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const maxBuilderOutputBytes = 4 << 20

const builderOutputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "files_changed", "commands_run", "risks_or_notes", "error_type", "error_detail"],
  "properties": {
    "status": {"type": "string", "enum": ["completed", "failed", "blocked"]},
    "summary": {"type": "string"},
    "files_changed": {"type": "array", "items": {"type": "string"}},
    "commands_run": {"type": "array", "items": {"type": "string"}},
    "risks_or_notes": {"type": "array", "items": {"type": "string"}},
    "error_type": {"type": ["string", "null"]},
    "error_detail": {"type": ["string", "null"]}
  }
}`

type builderReport struct {
	Status executor.OutcomeStatus `json:"status"`
	workflow.SelfReportedSummary
}

// StepAllocator reserves private directories and persists an intent before it
// returns successfully. The caller binds it to the currently locked run.
type StepAllocator func(executorName string, mode workflow.ExecutionMode, action workflow.SessionAction, targetEnvID string) (workflow.StepAllocation, error)

type BuilderExecutorAdapter struct {
	Permissions               *permission.Snapshot
	VerifierMode              workflow.RoleMode
	ReviewerMode              workflow.RoleMode
	AllowPlanChallenge        bool
	Executor                  executor.Executor
	Workspace                 string
	Policy                    executor.Policy
	Resources                 workflow.ResourceSnapshot
	Simulated                 bool
	SessionAction             workflow.SessionAction
	ResumeSessionOverride     bool
	VerifyRepairSessionAction workflow.SessionAction
	// VerifyBinaries checks the pinned target CLI and any CEPP plugin identity
	// before starting a step.
	VerifyBinaries func(context.Context) error
	AllocateStep   StepAllocator
	OnStepUsage    func(stepID, executorName string, mode workflow.ExecutionMode, ok bool, usage workflow.TokenUsage) error
}

var _ workflow.Builder = (*BuilderExecutorAdapter)(nil)

// IsSimulated describes the selected executor before the first Builder step.
func (a *BuilderExecutorAdapter) IsSimulated() bool { return a.Simulated }

func (a *BuilderExecutorAdapter) Build(ctx context.Context, in workflow.BuilderInput) (output workflow.BuilderOutput, buildErr error) {
	redactor := executor.NewRedactor(a.Policy.Env)
	var diagnostics *workflow.FailureDiagnostics
	var retryable bool
	fail := func(code string, err error) (workflow.BuilderOutput, error) {
		var executionErr *executor.ExecutionError
		if errors.As(err, &executionErr) && string(executionErr.Kind) == code {
			retryable = retryable || executionErr.Retryable
		}
		category := workflow.ClassifyBuilderFault(code, retryable)
		if diagnostics != nil {
			diagnostics.FaultCategory = category
			diagnostics.Retryable = category == workflow.FaultEnvTransient
		}
		return workflow.BuilderOutput{}, &builderError{code: code, message: redactor.String(err.Error()), cause: err, diagnostics: diagnostics, category: category}
	}
	if a.Executor == nil || a.AllocateStep == nil {
		return fail("env_error", errors.New("builder executor and step allocator are required"))
	}

	caps := a.Executor.Capabilities()
	resources := a.Resources.Clone()
	managed := executor.ManagedResources{
		InstructionsFile: resources.InstructionsFile, InstructionsDigest: resources.InstructionsDigest,
		RulesDir: resources.RulesDir, RuleDigests: resources.RuleDigests,
		SkillsDir: resources.SkillsDir, SkillDigests: resources.SkillDigests,
		MCPEnabled: resources.MCPEnabled, MCPServerNames: resources.MCPServerNames,
		MCPFile: resources.MCPFile, MCPDigest: resources.MCPDigest,
	}
	if err := executor.ValidatePolicy(caps, a.Policy, managed); err != nil {
		return fail(errorCode(err, "env_error"), err)
	}
	session := a.session(in.Session, in.ExecutionMode)
	if in.ForceNewSession {
		session = executor.SessionRef{Executor: a.Executor.Name(), Action: executor.SessionActionNew}
	}
	if session.Executor != a.Executor.Name() {
		return fail("policy_unsupported", errors.New("builder session belongs to another executor"))
	}
	if err := executor.ValidateSessionRequest(caps, session); err != nil {
		if caps.SessionResume && session.Action == executor.SessionActionContinue && strings.TrimSpace(session.SessionID) == "" {
			return fail("protocol_error", errors.New("no Builder session is available to continue"))
		}
		return fail(errorCode(err, "policy_unsupported"), err)
	}
	if session.Action != executor.SessionActionNew {
		if _, valid := workflow.ParseSessionEnvID(session.EnvID); !valid {
			return fail("protocol_error", errors.New("builder continuation requires a bound session environment"))
		}
	}
	if a.VerifyBinaries != nil {
		if err := a.VerifyBinaries(ctx); err != nil {
			return fail(errorCode(err, "executor_version_probe_failed"), err)
		}
	}
	if err := a.Executor.Preflight(ctx, executor.PreflightRequest{Workspace: a.Workspace, Policy: a.Policy}); err != nil {
		return fail(errorCode(err, "env_error"), err)
	}
	if err := ctx.Err(); err != nil {
		return fail(errorCode(err, "execution_error"), err)
	}
	step, err := a.AllocateStep(a.Executor.Name(), in.ExecutionMode, workflow.SessionAction(session.Action), session.EnvID)
	if err != nil {
		code := "env_error"
		if errors.Is(err, os.ErrExist) {
			code = "lock_conflict"
		}
		return fail(errorCode(err, code), err)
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
			if err := a.OnStepUsage(step.StepID, a.Executor.Name(), in.ExecutionMode, ok, diagnostics.Usage); err != nil {
				output, buildErr = fail("step_usage_persistence_failed", errors.Join(err, buildErr))
			}
		}()
	}
	if err := validateAllocation(a.Workspace, step, dirs); err != nil {
		return fail(errorCode(err, "env_error"), err)
	}
	instruction, err := instance.ReadSnapshotInstruction(step.InstanceConfigDir, instance.ResourceSnapshot(resources))
	if err != nil {
		return fail("env_error", err)
	}
	artifactRoot, err := os.Lstat(dirs.StepArtifactDir)
	if err != nil || artifactRoot.Mode() != os.ModeDir|0o700 {
		diagnostics.ArtifactDir = ""
		return fail("env_error", errors.New("step artifact directory must remain a private directory"))
	}

	result, err := a.Executor.Execute(ctx, executor.ExecuteRequest{
		StepID: step.StepID, Workspace: a.Workspace, Prompt: builderPrompt(in) + a.executionContext(),
		Dirs: dirs, Policy: a.Policy, Session: session, Resources: managed, SystemInstruction: instruction,
		OutputSchema: json.RawMessage(builderOutputSchema), RequireOutputSchema: caps.OutputSchema,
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
	if err != nil || !result.OK {
		retryable = result.Retryable
		code := string(result.FailureKind)
		if code == "" || result.FailureKind == executor.FailureNone {
			code = "execution_error"
		}
		if err == nil {
			message := result.FailureMessage
			if message == "" {
				message = "builder executor returned an unsuccessful result"
			}
			err = errors.New(message)
		}
		return fail(errorCode(err, code), err)
	}
	if result.Outcome != executor.OutcomeCompleted || result.FailureKind != executor.FailureNone {
		return fail("protocol_error", errors.New("inconsistent successful builder executor result"))
	}
	report, err := decodeBuilderReport(result.Output, caps.OutputSchema, redactor)
	if err != nil {
		return fail("protocol_error", err)
	}
	challenge := a.AllowPlanChallenge && report.Status == "blocked" && report.ErrorType == "plan_challenge"
	if report.Status != executor.OutcomeCompleted && !challenge {
		return fail("execution_error", fmt.Errorf("Builder reported %s: %s", report.Status, report.Summary))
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

	out := workflow.BuilderOutput{
		PlanVersion: in.Plan.Version, ExecutionMode: in.ExecutionMode, Feedback: in.Feedback,
		Summary: report.Summary, Executor: a.Executor.Name(), Simulated: result.Simulated,
		Reported: &report.SelfReportedSummary, Observed: summary,
	}
	ok = true
	return out.Clone(), nil
}

func decodeBuilderReport(output *executor.AgentOutput, requireSchema bool, redactor executor.Redactor) (builderReport, error) {
	var report builderReport
	if output == nil {
		return report, errors.New("missing Builder output")
	}
	if !requireSchema && len(output.Structured) == 0 {
		if len(output.Text) > maxBuilderOutputBytes {
			return report, fmt.Errorf("Builder text output exceeds %d bytes", maxBuilderOutputBytes)
		}
		if !utf8.ValidString(output.Text) {
			return report, errors.New("Builder text output must be valid UTF-8")
		}
		if strings.TrimSpace(output.Text) == "" {
			return report, errors.New("Builder text output is empty")
		}
		report.Status = executor.OutcomeCompleted
		report.SelfReportedSummary = workflow.SelfReportedSummary{Unverified: true, Summary: redactor.String(output.Text)}
		return report, nil
	}
	if len(output.Structured) == 0 {
		return report, errors.New("missing Builder structured output")
	}

	payload, err := executor.ValidateJSONPayload(output.Structured, maxBuilderOutputBytes)
	if err != nil {
		return report, fmt.Errorf("Builder output JSON format: %w", err)
	}
	if err := executor.ValidateStructuredOutput(json.RawMessage(builderOutputSchema), payload); err != nil {
		return report, fmt.Errorf("Builder output schema: %w", err)
	}
	if err := json.Unmarshal(payload, &report); err != nil {
		return report, fmt.Errorf("decode Builder report: %w", err)
	}
	if strings.TrimSpace(report.Summary) == "" {
		return report, errors.New("Builder report requires a non-empty summary")
	}
	switch report.Status {
	case executor.OutcomeCompleted, executor.OutcomeFailed, executor.OutcomeBlocked:
	default:
		return report, errors.New("Builder report has an invalid status")
	}

	report.Unverified = true
	report.Summary = redactor.String(report.Summary)
	report.ErrorType = redactor.String(report.ErrorType)
	report.ErrorDetail = redactor.String(report.ErrorDetail)
	for _, values := range [][]string{report.FilesChanged, report.CommandsRun, report.RisksOrNotes} {
		for i, value := range values {
			values[i] = redactor.String(value)
		}
	}
	return report, nil
}

func (a *BuilderExecutorAdapter) observedSession(ref executor.SessionRef, envID string) *workflow.SessionRef {
	if ref.SessionID == "" {
		return nil
	}
	return &workflow.SessionRef{
		Executor: a.Executor.Name(), SessionID: ref.SessionID, EnvID: envID, Action: workflow.SessionAction(ref.Action),
		RecoveryKind: ref.RecoveryKind, RecoveryKey: ref.RecoveryKey,
	}
}

func (a *BuilderExecutorAdapter) session(previous workflow.SessionRef, mode workflow.ExecutionMode) executor.SessionRef {
	action := a.SessionAction
	switch mode {
	case workflow.ExecutionModeVerifyRework:
		action = a.VerifyRepairSessionAction
	case workflow.ExecutionModeReviewRework:
		if !a.ResumeSessionOverride {
			action = workflow.SessionActionNew
		}
	}
	if action == "" || action == workflow.SessionActionNew {
		return executor.SessionRef{Executor: a.Executor.Name(), Action: executor.SessionActionNew}
	}
	name := previous.Executor
	if name == "" {
		name = a.Executor.Name()
	}
	return executor.SessionRef{
		Executor: name, SessionID: previous.SessionID, EnvID: previous.EnvID, Action: executor.SessionAction(action),
		RecoveryKind: previous.RecoveryKind, RecoveryKey: previous.RecoveryKey,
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

func builderPrompt(in workflow.BuilderInput) string {
	var purpose string
	switch in.ExecutionMode {
	case workflow.ExecutionModeVerifyRework:
		purpose = "Revise the implementation using the verifier feedback."
	case workflow.ExecutionModeReviewRework:
		purpose = "Revise the implementation using the reviewer feedback."
	case workflow.ExecutionModeReplan:
		purpose = "Implement the revised plan and address the feedback."
	default:
		purpose = "Implement the approved plan."
	}
	plan, _ := json.MarshalIndent(in.Plan, "", "  ")
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "%s\n\nTask ID: %s\nRequirement: %s\nExecution mode: %s\n\nPlan:\n%s\n", purpose, in.TaskID, in.Requirement, in.ExecutionMode, plan)
	if in.Feedback != "" {
		fmt.Fprintf(&prompt, "\nFeedback:\n%s\n", in.Feedback)
	}
	if in.RetryHint != "" {
		fmt.Fprintf(&prompt, "\n%s\n", in.RetryHint)
	}
	prompt.WriteString("\nReport the outcome, changed files, commands run, and any risks or blockers.")
	return prompt.String()
}

type builderError struct {
	code        string
	message     string
	cause       error
	diagnostics *workflow.FailureDiagnostics
	category    workflow.FaultCategory
}

func (e *builderError) Error() string                                    { return e.message }
func (e *builderError) ErrorCode() string                                { return e.code }
func (e *builderError) FailureDiagnostics() *workflow.FailureDiagnostics { return e.diagnostics }
func (e *builderError) FaultCategory() workflow.FaultCategory            { return e.category }
func (e *builderError) Unwrap() error {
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

func errorCode(err error, fallback string) string {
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

// Rebuilt from the pinned policy and this attempt's actual checkout, including
// continued sessions. Never include auth selectors, proxy URLs or MCP argv.
func (a *BuilderExecutorAdapter) executionContext() string {
	if a.Permissions == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nCSM execution environment\nWorkspace %q. Sandbox %q, approval %q. Follow task ownership and effective permissions. Leave temporary files and build caches out of the deliverables.\n", a.Workspace, a.Policy.SandboxMode, a.Policy.ApprovalMode)
	if a.Permissions.Denied("local_listen") {
		b.WriteString("Do not start a preview server or bind a port. Leave HTTP and browser validation to the host.\n")
	}
	if (*a.Permissions)["internet"].Basis == "direct_denied_proxy_shared" {
		b.WriteString("Direct network blocked. Shared model proxy ports are not permission to use a proxy for tools.\n")
	}
	b.WriteString("Permission / guarantee (default means no explicit grant; Unsupported means no trusted control, not tool availability):\n")
	for _, k := range slices.Sorted(maps.Keys(*a.Permissions)) {
		d := (*a.Permissions)[k]
		allowed := "default"
		if d.Allow != nil {
			if *d.Allow {
				allowed = "allow"
			} else {
				allowed = "deny"
			}
		}
		fmt.Fprintf(&b, "%s=%s", k, allowed)
		if len(d.Scope) > 0 {
			fmt.Fprintf(&b, " %q", d.Scope)
		}
		fmt.Fprintf(&b, " [%s", d.Enforcement)
		if d.Basis != "no_trusted_control" {
			fmt.Fprintf(&b, " %s", d.Basis)
		}
		b.WriteString("]\n")
	}
	var skills []string
	for path := range a.Resources.SkillDigests {
		if name, ok := strings.CutSuffix(path, "/SKILL.md"); ok && !strings.Contains(name, "/") {
			skills = append(skills, name)
		}
	}
	slices.Sort(skills)
	var servers []string
	if a.Resources.MCPEnabled {
		servers = a.Resources.MCPServerNames
	}
	fmt.Fprintf(&b, "Managed skills %q, MCP grants %q, rules %q, system instructions supplied=%t. Native tools depend on the adapter. Model transport and required authentication do not authorize tool networking or credential access.\n", skills, servers, slices.Sorted(maps.Keys(a.Resources.RuleDigests)), a.Resources.InstructionsDigest != "")
	fmt.Fprintf(&b, "Builder: implement and report permitted checks. Verifier (%s) and Reviewer (%s): only command checks and external review count as independent evidence. Host handles remaining acceptance including restricted browser or service checks. Do not retry or bypass denied operations. Report blocked operation, required scope and remaining validation to the host.", a.VerifierMode, a.ReviewerMode)
	return b.String()
}
