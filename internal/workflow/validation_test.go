package workflow

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/registry"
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

func TestValidateRollbackPayload(t *testing.T) {
	for _, tc := range []struct {
		target   string
		kind     InterruptKind
		decision ReviewDecision
		abort    bool
		valid    bool
	}{
		{"base", InterruptReviewRequired, ReviewDecisionReplan, false, true},
		{"cp-001", InterruptReviewRequired, ReviewDecisionReplan, false, true},
		{"cp-1000", InterruptReviewRequired, ReviewDecisionReplan, false, true},
		{"cp-1", InterruptReviewRequired, ReviewDecisionReplan, false, false},
		{"cp-000", InterruptReviewRequired, ReviewDecisionReplan, false, false},
		{"cp-0001", InterruptReviewRequired, ReviewDecisionReplan, false, false},
		{"HEAD", InterruptReviewRequired, ReviewDecisionReplan, false, false},
		{"base", InterruptReviewRequired, ReviewDecisionApprove, false, false},
		{"base", InterruptReviewRequired, ReviewDecisionRevise, false, false},
		{"base", InterruptReviewRequired, "", true, false},
		{"base", InterruptPlanRequired, ReviewDecisionReplan, false, false},
	} {
		pending := PendingInterrupt{InterruptID: "pending", Kind: tc.kind}
		payload := ResumePayload{InterruptID: "pending", Abort: tc.abort, RollbackTo: tc.target}
		if tc.decision != "" {
			payload.ReviewOutput = &ReviewerOutput{Decision: tc.decision, Summary: "Review decision"}
		}
		if err := ValidateResumePayload(pending, payload); (err == nil) != tc.valid {
			t.Errorf("ValidateResumePayload(%+v, %+v) = %v, want valid = %t", pending, payload, err, tc.valid)
		}
	}
}

func TestStateCloneCopiesCodeCheckpointAndDelivery(t *testing.T) {
	state := State{
		CodeCheckpoint: &CodeCheckpoint{ID: "cp-001", DiffStat: DiffStat{Files: []string{"first.go"}}},
		Delivery: &DeliverySummary{
			DiffStat: DiffStat{Files: []string{"second.go"}}, Limitations: []string{"Git worktree isolation"},
		},
	}
	clone := state.Clone()
	clone.CodeCheckpoint.ID = "cp-002"
	clone.CodeCheckpoint.DiffStat.Files[0] = "changed.go"
	clone.Delivery.DiffStat.Files[0] = "changed.go"
	clone.Delivery.Limitations[0] = "changed"
	if state.CodeCheckpoint.ID != "cp-001" || state.CodeCheckpoint.DiffStat.Files[0] != "first.go" ||
		state.Delivery.DiffStat.Files[0] != "second.go" || state.Delivery.Limitations[0] != "Git worktree isolation" {
		t.Fatalf("cloning aliased code checkpoint or delivery state: %+v", state)
	}
}

