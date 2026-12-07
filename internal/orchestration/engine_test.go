package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/compose"
)

func TestEngineScenarios(t *testing.T) {
	engine := makeEngine(t)
	for _, tc := range []struct {
		scenario               string
		status                 workflow.Status
		sequence               string
		verify, review, replan int
		version                int
		zeroBudget             bool
	}{
		{"happy_path", workflow.StatusCompleted, "planner builder verifier reviewer finalize", 0, 0, 0, 1, false},
		{"verify_rework", workflow.StatusCompleted, "planner builder verifier builder verifier reviewer finalize", 1, 0, 0, 1, false},
		{"review_revise", workflow.StatusCompleted, "planner builder verifier reviewer builder verifier reviewer finalize", 0, 1, 0, 1, false},
		{"replan", workflow.StatusCompleted, "planner builder verifier reviewer planner builder verifier reviewer finalize", 0, 0, 1, 2, false},
		{"verify_budget_exhausted", workflow.StatusVerifyReworkBudgetExhausted, "planner builder verifier builder verifier finalize", 1, 0, 0, 1, false},
		{"review_budget_exhausted", workflow.StatusReviewReworkBudgetExhausted, "planner builder verifier reviewer builder verifier reviewer finalize", 0, 1, 0, 1, false},
		{"replan_budget_exhausted", workflow.StatusReplanBudgetExhausted, "planner builder verifier reviewer planner builder verifier reviewer finalize", 0, 0, 1, 2, false},
		{"verify_budget_exhausted", workflow.StatusVerifyReworkBudgetExhausted, "planner builder verifier finalize", 0, 0, 0, 1, true},
		{"review_budget_exhausted", workflow.StatusReviewReworkBudgetExhausted, "planner builder verifier reviewer finalize", 0, 0, 0, 1, true},
		{"replan_budget_exhausted", workflow.StatusReplanBudgetExhausted, "planner builder verifier reviewer finalize", 0, 0, 0, 1, true},
		{"builder_error", workflow.StatusFailed, "planner builder", 0, 0, 0, 1, false},
	} {
		name := tc.scenario
		if tc.zeroBudget {
			name += "/zero_budget"
		}
		t.Run(name, func(t *testing.T) {
			req := request()
			req.Limits = workflow.RunLimits{MaxVerifyReworks: 1, MaxReviewReworks: 1, MaxReplans: 1, MaxSteps: 64}
			if tc.zeroBudget {
				req.Limits = workflow.RunLimits{MaxSteps: 64}
			}
			got := engine.Run(t.Context(), req, preset(t, tc.scenario), nil)
			checkResult(t, got, tc.status, tc.sequence)
			q := got.State.Quotas
			if q.VerifyReworkCount != tc.verify || q.ReviewReworkCount != tc.review || q.ReplanCount != tc.replan || q.ReworkCount != tc.verify+tc.review {
				t.Fatalf("unexpected quotas: %+v", q)
			}
			if got.State.PlanVersion != tc.version || got.State.Plan == nil || got.State.Plan.Version != tc.version || len(got.State.PlanHistory) != tc.version {
				t.Fatalf("unexpected plan history: %+v", got.State)
			}
			for i, plan := range got.State.PlanHistory {
				if plan.Version != i+1 {
					t.Fatalf("unexpected plan version in history: %+v", plan)
				}
			}
			if got.Status == workflow.StatusCompleted {
				if got.State.ReviewResult == nil || got.State.ReviewResult.Decision != workflow.ReviewDecisionApprove {
					t.Fatalf("expected final review approval, got %+v", got.State.ReviewResult)
				}
			} else if tc.scenario == "builder_error" {
				if got.Error.Code != "node_error" || got.Error.Node != builderNode || !strings.Contains(got.Error.Message, "scripted builder failure") {
					t.Fatalf("unexpected builder error: %+v", got.Error)
				}
			} else if got.Error.Code != string(tc.status) {
				t.Fatalf("unexpected budget error: %+v", got.Error)
			}
		})
	}
}

