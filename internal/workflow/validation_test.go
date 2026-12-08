package workflow

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRunID(t *testing.T) {
	for _, id := range []string{"a", "0", "Run_012-xyz", strings.Repeat("A", 64)} {
		if err := ValidateRunID(id); err != nil {
			t.Errorf("ValidateRunID(%q) = %v", id, err)
		}
	}
	for _, id := range []string{
		"", ".", "..", "../escape", "parent/child", `parent\child`, "/absolute",
		"-leading", "_leading", "a.b", "a b", " a", "a\t", "a\n", "a\x00", "é",
		strings.Repeat("A", 65),
	} {
		if err := ValidateRunID(id); err == nil {
			t.Errorf("ValidateRunID(%q) accepted an invalid ID", id)
		}
	}
}

func TestRoleModes(t *testing.T) {
	if got := (RoleModes{}).WithDefaults(); got != DefaultRoleModes() {
		t.Fatalf("default modes = %+v", got)
	}
	for _, tc := range []struct {
		name     string
		modes    RoleModes
		executor string
	}{
		{"omitted", RoleModes{}, "mock"},
		{"explicit mock", DefaultRoleModes(), "mock"},
		{"external planner", RoleModes{Planner: RoleModeExternal}, "hybrid"},
		{"external reviewer", RoleModes{Reviewer: RoleModeExternal}, "hybrid"},
		{"both external", RoleModes{Planner: RoleModeExternal, Reviewer: RoleModeExternal}, "hybrid"},
		{"executor builder", RoleModes{Builder: RoleModeExecutor}, "executor"},
		{"executor builder with external planner", RoleModes{Builder: RoleModeExecutor, Planner: RoleModeExternal}, "hybrid"},
		{"executor planner", RoleModes{Planner: RoleModeExecutor}, ""},
		{"executor verifier", RoleModes{Verifier: RoleModeExecutor}, ""},
		{"executor reviewer", RoleModes{Reviewer: RoleModeExecutor}, ""},
		{"executor name is not a role mode", RoleModes{Builder: "fake"}, ""},
		{"external builder", RoleModes{Builder: RoleModeExternal}, ""},
		{"external verifier", RoleModes{Verifier: RoleModeExternal}, ""},
		{"unknown planner", RoleModes{Planner: "real"}, ""},
		{"unknown builder", RoleModes{Builder: "real"}, ""},
		{"unknown verifier", RoleModes{Verifier: "real"}, ""},
		{"unknown reviewer", RoleModes{Reviewer: "real"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.modes.Validate()
			if tc.executor == "" {
				if err == nil {
					t.Fatal("accepted unsupported role modes")
				}
				return
			}
			if err != nil || !tc.modes.AnySimulated() || tc.modes.ExecutorMode() != tc.executor {
				t.Fatalf("modes = %+v, simulated = %t, executor = %q, error = %v",
					tc.modes, tc.modes.AnySimulated(), tc.modes.ExecutorMode(), err)
			}
		})
	}
}

