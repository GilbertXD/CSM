// Package roleadapter adapts role-independent executors to workflow components.
package roleadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/execruntime"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/workflow"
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
	RoleVersion               int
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
	if a.Executor == nil {
		return output, execruntime.Reject("env_error", "missing executor")
	}
	session := a.session(in.Session, in.ExecutionMode)
	if in.ForceNewSession {
		session = executor.SessionRef{Executor: a.Executor.Name(), Action: executor.SessionActionNew}
	}
	var report builderReport
	step := a.Step(in.ExecutionMode, session, builderPrompt(in, a.RoleVersion)+a.executionContext())
	step.Schema = json.RawMessage(builderOutputSchema)
	step.Validate = func(out *executor.AgentOutput, redactor executor.Redactor) error {
		var err error
		report, err = decodeBuilderReport(out, a.Executor.Capabilities().OutputSchema, redactor)
		if err != nil {
			return err
		}
		challenge := a.AllowPlanChallenge && report.Status == "blocked" && report.ErrorType == "plan_challenge"
		if report.Status != executor.OutcomeCompleted && !challenge {
			return execruntime.Reject("execution_error", fmt.Sprintf("Builder reported %s: %s", report.Status, report.Summary))
		}
		return nil
	}
	result, err := step.Execute(ctx)
	if err != nil {
		return output, err
	}
	out := workflow.BuilderOutput{
		PlanVersion: in.Plan.Version, ExecutionMode: in.ExecutionMode, Feedback: in.Feedback,
		Summary: report.Summary, Executor: a.Executor.Name(), Simulated: result.Simulated,
		Reported: &report.SelfReportedSummary, Observed: result.Observed,
	}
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

func builderPrompt(in workflow.BuilderInput, version int) string {
	if version == 0 {
		version = workflow.RoleVersion
	}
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
	fmt.Fprintf(&prompt, "Role Contract · Builder v%d\n%s\n\nTask Contract\n", version, workflow.RoleContracts(version)["builder"])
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

func (a *BuilderExecutorAdapter) Step(mode workflow.ExecutionMode, session executor.SessionRef, prompt string) execruntime.Request {
	return execruntime.Request{Executor: a.Executor, Workspace: a.Workspace, Policy: a.Policy, Resources: a.Resources, Session: session, Mode: mode, Prompt: prompt, VerifyBinaries: a.VerifyBinaries, AllocateStep: a.AllocateStep, OnStepUsage: a.OnStepUsage}
}

func errorCode(err error, fallback string) string { return execruntime.ErrorCode(err, fallback) }

// Rebuilt from the pinned policy and this attempt's actual checkout, including
// continued sessions. Never include auth selectors, proxy URLs or MCP argv.
func (a *BuilderExecutorAdapter) executionContext() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nExecution Context\nWorkspace %q. Model %q, effort %q. Tool network enabled=%t. Leave temporary files and caches out of deliverables.\n", a.Workspace, a.Policy.Model, a.Policy.Effort, a.Policy.NetworkAccess)
	if a.Permissions != nil {
		d := (*a.Permissions)["outside_write"]
		if d.Enforcement == "Enforced" && a.Permissions.Denied("outside_write") {
			b.WriteString("Writes confined to the workspace and private runtime directories.\n")
		} else {
			b.WriteString("Workspace write isolation is not guaranteed. Stay inside the assigned workspace.\n")
		}
		for _, k := range slices.Sorted(maps.Keys(*a.Permissions)) {
			d := (*a.Permissions)[k]
			if d.Allow != nil && !*d.Allow && (d.Source == "task" || d.Source == "instance" || d.Source == "global") {
				fmt.Fprintf(&b, "%s=deny\n", k)
			}
		}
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
	fmt.Fprintf(&b, "Managed skills %q, MCP grants %q, rules %q, system instructions supplied=%t. Use these resources as needed.\n", skills, servers, slices.Sorted(maps.Keys(a.Resources.RuleDigests)), a.Resources.InstructionsDigest != "")
	fmt.Fprintf(&b, "Builder: implement and report permitted checks. Verifier (%s) and Reviewer (%s): only command checks and external review count as independent evidence. Host handles remaining acceptance including restricted browser or service checks. Do not retry or bypass denied operations. Report blocked operation, required scope and remaining validation to the host.", a.VerifierMode, a.ReviewerMode)
	return b.String()
}