func TestBuilderSnapshotValidation(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	request := RunRequest{
		Requirement: "develop the feature", Limits: DefaultRunLimits(),
		RoleModes: RoleModes{Builder: RoleModeExecutor}, Workspace: t.TempDir(),
		ExecutorSelection: ExecutorSelection{Builder: "test-executor", BuilderInstance: "dev"},
		BuilderPolicy:     BuilderPolicy{SandboxMode: "workspace-write", SessionAction: SessionActionNew},
		BuilderConfig:     json.RawMessage(`{"scenario":"standard"}`),
		BuilderCLIVersion: CLIVersionSnapshot{
			BinaryPath: filepath.Join(t.TempDir(), "executor"), BinarySHA256: strings.Repeat("a", 64),
			Raw: "executor 1.0.0", Normalized: "1.0.0", Status: registry.CompatibilityVerified,
			VerifiedVersions: []string{"1.0.0"},
		},
		BuilderPlugin: PluginSnapshot{Name: "test-executor", PluginVersion: "1.0.0", ProtocolVersion: "cepp/v2",
			ManifestSHA256: strings.Repeat("b", 64), BinarySHA256: strings.Repeat("c", 64), BinaryPath: filepath.Join(t.TempDir(), "plugin")},
		BuilderAuth: AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "TEST_AUTH_TOKEN"},
		BuilderResources: ResourceSnapshot{
			AssemblyDigest:   strings.Repeat("d", 64),
			InstructionsFile: filepath.Join(configDir, "instructions.md"), InstructionsDigest: strings.Repeat("e", 64),
			RulesDir: filepath.Join(configDir, "rules"), RuleDigests: map[string]string{"build.md": strings.Repeat("f", 64)},
			MCPFile:        filepath.Join(configDir, "mcp.json"),
			SkillsDir:      filepath.Join(configDir, "skills"),
			SkillDigests:   map[string]string{"review/SKILL.md": strings.Repeat("a", 64)},
			MCPServerNames: []string{"local", "remote"}, MCPDigest: strings.Repeat("b", 64),
		},
	}
	if err := request.Validate(); err != nil {
		t.Fatal(err)
	}
	runOnly := request
	runOnly.ExecutorSelection.BuilderInstance = ""
	if err := runOnly.Validate(); err != nil {
		t.Fatalf("Run-only resources rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*RunRequest)
	}{
		{"unsafe executor", func(r *RunRequest) { r.ExecutorSelection.Builder = "../escape" }},
		{"unsafe instance", func(r *RunRequest) { r.ExecutorSelection.BuilderInstance = ".system" }},
		{"array config", func(r *RunRequest) { r.BuilderConfig = json.RawMessage(`[]`) }},
		{"null config", func(r *RunRequest) { r.BuilderConfig = json.RawMessage(`null`) }},
		{"duplicate fields", func(r *RunRequest) { r.BuilderConfig = json.RawMessage(`{"setting":1,"setting":2}`) }},
		{"snapshot outside executor mode", func(r *RunRequest) { r.RoleModes.Builder = RoleModeMock }},
		{"invalid CLI fingerprint", func(r *RunRequest) { r.BuilderCLIVersion.BinarySHA256 = "abc" }},
		{"relative CLI path", func(r *RunRequest) { r.BuilderCLIVersion.BinaryPath = "./executor" }},
		{"empty raw CLI version", func(r *RunRequest) { r.BuilderCLIVersion.Raw = "" }},
		{"empty normalized CLI version", func(r *RunRequest) { r.BuilderCLIVersion.Normalized = "" }},
		{"incompatible CLI version", func(r *RunRequest) { r.BuilderCLIVersion.Status = registry.CompatibilityIncompatible }},
		{"failed CLI version probe", func(r *RunRequest) { r.BuilderCLIVersion.Status = registry.CompatibilityProbeFailed }},
		{"unauthorized unknown version", func(r *RunRequest) { r.BuilderCLIVersion.Status = registry.CompatibilityUnknown }},
		{"authorization on verified version", func(r *RunRequest) { r.BuilderCLIVersion.UnverifiedAllowed = true }},
		{"different plugin name", func(r *RunRequest) { r.BuilderPlugin.Name = "different" }},
		{"unsupported protocol", func(r *RunRequest) { r.BuilderPlugin.ProtocolVersion = "cepp/v1" }},
		{"invalid plugin version", func(r *RunRequest) { r.BuilderPlugin.PluginVersion = "1.0" }},
		{"invalid manifest fingerprint", func(r *RunRequest) { r.BuilderPlugin.ManifestSHA256 = "invalid" }},
		{"invalid plugin fingerprint", func(r *RunRequest) { r.BuilderPlugin.BinarySHA256 = "invalid" }},
		{"relative plugin path", func(r *RunRequest) { r.BuilderPlugin.BinaryPath = "bin/plugin" }},
		{"plugin without target pin", func(r *RunRequest) { r.BuilderCLIVersion.BinarySHA256 = "" }},
		{"plaintext auth selector", func(r *RunRequest) { r.BuilderAuth.EnvVar = "TOKEN=secret" }},
		{"NUL in auth selector", func(r *RunRequest) { r.BuilderAuth.EnvVar = "TOKEN\x00" }},
		{"missing skill directory", func(r *RunRequest) { r.BuilderResources.SkillsDir = "" }},
		{"invalid skill digest", func(r *RunRequest) { r.BuilderResources.SkillDigests["review/SKILL.md"] = "bad" }},
		{"unsafe skill path", func(r *RunRequest) { r.BuilderResources.SkillDigests["../SKILL.md"] = strings.Repeat("a", 64) }},
		{"unsorted MCP servers", func(r *RunRequest) { r.BuilderResources.MCPServerNames = []string{"remote", "local"} }},
		{"missing MCP digest", func(r *RunRequest) { r.BuilderResources.MCPDigest = "" }},
		{"missing manifest digest", func(r *RunRequest) { r.BuilderResources.AssemblyDigest = "" }},
		{"session paths", func(r *RunRequest) {
			r.BuilderResources.RulesDir = filepath.Join(filepath.Dir(configDir), "sessions", "env-001", "rules")
		}},
		{"unsafe rule extension", func(r *RunRequest) { r.BuilderResources.RuleDigests["helper.sh"] = strings.Repeat("f", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request
			req.BuilderResources = req.BuilderResources.Clone()
			tc.change(&req)
			if err := req.Validate(); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid builder snapshot accepted or exposed a credential: %v", err)
			}
		})
	}
	pin := request.BuilderCLIVersion.Clone()
	pin.Normalized, pin.Raw, pin.Status, pin.UnverifiedAllowed = "1.1.0-rc.2", "executor 1.1.0-rc.2", registry.CompatibilityUnknown, true
	pin.VerifiedVersions[0] = "1.0.1"
	if pin.IsZero() || !(CLIVersionSnapshot{}).IsZero() || request.BuilderCLIVersion.VerifiedVersions[0] != "1.0.0" {
		t.Fatal("version snapshot clone or zero check failed")
	}
	request.BuilderCLIVersion = pin
	if err := request.Validate(); err != nil {
		t.Fatalf("authorized unknown version rejected: %v", err)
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

func TestStatusAllowsWorktreeCleanup(t *testing.T) {
	for _, tc := range []struct {
		status Status
		allow  bool
	}{
		{StatusPending, false},
		{StatusRunning, false},
		{StatusInterrupted, false},
		{"", false},
		{"unknown_status", false},
		{StatusCompleted, true},
		{StatusAborted, true},
		{StatusVerifyReworkBudgetExhausted, true},
		{StatusReviewReworkBudgetExhausted, true},
		{StatusReplanBudgetExhausted, true},
		{StatusMaxStepsExceeded, true},
		{StatusFailed, true},
		{StatusTimedOut, true},
		{StatusCanceled, true},
		{StatusPausedLimit, false},
		{StatusEnvRetryBudgetExhausted, true},
		{StatusProtocolRetryBudgetExhausted, true},
	} {
		if got := tc.status.AllowsWorktreeCleanup(); got != tc.allow {
			t.Errorf("Status(%q).AllowsWorktreeCleanup() = %t, want %t", tc.status, got, tc.allow)
		}
	}
}

func TestCodeCheckpointManifestGitRefValidation(t *testing.T) {
	base := strings.Repeat("a", 40)
	commit := strings.Repeat("b", 40)
	for _, tc := range []struct {
		name   string
		gitRef string
		valid  bool
	}{
		{"pinned ref", "refs/csm/run-1/checkpoints/cp-001", true},
		{"missing private ref", "", false},
		{"wrong checkpoint id", "refs/csm/run-1/checkpoints/cp-002", false},
		{"wrong run id", "refs/csm/other-run/checkpoints/cp-001", false},
		{"branch ref", "refs/heads/csm/run-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := CodeCheckpointManifest{
				RunID: "run-1", BaseCommit: base, ActiveHead: commit,
				Checkpoints: []CodeCheckpoint{{
					ID: "cp-001", Status: CodeCheckpointActive, CommitSHA: commit, ParentSHA: base, GitRef: tc.gitRef,
				}},
			}
			if err := manifest.Validate("run-1"); (err == nil) != tc.valid {
				t.Fatalf("Validate(%q) = %v, want valid = %t", tc.gitRef, err, tc.valid)
			}
		})
	}
}

