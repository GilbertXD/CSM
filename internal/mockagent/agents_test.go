package mockagent

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestTypedInputsAndOutputs(t *testing.T) {
	ctx := context.Background()
	agents := makeComponents(t, Config{})
	if !agents.Simulated || agents.ExecutorMode != "mock" {
		t.Fatalf("unexpected executor metadata: %+v", agents)
	}
	planIn := workflow.PlannerInput{
		TaskID: "task-123", Requirement: "add the example feature", PlanVersion: 3,
		PreviousPlan: &workflow.Plan{Version: 2}, Feedback: "clarify the example",
	}
	planned, err := agents.Planner.Plan(ctx, planIn)
	if err != nil || !planned.Simulated || planned.Plan.Version != planIn.PlanVersion ||
		!strings.Contains(planned.Summary, planIn.TaskID) || !strings.Contains(planned.Plan.Summary, planIn.Requirement) ||
		!strings.Contains(strings.Join(planned.Plan.Steps, " "), `v2 using feedback "clarify the example"`) {
		t.Fatalf("plan = %+v, err = %v", planned, err)
	}
	buildIn := workflow.BuilderInput{
		TaskID: planIn.TaskID, Requirement: planIn.Requirement, Plan: planned.Plan,
		ExecutionMode: workflow.ExecutionModeReviewRework, Feedback: planIn.Feedback,
	}
	built, err := agents.Builder.Build(ctx, buildIn)
	if err != nil || !built.Simulated || built.PlanVersion != planned.Plan.Version ||
		built.ExecutionMode != buildIn.ExecutionMode || built.Feedback != buildIn.Feedback {
		t.Fatalf("build = %+v, err = %v", built, err)
	}
	verifyIn := workflow.VerifierInput{TaskID: planIn.TaskID, Plan: planned.Plan, BuildResult: built}
	verified, err := agents.Verifier.Verify(ctx, verifyIn)
	if err != nil || !verified.Simulated || !verified.Passed || verified.PlanVersion != built.PlanVersion ||
		!strings.Contains(verified.Summary, string(built.ExecutionMode)) {
		t.Fatalf("verify = %+v, err = %v", verified, err)
	}
	reviewIn := workflow.ReviewerInput{TaskID: planIn.TaskID, Plan: planned.Plan, BuildResult: built, VerifyResult: verified}
	reviewed, err := agents.Reviewer.Review(ctx, reviewIn)
	if err != nil || !reviewed.Simulated || reviewed.PlanVersion != verified.PlanVersion ||
		reviewed.Decision != workflow.ReviewDecisionApprove || !strings.Contains(reviewed.Summary, string(built.ExecutionMode)) {
		t.Fatalf("review = %+v, err = %v", reviewed, err)
	}
	verifyIn.BuildResult.PlanVersion--
	if _, err := agents.Verifier.Verify(ctx, verifyIn); err == nil {
		t.Fatal("verification accepted a build for a different plan")
	}
	reviewIn.VerifyResult.Passed = false
	if _, err := agents.Reviewer.Review(ctx, reviewIn); err == nil {
		t.Fatal("review accepted an unsuccessful verification")
	}
}

func TestPresets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		verify [2]bool
		review [2]workflow.ReviewDecision
	}{
		{"happy_path", [2]bool{true, true}, [2]workflow.ReviewDecision{"approve", "approve"}},
		{"verify_rework", [2]bool{false, true}, [2]workflow.ReviewDecision{"approve", "approve"}},
		{"review_revise", [2]bool{true, true}, [2]workflow.ReviewDecision{"revise", "approve"}},
		{"replan", [2]bool{true, true}, [2]workflow.ReviewDecision{"replan", "approve"}},
		{"verify_budget_exhausted", [2]bool{false, false}, [2]workflow.ReviewDecision{"approve", "approve"}},
		{"review_budget_exhausted", [2]bool{true, true}, [2]workflow.ReviewDecision{"revise", "revise"}},
		{"replan_budget_exhausted", [2]bool{true, true}, [2]workflow.ReviewDecision{"replan", "replan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agents := makeComponents(t, loadPreset(t, tc.name))
			ctx := context.Background()
			verify, review := roleInputs()
			for i, passed := range tc.verify {
				got, err := agents.Verifier.Verify(ctx, verify)
				if err != nil || got.Passed != passed || !got.Simulated || (!passed && got.Feedback == "") {
					t.Fatalf("verify call %d = %+v, err = %v", i+1, got, err)
				}
				decision := tc.review[i]
				gotReview, err := agents.Reviewer.Review(ctx, review)
				if err != nil || gotReview.Decision != decision || !gotReview.Simulated ||
					(decision != workflow.ReviewDecisionApprove && gotReview.Feedback == "") {
					t.Fatalf("review call %d = %+v, err = %v", i+1, gotReview, err)
				}
			}
		})
	}
	t.Run("builder_error", func(t *testing.T) {
		agents := makeComponents(t, loadPreset(t, "builder_error"))
		_, err := agents.Builder.Build(context.Background(), workflow.BuilderInput{})
		if err == nil || !strings.Contains(err.Error(), "scripted builder failure") {
			t.Fatalf("expected scripted builder error, got %v", err)
		}
	})
	t.Run("slow", func(t *testing.T) {
		agents := makeComponents(t, loadPreset(t, "slow"))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := agents.Builder.Build(ctx, workflow.BuilderInput{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline error from slow builder, got %v", err)
		}
	})
	if _, err := Preset("invalid"); err == nil {
		t.Fatal("unknown scenario accepted")
	}
}