func TestTypedDataAndCumulativeBudgets(t *testing.T) {
	components := makeComponents(t, mockagent.Config{
		Verifier: mockagent.AgentConfig{Calls: []mockagent.CallConfig{{Outcome: "fail"}, {Outcome: "pass"}, {Outcome: "pass"}, {Outcome: "fail"}}},
		Reviewer: mockagent.AgentConfig{Calls: []mockagent.CallConfig{{Outcome: "revise"}, {Outcome: "replan"}}},
	})
	spy := &recordingAgents{delegate: components}
	components.Planner, components.Builder, components.Verifier, components.Reviewer = spy, spy, spy, spy
	req := request()
	req.Limits.MaxVerifyReworks, req.Limits.MaxReviewReworks, req.Limits.MaxReplans = 1, 1, 1
	got := makeEngine(t).Run(t.Context(), req, components, nil)
	checkResult(t, got, workflow.StatusVerifyReworkBudgetExhausted,
		"planner builder verifier builder verifier reviewer builder verifier reviewer planner builder verifier finalize")
	if q := got.State.Quotas; q.VerifyReworkCount != 1 || q.ReviewReworkCount != 1 || q.ReplanCount != 1 || q.ReworkCount != 2 {
		t.Fatalf("unexpected cumulative quotas: %+v", q)
	}
	if len(spy.buildInputs) != 4 || len(spy.verifyInputs) != 4 || len(spy.reviewInputs) != 2 {
		t.Fatalf("unexpected component call counts: builder=%d verifier=%d reviewer=%d", len(spy.buildInputs), len(spy.verifyInputs), len(spy.reviewInputs))
	}
	if len(spy.planInputs) != 2 || spy.planInputs[0].PlanVersion != 1 || spy.planInputs[1].PlanVersion != 2 ||
		spy.planInputs[1].PreviousPlan == nil || spy.planInputs[1].PreviousPlan.Version != 1 || spy.planInputs[1].Feedback != spy.reviews[1].Feedback {
		t.Fatalf("unexpected planner inputs: %+v", spy.planInputs)
	}
	modes := []workflow.ExecutionMode{workflow.ExecutionModeBuild, workflow.ExecutionModeVerifyRework, workflow.ExecutionModeReviewRework, workflow.ExecutionModeReplan}
	feedback := []string{"", spy.verifications[0].Feedback, spy.reviews[0].Feedback, spy.reviews[1].Feedback}
	for i, input := range spy.buildInputs {
		if input.TaskID != req.TaskID || input.Requirement != req.Requirement || input.ExecutionMode != modes[i] ||
			input.Feedback != feedback[i] || !reflect.DeepEqual(input.Plan, got.State.PlanHistory[input.Plan.Version-1]) {
			t.Fatalf("build input %d = %+v", i+1, input)
		}
		if verify := spy.verifyInputs[i]; verify.BuildResult != spy.builds[i] || !reflect.DeepEqual(verify.Plan, input.Plan) {
			t.Fatalf("verify input %d = %+v", i+1, verify)
		}
	}
	for i, input := range spy.reviewInputs {
		if buildIndex := i + 1; input.BuildResult != spy.builds[buildIndex] || input.VerifyResult != spy.verifications[buildIndex] ||
			!reflect.DeepEqual(input.Plan, spy.buildInputs[buildIndex].Plan) {
			t.Fatalf("review input %d = %+v", i+1, input)
		}
	}
	if got.State.PlanVersion != 2 || got.State.BuildResult == nil || got.State.BuildResult.ExecutionMode != workflow.ExecutionModeReplan || got.State.ReviewResult != nil {
		t.Fatalf("unexpected state for final plan: %+v", got.State)
	}
}

func TestMaxSteps(t *testing.T) {
	engine := makeEngine(t)
	for _, tc := range []struct {
		max      int
		status   workflow.Status
		sequence string
	}{
		{1, workflow.StatusMaxStepsExceeded, "planner"},
		{4, workflow.StatusMaxStepsExceeded, "planner builder verifier reviewer"},
		{5, workflow.StatusCompleted, "planner builder verifier reviewer finalize"},
	} {
		req := request()
		req.Limits.MaxSteps = tc.max
		got := engine.Run(t.Context(), req, preset(t, "happy_path"), nil)
		checkResult(t, got, tc.status, tc.sequence)
		if tc.status == workflow.StatusMaxStepsExceeded && got.Error.Code != "max_steps_exceeded" {
			t.Fatalf("unexpected max steps error: %+v", got.Error)
		}
	}
}

func TestTimeoutAndCancellation(t *testing.T) {
	engine := makeEngine(t)
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		got := engine.Run(ctx, request(), preset(t, "slow"), nil)
		checkResult(t, got, workflow.StatusTimedOut, "planner builder")
		if got.Error.Node != builderNode || got.Error.Code != "timed_out" {
			t.Fatalf("unexpected deadline error: %+v", got.Error)
		}
	})
	t.Run("during_node", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		got := engine.Run(ctx, request(), preset(t, "slow"), func(event workflow.TraceEvent) {
			if event.Type == workflow.TraceNodeStarted && event.Node == builderNode {
				cancel()
			}
		})
		checkResult(t, got, workflow.StatusCanceled, "planner builder")
		if got.Error.Node != builderNode || got.Error.Code != "canceled" {
			t.Fatalf("unexpected cancel error: %+v", got.Error)
		}
	})
	t.Run("pre_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got := engine.Run(ctx, request(), preset(t, "happy_path"), nil)
		checkResult(t, got, workflow.StatusCanceled, "")
		if got.Error.Node != "" {
			t.Fatalf("unexpected node on pre-canceled run: %+v", got.Error)
		}
	})
}