func TestVerifierConfigurationAndPlan(t *testing.T) {
	real := RoleModes{Planner: RoleModeExternal, Builder: RoleModeExecutor, Verifier: RoleModeCommand, Reviewer: RoleModeExternal}
	if err := real.Validate(); err != nil || real.AnySimulated() || !real.AnySimulatedWithBuilder(true) ||
		real.SimulationDisclaimerForBuilder(true) != "" {
		t.Fatalf("real roles reported simulation: %+v, %v", real, err)
	}
	for _, modes := range []RoleModes{{Planner: RoleModeCommand}, {Builder: RoleModeCommand}, {Reviewer: RoleModeCommand}} {
		if err := modes.Validate(); err == nil {
			t.Fatalf("command mode accepted for another role: %+v", modes)
		}
	}
	valid := VerifyCommandSpec{ID: "verify", Kind: "test", Argv: []string{"go", "test", "./..."}, Env: map[string]string{"CI": "true"}}
	config := VerifierConfig{Commands: []VerifyCommandSpec{valid}, DefaultTimeoutMs: 120000, VerifyRepairSessionAction: SessionActionContinue}
	if err := config.Validate(RoleModeCommand); err != nil {
		t.Fatal(err)
	}
	if err := config.Validate(RoleModeMock); err == nil {
		t.Fatal("mock verifier accepted command settings")
	}
	for _, invalid := range []VerifierConfig{
		{DefaultTimeoutMs: -1}, {VerifyRepairSessionAction: SessionActionRecoverTurn}, {Commands: []VerifyCommandSpec{valid, valid}},
		{Commands: []VerifyCommandSpec{{ID: "wrong-source", Kind: "custom", Argv: []string{"true"}, Source: "plan"}}},
	} {
		if err := invalid.Validate(RoleModeCommand); err == nil {
			t.Fatalf("accepted invalid verifier config: %+v", invalid)
		}
	}
	p := Plan{VerificationCommands: []VerifyCommandSpec{valid}}
	if err := p.ValidateVerificationCommands(); err != nil {
		t.Fatal(err)
	}
	copy := p.Clone()
	copy.VerificationCommands[0].Argv[0] = "sh"
	copy.VerificationCommands[0].Env["CI"] = "changed"
	if p.VerificationCommands[0].Argv[0] != "go" || p.VerificationCommands[0].Env["CI"] != "true" {
		t.Fatal("plan clone shared verification command data")
	}
	p.Summary, p.Steps = "p", []string{"step"}
	p.VerificationCommands = append(p.VerificationCommands, valid)
	pending := PendingInterrupt{InterruptID: "i", Kind: InterruptPlanRequired}
	if err := ValidateResumePayload(pending, ResumePayload{InterruptID: "i", PlanOutput: &PlannerOutput{Plan: p}}); err == nil {
		t.Fatal("external plan accepted duplicate verification command IDs")
	}
	if err := (VerificationReport{Passed: true}).Validate(); err == nil {
		t.Fatal("reported passing status without evidence passed validation")
	}
}