func TestExecutorRunRequestValidation(t *testing.T) {
	workspace := t.TempDir()
	for _, tc := range []struct {
		name, selected, workspace, wantError string
	}{
		{"missing selection", "", workspace, "executor selection"},
		{"missing workspace", "fake", "", "workspace is required"},
		{"absent workspace", "fake", filepath.Join(workspace, "missing"), "inspect workspace"},
		{"valid", "fake", workspace, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := RunRequest{
				Requirement: "implement the plan", Limits: DefaultRunLimits(),
				RoleModes: RoleModes{Builder: RoleModeExecutor}, ExecutorSelection: ExecutorSelection{Builder: tc.selected},
				Workspace: tc.workspace,
			}
			err := req.Validate()
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("Validate = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestRunRequestValidation(t *testing.T) {
	req := RunRequest{Requirement: "develop the feature", Limits: DefaultRunLimits()}
	if err := req.Validate(); err != nil {
		t.Fatalf("P1 request with omitted run ID and role modes: %v", err)
	}
	req.RunID = "run-2"
	req.RoleModes.Planner = RoleModeExternal
	if err := req.Validate(); err != nil {
		t.Fatalf("request with explicit run ID and external planner: %v", err)
	}
	req.RunID = "../escape"
	if err := req.Validate(); err == nil {
		t.Fatal("request accepted an invalid run ID")
	}
	req.RunID = "run-3"
	req.RoleModes.Verifier = RoleModeExternal
	if err := req.Validate(); err == nil {
		t.Fatal("request accepted an external verifier")
	}
}

func TestValidateResumePayload(t *testing.T) {
	plan := &PlannerOutput{Plan: Plan{Summary: "Plan the change", Steps: []string{"", "Implement the change"}}}
	review := &ReviewerOutput{Decision: ReviewDecisionApprove, Summary: "Ready"}
	for _, tc := range []struct {
		name    string
		kind    InterruptKind
		payload ResumePayload
		valid   bool
	}{
		{"plan", InterruptPlanRequired, ResumePayload{InterruptID: "pending", PlanOutput: plan}, true},
		{"approve", InterruptReviewRequired, ResumePayload{InterruptID: "pending", ReviewOutput: review}, true},
		{"revise", InterruptReviewRequired, ResumePayload{InterruptID: "pending", ReviewOutput: &ReviewerOutput{Decision: ReviewDecisionRevise, Summary: "Revise"}}, true},
		{"replan", InterruptReviewRequired, ResumePayload{InterruptID: "pending", ReviewOutput: &ReviewerOutput{Decision: ReviewDecisionReplan, Summary: "Replan"}}, true},
		{"abort planner", InterruptPlanRequired, ResumePayload{InterruptID: "pending", Abort: true}, true},
		{"abort reviewer", InterruptReviewRequired, ResumePayload{InterruptID: "pending", Abort: true, AbortReason: "Stopped"}, true},
		{"wrong ID", InterruptPlanRequired, ResumePayload{InterruptID: "other", PlanOutput: plan}, false},
		{"missing ID", InterruptPlanRequired, ResumePayload{PlanOutput: plan}, false},
		{"abort wrong ID", InterruptReviewRequired, ResumePayload{InterruptID: "other", Abort: true}, false},
		{"abort with plan", InterruptPlanRequired, ResumePayload{InterruptID: "pending", Abort: true, PlanOutput: plan}, false},
		{"abort with review", InterruptReviewRequired, ResumePayload{InterruptID: "pending", Abort: true, ReviewOutput: review}, false},
		{"missing plan", InterruptPlanRequired, ResumePayload{InterruptID: "pending"}, false},
		{"missing review", InterruptReviewRequired, ResumePayload{InterruptID: "pending"}, false},
		{"review for planner", InterruptPlanRequired, ResumePayload{InterruptID: "pending", ReviewOutput: review}, false},
		{"plan for reviewer", InterruptReviewRequired, ResumePayload{InterruptID: "pending", PlanOutput: plan}, false},
		{"both outputs", InterruptReviewRequired, ResumePayload{InterruptID: "pending", PlanOutput: plan, ReviewOutput: review}, false},
		{"blank plan summary", InterruptPlanRequired, ResumePayload{InterruptID: "pending", PlanOutput: &PlannerOutput{Plan: Plan{Summary: "\t", Steps: []string{"Step"}}}}, false},
		{"missing steps", InterruptPlanRequired, ResumePayload{InterruptID: "pending", PlanOutput: &PlannerOutput{Plan: Plan{Summary: "Plan"}}}, false},
		{"blank steps", InterruptPlanRequired, ResumePayload{InterruptID: "pending", PlanOutput: &PlannerOutput{Plan: Plan{Summary: "Plan", Steps: []string{"", "\n \t"}}}}, false},
		{"invalid decision", InterruptReviewRequired, ResumePayload{InterruptID: "pending", ReviewOutput: &ReviewerOutput{Decision: "reject", Summary: "Done"}}, false},
		{"blank review summary", InterruptReviewRequired, ResumePayload{InterruptID: "pending", ReviewOutput: &ReviewerOutput{Decision: ReviewDecisionApprove, Summary: " "}}, false},
		{"unknown kind", "unknown", ResumePayload{InterruptID: "pending", PlanOutput: plan}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := PendingInterrupt{InterruptID: "pending", Kind: tc.kind}
			if err := ValidateResumePayload(pending, tc.payload); (err == nil) != tc.valid {
				t.Fatalf("ValidateResumePayload() = %v, want valid = %t", err, tc.valid)
			}
		})
	}
}

func TestExecutorRuntimeConfigValidation(t *testing.T) {
	cfg := ExecutorRuntimeConfig{InstanceName: "codex-local", PreflightEnabled: true, PreflightTimeoutMs: 15000}
	cfg.Proxy.HTTPSProxy = "http://proxy.invalid:8080"
	cfg.Proxy.NOProxy = ".internal.invalid,192.0.2.0/24"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Proxy.HTTPSProxy = "http://user:secret-fixture@proxy.invalid"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "credentials") || strings.Contains(err.Error(), "secret-fixture") {
		t.Fatalf("credential rejection: %v", err)
	}
	cfg.Proxy.HTTPSProxy = ""
	cfg.InstanceName = "../outside"
	if err := cfg.Validate(); err == nil {
		t.Fatal("instance path traversal accepted")
	}
}

func TestStateCloneIncludesFailureDiagnostics(t *testing.T) {
	state := State{Error: &ErrorInfo{Diagnostics: &FailureDiagnostics{
		StepID: "step-1", Usage: TokenUsage{TotalTokens: 10}, Session: &SessionRef{SessionID: "original"},
	}}}
	clone := state.Clone()
	clone.Error.Diagnostics.Session.SessionID = "changed"
	clone.Error.Diagnostics.Usage.TotalTokens = 20
	if state.Error.Diagnostics.Usage.TotalTokens != 10 || state.Error.Diagnostics.Session.SessionID != "original" {
		t.Fatal("cloned diagnostics aliased the original state")
	}
}