func TestTraceRoutesAndDiagnosticHook(t *testing.T) {
	var diagnostic []workflow.TraceEventType
	got := makeEngine(t).Run(t.Context(), request(), preset(t, "verify_rework"), func(event workflow.TraceEvent) {
		diagnostic = append(diagnostic, event.Type)
		if event.Details != nil {
			event.Details["from_hook"] = true
		}
	})
	checkResult(t, got, workflow.StatusCompleted, "planner builder verifier builder verifier reviewer finalize")
	if len(diagnostic) != len(got.Trace.Events) {
		t.Fatalf("diagnostic observed %d of %d events", len(diagnostic), len(got.Trace.Events))
	}
	var routes []string
	for i, event := range got.Trace.Events {
		if event.Type != diagnostic[i] || event.Details["from_hook"] != nil {
			t.Fatalf("diagnostic hook differs or mutated trace at event %d", i+1)
		}
		if event.Type == workflow.TraceRouteSelected {
			routes = append(routes, event.FromNode+"->"+event.ToNode)
		}
	}
	want := []string{compose.START + "->planner", "planner->builder", "builder->verifier", "verifier->builder", "builder->verifier", "verifier->reviewer", "reviewer->finalize", "finalize->" + compose.END}
	if !slices.Equal(routes, want) {
		t.Fatalf("routes = %v, want %v", routes, want)
	}
}

func TestConcurrentRuns(t *testing.T) {
	engine := makeEngine(t)
	for i := range 20 {
		t.Run(fmt.Sprintf("run_%d", i), func(t *testing.T) {
			t.Parallel()
			req := request()
			req.Requirement = fmt.Sprintf("requirement %d", i)
			got := engine.Run(t.Context(), req, preset(t, "replan"), nil)
			checkResult(t, got, workflow.StatusCompleted, "planner builder verifier reviewer planner builder verifier reviewer finalize")
			if got.State.Requirement != req.Requirement || !strings.Contains(got.State.Plan.Summary, req.Requirement) || got.State.Quotas.ReplanCount != 1 {
				t.Fatalf("wrong state for concurrent run %d: %+v", i, got.State)
			}
		})
	}
}

func TestInvalidRunRequest(t *testing.T) {
	req := request()
	req.TaskID, req.Requirement = "", " "
	got := makeEngine(t).Run(t.Context(), req, preset(t, "happy_path"), nil)
	checkResult(t, got, workflow.StatusFailed, "")
	if got.TaskID == "" || got.Error.Code != "invalid_request" {
		t.Fatalf("unexpected result for invalid request: %+v", got)
	}
}

func TestRecoveredNodePanic(t *testing.T) {
	components := preset(t, "happy_path")
	components.Builder = panickingBuilder{}
	got := makeEngine(t).Run(t.Context(), request(), components, nil)
	checkResult(t, got, workflow.StatusFailed, "planner builder")
	if got.Error.Code != "node_error" || got.Error.Node != builderNode || !strings.Contains(got.Error.Message, "test builder panic") {
		t.Fatalf("unexpected builder panic result: %+v", got.Error)
	}
}

type panickingBuilder struct{}

func (panickingBuilder) Build(context.Context, workflow.BuilderInput) (workflow.BuilderOutput, error) {
	panic("test builder panic")
}

func TestEinoImportBoundary(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-json", "./...")
	cmd.Dir = "../.."
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, output)
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var pkg struct {
			ImportPath                         string
			Imports, TestImports, XTestImports []string
		}
		if err := decoder.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if pkg.ImportPath == "github.com/GilbertXD/CSM/internal/orchestration" {
			continue
		}
		for _, imported := range slices.Concat(pkg.Imports, pkg.TestImports, pkg.XTestImports) {
			if imported == "github.com/cloudwego/eino" || strings.HasPrefix(imported, "github.com/cloudwego/eino/") {
				t.Errorf("%s imports %s", pkg.ImportPath, imported)
			}
		}
	}
}