func TestBuilderPausePayloadAndRetryLimits(t *testing.T) {
	pending := PendingInterrupt{Kind: InterruptBuilderPausedLimit, InterruptID: "limit"}
	for _, tc := range []struct {
		payload ResumePayload
		valid   bool
	}{
		{ResumePayload{ResumeBuild: true}, true},
		{ResumePayload{Abort: true}, true},
		{ResumePayload{}, false},
		{ResumePayload{ResumeBuild: true, Abort: true}, false},
		{ResumePayload{ResumeBuild: true, PlanOutput: &PlannerOutput{}}, false},
		{ResumePayload{ResumeBuild: true, ReviewOutput: &ReviewerOutput{}}, false},
		{ResumePayload{ResumeBuild: true, RollbackTo: "base"}, false},
	} {
		tc.payload.InterruptID = pending.InterruptID
		if err := ValidateResumePayload(pending, tc.payload); (err == nil) != tc.valid {
			t.Errorf("payload %+v accepted=%t, error=%v", tc.payload, tc.valid, err)
		}
	}
	if err := ValidateResumePayload(PendingInterrupt{Kind: InterruptPlanRequired, InterruptID: "limit"},
		ResumePayload{InterruptID: "limit", ResumeBuild: true}); err == nil {
		t.Fatal("accepted Builder resume on Planner interrupt")
	}
	for _, limits := range []RunLimits{
		{MaxEnvRetries: -1, MaxSteps: 64}, {MaxProtocolRetries: -1, MaxSteps: 64}, {RetryBackoffMs: -1, MaxSteps: 64},
	} {
		if err := limits.Validate(); err == nil {
			t.Errorf("accepted invalid retry limits: %+v", limits)
		}
	}
	req := RunRequest{Requirement: "test", WorkspaceMode: WorkspaceModeDirect, Limits: RunLimits{MaxEnvRetries: 1, MaxSteps: 64}}
	if err := req.Validate(); err == nil || !strings.Contains(err.Error(), "require worktree mode") {
		t.Fatalf("direct-mode retry validation = %v", err)
	}
	if StatusCompleted.AllowsDiscardDirtyCleanup() || StatusPausedLimit.AllowsDiscardDirtyCleanup() ||
		!StatusProtocolRetryBudgetExhausted.AllowsDiscardDirtyCleanup() || !StatusPausedLimit.IsResumablePause() {
		t.Fatal("status capabilities disagree with pause and cleanup rules")
	}
}