func TestScriptErrorsAndCancellationForEachRole(t *testing.T) {
	var immediate int64
	config := AgentConfig{DelayMS: 5000, Calls: []CallConfig{
		{DelayMS: &immediate}, {DelayMS: &immediate, Error: "scripted error"},
	}}
	agents := makeComponents(t, Config{Planner: config, Builder: config, Verifier: config, Reviewer: config})
	verify, review := roleInputs()
	for role, call := range map[string]func(context.Context) error{
		"planner": func(ctx context.Context) error {
			_, err := agents.Planner.Plan(ctx, workflow.PlannerInput{})
			return err
		},
		"builder": func(ctx context.Context) error {
			_, err := agents.Builder.Build(ctx, workflow.BuilderInput{})
			return err
		},
		"verifier": func(ctx context.Context) error { _, err := agents.Verifier.Verify(ctx, verify); return err },
		"reviewer": func(ctx context.Context) error { _, err := agents.Reviewer.Review(ctx, review); return err },
	} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := call(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation at entry, got %v", err)
			}
			ctx, cancel = context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := call(ctx); err != nil {
				t.Fatalf("first call with zero delay override failed: %v", err)
			}
			if err := call(ctx); err == nil || !strings.Contains(err.Error(), role+" call 2: scripted error") {
				t.Fatalf("expected scripted second call error, got %v", err)
			}
			ctx, cancelLatency := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancelLatency()
			started := time.Now()
			if err := call(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) >= time.Second {
				t.Fatalf("expected prompt deadline during latency, got %v after %v", err, time.Since(started))
			}
		})
	}
}