func checkResult(t *testing.T, got workflow.RunResult, status workflow.Status, sequence string) {
	t.Helper()
	if got.Status != status || got.State.Status != status || got.OK != (status == workflow.StatusCompleted) || !got.Simulated || got.ExecutorMode != "mock" || got.Disclaimer == "" {
		t.Fatalf("unexpected status or metadata: status=%s ok=%t state=%s error=%+v", got.Status, got.OK, got.State.Status, got.Error)
	}
	if !reflect.DeepEqual(got.Error, got.State.Error) || (got.Error == nil) != got.OK || got.TaskID != got.State.TaskID {
		t.Fatalf("inconsistent run state or error: %+v", got)
	}
	if !slices.Equal(got.Trace.NodeSequence, strings.Fields(sequence)) || got.Trace.StepsExecuted != len(got.Trace.NodeSequence) {
		t.Fatalf("node sequence = %v (%d steps), want %s", got.Trace.NodeSequence, got.Trace.StepsExecuted, sequence)
	}
	if len(got.Trace.Events) == 0 || got.Trace.StartedAt.IsZero() || got.Trace.FinishedAt.IsZero() || got.Trace.FinishedAt.Before(got.Trace.StartedAt) {
		t.Fatalf("incomplete execution trace: %+v", got.Trace)
	}
	var started, terminated []string
	previous := got.Trace.StartedAt
	for i, event := range got.Trace.Events {
		if event.Sequence != i+1 || event.Timestamp.Before(previous) || event.DurationMs < 0 {
			t.Fatalf("unordered trace event: %+v", event)
		}
		previous = event.Timestamp
		switch event.Type {
		case workflow.TraceNodeStarted:
			started = append(started, event.Node)
		case workflow.TraceNodeFinished, workflow.TraceNodeError:
			terminated = append(terminated, event.Node)
		}
	}
	if !slices.Equal(started, got.Trace.NodeSequence) || !slices.Equal(started, terminated) {
		t.Fatalf("callback lifecycle mismatched: started %v, terminated %v", started, terminated)
	}
	last := got.Trace.Events[len(got.Trace.Events)-1]
	if last.Type != workflow.TraceRunFinished || last.Status != status || last.PlanVersion != got.State.PlanVersion ||
		!reflect.DeepEqual(last.Error, got.Error) || !last.Timestamp.Equal(got.Trace.FinishedAt) || last.DurationMs != got.Trace.DurationMs {
		t.Fatalf("unexpected final trace event: %+v", last)
	}
	if _, err := json.Marshal(got); err != nil {
		t.Fatalf("run result is not JSON serializable: %v", err)
	}
}

func makeEngine(t *testing.T) *Engine {
	t.Helper()
	engine, err := NewEngine(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func request() workflow.RunRequest {
	return workflow.RunRequest{TaskID: "test-task", Requirement: "simulate an example build", Limits: workflow.DefaultRunLimits()}
}

func preset(t *testing.T, scenario string) workflow.Components {
	t.Helper()
	config, err := mockagent.Preset(scenario)
	if err != nil {
		t.Fatal(err)
	}
	return makeComponents(t, config)
}

func makeComponents(t *testing.T, config mockagent.Config) workflow.Components {
	t.Helper()
	components, err := mockagent.NewComponents(config)
	if err != nil {
		t.Fatal(err)
	}
	return components
}

type recordingAgents struct {
	delegate      workflow.Components
	planInputs    []workflow.PlannerInput
	buildInputs   []workflow.BuilderInput
	verifyInputs  []workflow.VerifierInput
	reviewInputs  []workflow.ReviewerInput
	builds        []workflow.BuilderOutput
	verifications []workflow.VerifierOutput
	reviews       []workflow.ReviewerOutput
}

func (agents *recordingAgents) Plan(ctx context.Context, input workflow.PlannerInput) (workflow.PlannerOutput, error) {
	agents.planInputs = append(agents.planInputs, input)
	return agents.delegate.Planner.Plan(ctx, input)
}

func (agents *recordingAgents) Build(ctx context.Context, input workflow.BuilderInput) (workflow.BuilderOutput, error) {
	agents.buildInputs = append(agents.buildInputs, input)
	output, err := agents.delegate.Builder.Build(ctx, input)
	agents.builds = append(agents.builds, output)
	return output, err
}

func (agents *recordingAgents) Verify(ctx context.Context, input workflow.VerifierInput) (workflow.VerifierOutput, error) {
	agents.verifyInputs = append(agents.verifyInputs, input)
	output, err := agents.delegate.Verifier.Verify(ctx, input)
	agents.verifications = append(agents.verifications, output)
	return output, err
}

func (agents *recordingAgents) Review(ctx context.Context, input workflow.ReviewerInput) (workflow.ReviewerOutput, error) {
	agents.reviewInputs = append(agents.reviewInputs, input)
	output, err := agents.delegate.Reviewer.Review(ctx, input)
	agents.reviews = append(agents.reviews, output)
	return output, err
}