func TestJSONConfigAndScriptIsolation(t *testing.T) {
	config, err := ParseConfig([]byte(`{"verifier":{"calls":[{"outcome":"fail"},{"error":"second"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	one := makeComponents(t, config)
	two := makeComponents(t, config)
	config.Verifier.Calls[0].Outcome = "pass"
	verifyIn, _ := roleInputs()
	ctx := context.Background()
	for i, agents := range []workflow.Components{one, two} {
		first, err := agents.Verifier.Verify(ctx, verifyIn)
		if err != nil || first.Passed {
			t.Fatalf("script %d first result = %+v, err = %v", i+1, first, err)
		}
		if _, err := agents.Verifier.Verify(ctx, verifyIn); err == nil || !strings.Contains(err.Error(), "second") {
			t.Fatalf("script %d second error = %v", i+1, err)
		}
		last, err := agents.Verifier.Verify(ctx, verifyIn)
		if err != nil || !last.Passed {
			t.Fatalf("script %d fallback result = %+v, err = %v", i+1, last, err)
		}
	}

	for _, input := range []string{`null`, `[]`, `{} {}`, `{"other":{}}`, `{"builder":{"unknown":1}}`} {
		if _, err := ParseConfig([]byte(input)); err == nil {
			t.Errorf("accepted invalid config JSON %s", input)
		}
	}
	var negative int64 = -1
	for _, badConfig := range []Config{
		{Builder: AgentConfig{DelayMS: -1}},
		{Verifier: AgentConfig{DelayMS: 1 << 50}},
		{Planner: AgentConfig{Calls: []CallConfig{{DelayMS: &negative}}}},
		{Reviewer: AgentConfig{DefaultOutcome: "fail"}},
		{Verifier: AgentConfig{Calls: []CallConfig{{Outcome: "revise"}}}},
	} {
		if _, err := NewComponents(badConfig); err == nil {
			t.Errorf("accepted invalid script %+v", badConfig)
		}
	}
}

func TestScriptCursorSnapshotAndRestore(t *testing.T) {
	config := Config{
		Planner:  AgentConfig{Calls: []CallConfig{{}, {Error: "second plan"}}},
		Builder:  AgentConfig{Calls: []CallConfig{{}, {}, {Error: "third build"}}},
		Verifier: AgentConfig{Calls: []CallConfig{{Outcome: "fail"}, {Outcome: "pass"}}},
		Reviewer: AgentConfig{Calls: []CallConfig{{Outcome: "revise"}, {Outcome: "replan"}}},
	}
	agents, snapshot, err := NewComponentsWithCursors(config, Cursors{})
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got != (Cursors{}) {
		t.Fatalf("fresh cursors = %+v", got)
	}
	ctx := t.Context()
	verify, review := roleInputs()
	if _, err := agents.Planner.Plan(ctx, workflow.PlannerInput{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := agents.Builder.Build(ctx, workflow.BuilderInput{}); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := agents.Verifier.Verify(ctx, verify); err != nil || out.Passed {
		t.Fatalf("first verify = %+v, err = %v", out, err)
	}
	if out, err := agents.Reviewer.Review(ctx, review); err != nil || out.Decision != workflow.ReviewDecisionRevise {
		t.Fatalf("first review = %+v, err = %v", out, err)
	}
	cursors := snapshot()
	if want := (Cursors{Planner: 1, Builder: 2, Verifier: 1, Reviewer: 1}); cursors != want {
		t.Fatalf("cursors = %+v, want %+v", cursors, want)
	}
	restored, restoredSnapshot, err := NewComponentsWithCursors(config, cursors)
	if err != nil {
		t.Fatal(err)
	}
	if got := restoredSnapshot(); got != cursors {
		t.Fatalf("restored cursors = %+v, want %+v", got, cursors)
	}
	if _, err := restored.Planner.Plan(ctx, workflow.PlannerInput{}); err == nil || !strings.Contains(err.Error(), "call 2: second plan") {
		t.Fatalf("restored planner error = %v", err)
	}
	if _, err := restored.Builder.Build(ctx, workflow.BuilderInput{}); err == nil || !strings.Contains(err.Error(), "call 3: third build") {
		t.Fatalf("restored builder error = %v", err)
	}
	if out, err := restored.Verifier.Verify(ctx, verify); err != nil || !out.Passed {
		t.Fatalf("restored verify = %+v, err = %v", out, err)
	}
	if out, err := restored.Reviewer.Review(ctx, review); err != nil || out.Decision != workflow.ReviewDecisionReplan {
		t.Fatalf("restored review = %+v, err = %v", out, err)
	}
	if want, got := (Cursors{Planner: 2, Builder: 3, Verifier: 2, Reviewer: 2}), restoredSnapshot(); got != want {
		t.Fatalf("cursors after restored calls = %+v, want %+v", got, want)
	}
	if got := snapshot(); got != cursors {
		t.Fatalf("restored calls changed original cursors to %+v", got)
	}
}

func TestScriptCursorExhaustion(t *testing.T) {
	agents, snapshot, err := NewComponentsWithCursors(Config{}, Cursors{Builder: math.MaxUint64 - 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := agents.Builder.Build(ctx, workflow.BuilderInput{}); err != nil {
		t.Fatalf("last available builder call: %v", err)
	}
	if _, err := agents.Builder.Build(ctx, workflow.BuilderInput{}); err == nil || !strings.Contains(err.Error(), "cursor exhausted") {
		t.Fatalf("exhausted builder cursor error = %v", err)
	}
	if got := snapshot().Builder; got != math.MaxUint64 {
		t.Fatalf("exhausted builder cursor = %d", got)
	}
}

func loadPreset(t *testing.T, name string) Config {
	t.Helper()
	config, err := Preset(name)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func makeComponents(t *testing.T, config Config) workflow.Components {
	t.Helper()
	agents, err := NewComponents(config)
	if err != nil {
		t.Fatal(err)
	}
	return agents
}

func roleInputs() (workflow.VerifierInput, workflow.ReviewerInput) {
	plan := workflow.Plan{Version: 1}
	build := workflow.BuilderOutput{PlanVersion: plan.Version, ExecutionMode: workflow.ExecutionModeBuild, Simulated: true}
	verify := workflow.VerifierOutput{PlanVersion: plan.Version, Passed: true, Simulated: true}
	return workflow.VerifierInput{Plan: plan, BuildResult: build},
		workflow.ReviewerInput{Plan: plan, BuildResult: build, VerifyResult: verify}
}
