package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/storage"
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
	cmd := exec.CommandContext(t.Context(), "go", "list", "-buildvcs=false", "-json", "./...")
	cmd.Dir = "../.."
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list failed: %v\n%s", err, &stderr)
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
		const module = "github.com/GilbertXD/CSM/internal/"
		inExecutor := pkg.ImportPath == module+"executor" || strings.HasPrefix(pkg.ImportPath, module+"executor/")
		inWorkspace := pkg.ImportPath == module+"workspace" || strings.HasPrefix(pkg.ImportPath, module+"workspace/")
		for _, imported := range slices.Concat(pkg.Imports, pkg.TestImports, pkg.XTestImports) {
			isEino := imported == "github.com/cloudwego/eino" || strings.HasPrefix(imported, "github.com/cloudwego/eino/")
			isWorkflow := imported == module+"workflow" || strings.HasPrefix(imported, module+"workflow/")
			if isEino && pkg.ImportPath != module+"orchestration" || (inExecutor || inWorkspace) && isWorkflow {
				t.Errorf("%s imports %s", pkg.ImportPath, imported)
			}
		}
	}
}

func TestProductionExecutorDependencyBoundary(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-buildvcs=false", "-deps", "./cmd/csm")
	cmd.Dir = "../.."
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps ./cmd/csm failed: %v\n%s", err, &stderr)
	}
	const executorPrefix = "github.com/GilbertXD/CSM/internal/executor/"
	const sdkPrefix = "github.com/GilbertXD/CSM/sdk/go/"
	for _, path := range strings.Fields(string(output)) {
		if path == "cepp-store-test-plugin" || strings.Contains(path, "/testplugin/") {
			t.Errorf("cmd/csm depends on %s", path)
		}
		if relative, ok := strings.CutPrefix(path, sdkPrefix); ok {
			name, _, _ := strings.Cut(relative, "/")
			if name == "plugintest" || name == "examples" {
				t.Errorf("cmd/csm depends on %s", path)
			}
		}
		relative, ok := strings.CutPrefix(path, executorPrefix)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(relative, "/")
		switch name {
		case "codex", "daphnis", "teststub", "testplugin":
			t.Errorf("cmd/csm depends on %s", path)
		}
	}
}

func TestNoTestSkips(t *testing.T) {
	for _, dir := range []string{"cmd", "internal", "sdk"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || filepath.Ext(path) != ".go" {
				return nil
			}
			files := token.NewFileSet()
			source, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(source, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if ok {
					if selector, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
						switch selector.Sel.Name {
						case "Skip", "Skipf", "SkipNow":
							t.Errorf("%s calls %s", files.Position(call.Pos()), selector.Sel.Name)
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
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

func TestExternalRoleCombinations(t *testing.T) {
	for _, tc := range []struct {
		name              string
		planner, reviewer bool
	}{
		{"planner", true, false},
		{"reviewer", false, true},
		{"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := externalRequest(tc.planner, tc.reviewer)
			run, result := startCheckpointRun(t, req, mockagent.Config{})
			segment := 0
			if tc.planner {
				pending := assertPause(t, result, workflow.InterruptPlanRequired, 1, 0, segment)
				in := pending.PlannerInput
				if in == nil || in.TaskID != req.TaskID || in.Requirement != req.Requirement ||
					in.PlanVersion != 1 || in.PreviousPlan != nil || pending.ReviewerInput != nil {
					t.Fatalf("external planner input = %+v", in)
				}
				result = run.resume(t, planReply("external plan"), nil)
				segment++
			}
			if tc.reviewer {
				pending := assertPause(t, result, workflow.InterruptReviewRequired, 1, 3, segment)
				in := pending.ReviewerInput
				if in == nil || in.TaskID != req.TaskID || in.Requirement != req.Requirement ||
					in.Plan.Version != 1 || !in.BuildResult.Simulated || !in.VerifyResult.Passed || !in.VerifyResult.Simulated ||
					pending.PlannerInput != nil {
					t.Fatalf("external reviewer input = %+v", in)
				}
				result = run.resume(t, reviewReply(workflow.ReviewDecisionApprove, ""), nil)
				segment++
			}
			assertExternalResult(t, result, workflow.StatusCompleted, 5, segment, "planner builder verifier reviewer finalize")
			if result.State.ReviewResult == nil || result.State.ReviewResult.Simulated == tc.reviewer ||
				result.State.ReviewResult.PlanVersion != 1 || result.RoleModes != req.RoleModes.WithDefaults() {
				t.Fatalf("result role metadata = %+v, review = %+v", result.RoleModes, result.State.ReviewResult)
			}
			if tc.planner && result.State.Plan.Summary != "external plan" {
				t.Fatalf("external plan was not accepted: %+v", result.State.Plan)
			}
			want := mockagent.Cursors{Planner: 1, Builder: 1, Verifier: 1, Reviewer: 1}
			if tc.planner {
				want.Planner = 0
			}
			if tc.reviewer {
				want.Reviewer = 0
			}
			if run.cursors != want {
				t.Fatalf("mock cursors = %+v, want %+v", run.cursors, want)
			}
		})
	}
}

func TestExternalRevisePreservesCursorsAndQuotas(t *testing.T) {
	req := externalRequest(true, true)
	req.Limits.MaxReviewReworks = 1
	config := mockagent.Config{
		Verifier: mockagent.AgentConfig{Calls: []mockagent.CallConfig{{Outcome: "fail"}, {Outcome: "pass"}}},
	}
	run, result := startCheckpointRun(t, req, config)
	assertPause(t, result, workflow.InterruptPlanRequired, 1, 0, 0)
	result = run.resume(t, planReply("initial plan"), nil)
	first := assertPause(t, result, workflow.InterruptReviewRequired, 1, 5, 1)
	if result.State.Quotas.VerifyReworkCount != 1 || run.cursors != (mockagent.Cursors{Builder: 2, Verifier: 2}) {
		t.Fatalf("state before revise = %+v, cursors = %+v", result.State.Quotas, run.cursors)
	}

	result = run.resume(t, reviewReply(workflow.ReviewDecisionRevise, "tighten the checks"), func(req *ResumeRequest) {
		req.State = workflow.State{TaskID: "stale-task", PlanVersion: 99}
	})
	second := assertPause(t, result, workflow.InterruptReviewRequired, 1, 8, 2)
	if first.InterruptID == second.InterruptID || result.State.TaskID != req.TaskID ||
		result.State.Quotas.VerifyReworkCount != 1 || result.State.Quotas.ReviewReworkCount != 1 || result.State.Quotas.ReworkCount != 2 ||
		run.cursors != (mockagent.Cursors{Builder: 3, Verifier: 3}) {
		t.Fatalf("restored rework state = %+v, cursors = %+v", result.State, run.cursors)
	}
	build := second.ReviewerInput.BuildResult
	if build.ExecutionMode != workflow.ExecutionModeReviewRework || build.Feedback != "tighten the checks" {
		t.Fatalf("external reviewer received wrong reworked build: %+v", build)
	}

	result = run.resume(t, reviewReply(workflow.ReviewDecisionRevise, "try another revision"), nil)
	assertExternalResult(t, result, workflow.StatusReviewReworkBudgetExhausted, 10, 3,
		"planner builder verifier builder verifier reviewer builder verifier reviewer finalize")
	if result.State.Quotas.ReviewReworkCount != 1 || run.cursors != (mockagent.Cursors{Builder: 3, Verifier: 3}) {
		t.Fatalf("exhausted review rework changed cursors or quotas: %+v, %+v", result.State.Quotas, run.cursors)
	}
}

func TestExternalReplanRestoresAuthoritativeState(t *testing.T) {
	req := externalRequest(true, true)
	req.Limits.MaxReplans = 1
	run, result := startCheckpointRun(t, req, mockagent.Config{})
	assertPause(t, result, workflow.InterruptPlanRequired, 1, 0, 0)
	result = run.resume(t, planReply("first plan"), nil)
	assertPause(t, result, workflow.InterruptReviewRequired, 1, 3, 1)
	result = run.resume(t, reviewReply(workflow.ReviewDecisionReplan, "choose a simpler approach"), nil)
	pending := assertPause(t, result, workflow.InterruptPlanRequired, 2, 4, 2)
	in := pending.PlannerInput
	if in == nil || in.PreviousPlan == nil || in.PreviousPlan.Version != 1 || in.PreviousPlan.Summary != "first plan" ||
		in.Feedback != "choose a simpler approach" || result.State.Quotas.ReplanCount != 1 ||
		len(result.State.PlanHistory) != 1 {
		t.Fatalf("replan input = %+v, state = %+v", in, result.State)
	}

	result = run.resume(t, planReply("second plan"), func(req *ResumeRequest) {
		req.State = workflow.State{TaskID: "stale-task", PlanVersion: 99}
	})
	pending = assertPause(t, result, workflow.InterruptReviewRequired, 2, 7, 3)
	if pending.ReviewerInput.BuildResult.ExecutionMode != workflow.ExecutionModeReplan ||
		pending.ReviewerInput.BuildResult.PlanVersion != 2 || pending.ReviewerInput.VerifyResult.PlanVersion != 2 ||
		result.State.ReviewResult != nil || result.State.Quotas.ReplanCount != 1 {
		t.Fatalf("unexpected state for plan v2: %+v", result.State)
	}
	result = run.resume(t, reviewReply(workflow.ReviewDecisionApprove, ""), nil)
	assertExternalResult(t, result, workflow.StatusCompleted, 9, 4,
		"planner builder verifier reviewer planner builder verifier reviewer finalize")
	history := result.State.PlanHistory
	if len(history) != 2 || history[0].Version != 1 || history[0].Summary != "first plan" ||
		history[1].Version != 2 || history[1].Summary != "second plan" || result.State.PlanVersion != 2 ||
		result.State.Quotas.ReplanCount != 1 || run.cursors != (mockagent.Cursors{Builder: 2, Verifier: 2}) {
		t.Fatalf("replan state = %+v, cursors = %+v", result.State, run.cursors)
	}
}

func TestCodeRollbackPreservesWorkflowCheckpoint(t *testing.T) {
	for _, target := range []string{"base", "cp-001"} {
		t.Run(target, func(t *testing.T) {
			req := externalRequest(true, true)
			req.Limits.MaxReplans = 1
			run, result := startCheckpointRun(t, req, mockagent.Config{})
			assertPause(t, result, workflow.InterruptPlanRequired, 1, 0, 0)
			manager := &codeManagerSpy{}
			run.codeManager = manager
			run.builder = executorBuilderFunc(func(_ context.Context, input workflow.BuilderInput) (workflow.BuilderOutput, error) {
				return workflow.BuilderOutput{
					PlanVersion: input.Plan.Version, ExecutionMode: input.ExecutionMode, Simulated: true,
					Observed: &workflow.ObservedSummary{StepID: fmt.Sprintf("step-%03d-stub", len(manager.checkpoints)+1)},
				}, nil
			})
			result = run.resume(t, planReply("first plan"), nil)
			in := assertPause(t, result, workflow.InterruptReviewRequired, 1, 3, 1).ReviewerInput
			if in.CodeCheckpoint == nil || in.CodeCheckpoint.ID != "cp-001" || in.CodeCheckpoint.StepID != "step-001-stub" ||
				in.CodeCheckpoint.ExecutionMode != workflow.ExecutionModeBuild {
				t.Fatalf("review did not receive the first Build checkpoint: %+v", in)
			}
			result = run.resume(t, reviewReply(workflow.ReviewDecisionRevise, "revise the build"), nil)
			in = assertPause(t, result, workflow.InterruptReviewRequired, 1, 6, 2).ReviewerInput
			if in.CodeCheckpoint == nil || in.CodeCheckpoint.ID != "cp-002" || in.CodeCheckpoint.ExecutionMode != workflow.ExecutionModeReviewRework {
				t.Fatalf("review did not receive the revision checkpoint: %+v", in)
			}

			rollback := reviewReply(workflow.ReviewDecisionReplan, "choose a simpler approach")
			rollback.RollbackTo = target
			result = run.resume(t, rollback, func(req *ResumeRequest) {
				req.State = workflow.State{TaskID: "stale-task", PlanVersion: 99}
			})
			pending := assertPause(t, result, workflow.InterruptPlanRequired, 2, 7, 3)
			if result.State.PlanVersion != 1 || len(result.State.PlanHistory) != 1 ||
				result.State.PlanHistory[0].Summary != "first plan" || result.State.Quotas.ReplanCount != 1 ||
				result.State.Quotas.ReviewReworkCount != 1 || pending.PlannerInput.Feedback != "choose a simpler approach" ||
				!slices.Equal(manager.rollbacks, []string{target + "@1"}) {
				t.Fatalf("rollback changed orchestration history: %+v, rollback calls %v", result.State, manager.rollbacks)
			}
			checkpoint := result.State.CodeCheckpoint
			if target == "base" && checkpoint != nil || target == "cp-001" && (checkpoint == nil || checkpoint.ID != "cp-001") {
				t.Fatalf("rollback target %s gave code checkpoint %+v", target, checkpoint)
			}

			result = run.resume(t, planReply("second plan"), nil)
			in = assertPause(t, result, workflow.InterruptReviewRequired, 2, 10, 4).ReviewerInput
			if in.CodeCheckpoint == nil || in.CodeCheckpoint.ID != "cp-003" || in.CodeCheckpoint.PlanVersion != 2 ||
				in.CodeCheckpoint.ExecutionMode != workflow.ExecutionModeReplan {
				t.Fatalf("replan review checkpoint = %+v", in.CodeCheckpoint)
			}
			result = run.resume(t, reviewReply(workflow.ReviewDecisionApprove, ""), nil)
			assertExternalResult(t, result, workflow.StatusCompleted, 12, 5,
				"planner builder verifier reviewer builder verifier reviewer planner builder verifier reviewer finalize")
			if result.State.PlanVersion != 2 || len(result.State.PlanHistory) != 2 || result.State.Quotas.ReplanCount != 1 ||
				result.Delivery == nil || !reflect.DeepEqual(result.State.Delivery, result.Delivery) || result.Delivery.CodeVerified ||
				result.Delivery.VerificationMode != workflow.RoleModeMock || result.Delivery.FinalCommit != "cp-003" || manager.finalized != 1 {
				t.Fatalf("completion lost workflow or delivery state: %+v", result)
			}
		})
	}
}

func TestGitStateViolationStopsBuild(t *testing.T) {
	violation := testCodedError{errors.New("managed Git state changed"), "git_state_violation"}
	for _, phase := range []string{"before", "after", "after failure"} {
		t.Run(phase, func(t *testing.T) {
			manager := &codeManagerSpy{}
			switch phase {
			case "before":
				manager.beforeErr = violation
			case "after":
				manager.afterErr = violation
			case "after failure":
				manager.failedErr = violation
			}
			components, _, err := mockagent.NewComponentsWithCursors(mockagent.Config{}, mockagent.Cursors{})
			if err != nil {
				t.Fatal(err)
			}
			components.CodeManager = manager
			called := false
			components.Builder = executorBuilderFunc(func(_ context.Context, _ workflow.BuilderInput) (workflow.BuilderOutput, error) {
				called = true
				if phase == "after failure" {
					return workflow.BuilderOutput{}, errors.New("Builder exited with an error")
				}
				return workflow.BuilderOutput{}, nil
			})
			got := makeEngine(t).Run(t.Context(), request(), components, nil)
			checkResult(t, got, workflow.StatusFailed, "planner builder")
			if got.Error.Code != "git_state_violation" || got.Error.Node != builderNode ||
				called != (phase != "before") || got.State.CodeCheckpoint != nil || manager.finalized != 0 {
				t.Fatalf("Git violation did not stop the workflow at the Builder: %+v", got)
			}
		})
	}
}

type codeManagerSpy struct {
	beforeErr, afterErr, failedErr error
	checkpoints                    []*workflow.CodeCheckpoint
	rollbacks                      []string
	finalized                      int
}

func (m *codeManagerSpy) BeforeBuild(context.Context) error { return m.beforeErr }

func (m *codeManagerSpy) CheckFailedBuild(context.Context) error { return m.failedErr }

func (m *codeManagerSpy) AfterBuild(_ context.Context, version int, mode workflow.ExecutionMode, stepID string) (*workflow.CodeCheckpoint, error) {
	if m.afterErr != nil {
		return nil, m.afterErr
	}
	checkpoint := &workflow.CodeCheckpoint{
		ID: fmt.Sprintf("cp-%03d", len(m.checkpoints)+1), PlanVersion: version,
		ExecutionMode: mode, StepID: stepID, DiffStat: workflow.DiffStat{Files: []string{"example.go"}},
	}
	m.checkpoints = append(m.checkpoints, checkpoint)
	return checkpoint, nil
}

func (m *codeManagerSpy) Rollback(_ context.Context, target string, version int) (*workflow.CodeCheckpoint, error) {
	m.rollbacks = append(m.rollbacks, fmt.Sprintf("%s@%d", target, version))
	if target == "base" {
		return nil, nil
	}
	for _, checkpoint := range m.checkpoints {
		if checkpoint.ID == target {
			return checkpoint, nil
		}
	}
	return nil, fmt.Errorf("unknown rollback target %q", target)
}

func (m *codeManagerSpy) FinalizeDelivery(_ context.Context, state workflow.State) (*workflow.DeliverySummary, error) {
	m.finalized++
	return &workflow.DeliverySummary{
		Branch: "csm/external-run", FinalCommit: state.CodeCheckpoint.ID, WorktreeClean: true, VerificationMode: workflow.RoleModeMock,
	}, nil
}

func TestExternalAbort(t *testing.T) {
	for _, tc := range []struct {
		node    string
		kind    workflow.InterruptKind
		version int
		count   int
		nodes   string
	}{
		{plannerNode, workflow.InterruptPlanRequired, 1, 0, ""},
		{reviewerNode, workflow.InterruptReviewRequired, 1, 3, "planner builder verifier"},
	} {
		t.Run(tc.node, func(t *testing.T) {
			run, result := startCheckpointRun(t, externalRequest(tc.node == plannerNode, tc.node == reviewerNode), mockagent.Config{})
			assertPause(t, result, tc.kind, tc.version, tc.count, 0)
			state, cursors := result.State, run.cursors
			result = run.resume(t, workflow.ResumePayload{Abort: true, AbortReason: "External agent stopped the run."}, nil)
			assertExternalResult(t, result, workflow.StatusAborted, tc.count, 1, tc.nodes)
			wantError := &workflow.ErrorInfo{Code: "aborted", Message: "External agent stopped the run.", Node: tc.node}
			if !reflect.DeepEqual(result.Error, wantError) || run.cursors != cursors {
				t.Fatalf("abort error = %+v, cursors = %+v", result.Error, run.cursors)
			}
			state.Status, state.Error = workflow.StatusAborted, wantError
			if !reflect.DeepEqual(state, result.State) {
				t.Fatalf("abort mutated business state: %+v, want %+v", result.State, state)
			}
		})
	}
}

func TestExternalMaxStepsAcrossResumes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		limit     int
		revise    bool
		exhausted bool
		steps     int
		status    workflow.Status
		nodes     string
	}{
		{"exact five", 5, false, false, 5, workflow.StatusCompleted, "planner builder verifier reviewer finalize"},
		{"four stops before finalize", 4, false, false, 4, workflow.StatusMaxStepsExceeded, "planner builder verifier reviewer"},
		{"zero remaining", 5, false, true, 3, workflow.StatusMaxStepsExceeded, "planner builder verifier"},
		{"repeated resumes share one limit", 7, true, false, 7, workflow.StatusMaxStepsExceeded, "planner builder verifier reviewer builder verifier reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := externalRequest(true, true)
			req.Limits.MaxSteps = tc.limit
			run, result := startCheckpointRun(t, req, mockagent.Config{})
			assertPause(t, result, workflow.InterruptPlanRequired, 1, 0, 0)
			result = run.resume(t, planReply("limit test"), nil)
			assertPause(t, result, workflow.InterruptReviewRequired, 1, 3, 1)
			segment := 2
			if tc.revise {
				result = run.resume(t, reviewReply(workflow.ReviewDecisionRevise, "revise once"), nil)
				assertPause(t, result, workflow.InterruptReviewRequired, 1, 6, 2)
				segment++
			}
			prior := result
			result = run.resume(t, reviewReply(workflow.ReviewDecisionApprove, ""), func(req *ResumeRequest) {
				if tc.exhausted {
					req.Limits.MaxSteps = req.Trace.CompletedSteps
				}
			})
			assertExternalResult(t, result, tc.status, tc.steps, segment, tc.nodes)
			if tc.status == workflow.StatusMaxStepsExceeded && (result.Error == nil || result.Error.Code != "max_steps_exceeded") {
				t.Fatalf("step limit error = %+v", result.Error)
			}
			if tc.exhausted && !slices.Equal(result.Trace.NodeSequence, prior.Trace.NodeSequence) {
				t.Fatalf("zero remaining steps allowed a node start: %v", result.Trace.NodeSequence)
			}
		})
	}
}

func TestExternalResumeFailsIfCheckpointIsMissing(t *testing.T) {
	req := externalRequest(false, true)
	_, paused := startCheckpointRun(t, req, mockagent.Config{})
	pending := assertPause(t, paused, workflow.InterruptReviewRequired, 1, 3, 0)
	emptyStore, err := storage.New(t.TempDir(), GraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngineWithStore(t.Context(), emptyStore.BlobStore())
	if err != nil {
		t.Fatal(err)
	}
	payload := reviewReply(workflow.ReviewDecisionApprove, "")
	payload.InterruptID = pending.InterruptID
	result := engine.Resume(t.Context(), ResumeRequest{
		RunID: req.RunID, RoleModes: req.RoleModes, Limits: req.Limits,
		State: paused.State, Trace: paused.Trace, Pending: *pending, Payload: payload,
	}, preset(t, "happy_path"), nil)
	assertExternalResult(t, result, workflow.StatusFailed, 3, 1, "planner builder verifier")
	if result.Error == nil || !strings.Contains(result.Error.Message, "checkpoint for run") ||
		!slices.Equal(paused.Trace.NodeSequence, result.Trace.NodeSequence) {
		t.Fatalf("missing checkpoint did not fail before node execution: %+v", result)
	}
}

func TestExternalNodeReinterruptsWithoutResumeData(t *testing.T) {
	req := externalRequest(false, true)
	run, paused := startCheckpointRun(t, req, mockagent.Config{})
	pending := assertPause(t, paused, workflow.InterruptReviewRequired, 1, 3, 0)
	lock, err := run.store.LockRun(req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := run.store.MarkRunning(req.RunID); err != nil {
		t.Fatal(err)
	}
	components, cursors := run.components(t, run.config, run.cursors)
	trace := newResumeTraceCollector(paused.Trace, 1, nil)
	trace.record(workflow.TraceEvent{
		Type: workflow.TraceResumed, Status: workflow.StatusRunning, InterruptID: pending.InterruptID,
	})
	// Exercise Eino's rerun directly without installing ResumeWithData.
	result := run.engine(t).invoke(t.Context(), &runData{
		id: req.RunID, modes: req.RoleModes.WithDefaults(), state: paused.State,
		components: components, trace: trace, resumeCount: 1,
	}, req.Limits.MaxSteps-paused.Trace.CompletedSteps, compose.WithCheckPointID(req.RunID))
	next := assertPause(t, result, workflow.InterruptReviewRequired, 1, 3, 1)
	if next.InterruptID == pending.InterruptID || !reflect.DeepEqual(next.ReviewerInput, pending.ReviewerInput) ||
		!reflect.DeepEqual(result.State, paused.State) || cursors() != run.cursors {
		t.Fatalf("rerun without data consumed work or changed state: %+v", result)
	}
	run.save(t, result, cursors())
}

type checkpointRun struct {
	store       *storage.Store
	req         workflow.RunRequest
	config      mockagent.Config
	cursors     mockagent.Cursors
	builder     workflow.Builder
	codeManager workflow.CodeManager
}

func startCheckpointRun(t *testing.T, req workflow.RunRequest, config mockagent.Config, builder ...workflow.Builder) (*checkpointRun, workflow.RunResult) {
	t.Helper()
	store, err := storage.New(t.TempDir(), GraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun(req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	run := &checkpointRun{store: store, req: req, config: config}
	if len(builder) > 0 {
		run.builder = builder[0]
	}
	components, cursors := run.components(t, config, mockagent.Cursors{})
	result := run.engine(t).Run(t.Context(), req, components, nil)
	run.save(t, result, cursors())
	return run, result
}

func (run *checkpointRun) resume(t *testing.T, payload workflow.ResumePayload, customize func(*ResumeRequest)) workflow.RunResult {
	t.Helper()
	lock, err := run.store.LockRun(run.req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	prior, err := run.store.ValidateForResume(run.req.RunID, GraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	meta := prior.Metadata
	payload.InterruptID = meta.PendingInterrupt.InterruptID
	req := ResumeRequest{
		RunID: meta.RunID, RoleModes: meta.RoleModes, Limits: meta.Limits, ResumeCount: meta.ResumeCount,
		Trace: prior.Trace, State: meta.StateSnapshot, Pending: *meta.PendingInterrupt, Payload: payload,
		ExecutorSelection: meta.ExecutorSelection,
	}
	if customize != nil {
		customize(&req)
	}
	components, cursors := run.components(t, meta.MockConfig, meta.MockCursors)
	if err := run.store.MarkRunning(meta.RunID); err != nil {
		t.Fatal(err)
	}
	var diagnostic []workflow.TraceEvent
	result := run.engine(t).Resume(t.Context(), req, components, func(event workflow.TraceEvent) {
		diagnostic = append(diagnostic, event)
	})
	last := len(prior.Trace.Events)
	if len(result.Trace.Events) <= last || !reflect.DeepEqual(result.Trace.Events[:last], prior.Trace.Events) ||
		!reflect.DeepEqual(result.Trace.Events[last:], diagnostic) {
		t.Fatalf("resume did not preserve prior trace and emit only new events: %+v", result)
	}
	run.save(t, result, cursors())
	return result
}

func (run *checkpointRun) components(t *testing.T, config mockagent.Config, cursors mockagent.Cursors) (workflow.Components, func() mockagent.Cursors) {
	t.Helper()
	components, snapshot, err := mockagent.NewComponentsWithCursors(config, cursors)
	if err != nil {
		t.Fatal(err)
	}
	if run.req.RoleModes.Planner == workflow.RoleModeExternal {
		components.Planner = nil
	}
	if run.req.RoleModes.Reviewer == workflow.RoleModeExternal {
		components.Reviewer = nil
	}
	if run.builder != nil {
		components.Builder = run.builder
	}
	components.CodeManager = run.codeManager
	return components, snapshot
}

func (run *checkpointRun) engine(t *testing.T) *Engine {
	t.Helper()
	engine, err := NewEngineWithStore(t.Context(), run.store.BlobStore())
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func (run *checkpointRun) save(t *testing.T, result workflow.RunResult, cursors mockagent.Cursors) {
	t.Helper()
	run.cursors = cursors
	meta := storage.RunMetadata{
		RunID: result.RunID, Status: result.Status, TaskID: result.TaskID, Requirement: run.req.Requirement,
		RoleModes: result.RoleModes, Limits: run.req.Limits, ResumeCount: result.ResumeCount,
		MockConfig: run.config, MockCursors: cursors, PendingInterrupt: result.Interrupt,
		ExecutorSelection: run.req.ExecutorSelection, Workspace: run.req.Workspace, BuilderPolicy: run.req.BuilderPolicy,
		BuilderConfig: run.req.BuilderConfig, BuilderAuth: run.req.BuilderAuth, BuilderResources: run.req.BuilderResources,
		StateSnapshot: result.State, Error: result.Error,
	}
	if err := run.store.Commit(meta, result.Trace); err != nil {
		t.Fatalf("commit run with status %q: %v (engine error: %+v)", result.Status, err, result.Error)
	}
}

func externalRequest(planner, reviewer bool) workflow.RunRequest {
	req := request()
	req.RunID = "external-run"
	if planner {
		req.RoleModes.Planner = workflow.RoleModeExternal
	}
	if reviewer {
		req.RoleModes.Reviewer = workflow.RoleModeExternal
	}
	return req
}

func planReply(summary string) workflow.ResumePayload {
	return workflow.ResumePayload{PlanOutput: &workflow.PlannerOutput{
		Plan:      workflow.Plan{Version: 99, Summary: summary, Steps: []string{"Implement the requirement."}},
		Simulated: true,
	}}
}

func reviewReply(decision workflow.ReviewDecision, feedback string) workflow.ResumePayload {
	return workflow.ResumePayload{ReviewOutput: &workflow.ReviewerOutput{
		PlanVersion: 99, Decision: decision, Summary: "External review.", Feedback: feedback, Simulated: true,
	}}
}

func assertPause(t *testing.T, result workflow.RunResult, kind workflow.InterruptKind, version, steps, segment int) *workflow.PendingInterrupt {
	t.Helper()
	if result.OK || result.Status != workflow.StatusInterrupted || result.State.Status != workflow.StatusInterrupted ||
		result.Interrupt == nil || result.Error != nil || result.State.Error != nil ||
		result.Interrupt.Kind != kind || result.Interrupt.PlanVersion != version || result.Interrupt.InterruptID == "" ||
		result.Trace.CompletedSteps != steps || result.ResumeCount != segment || !result.Trace.FinishedAt.IsZero() {
		t.Fatalf("unexpected pause at %s v%d: %+v", kind, version, result)
	}
	assertLifecycle(t, result)
	last := result.Trace.Events[len(result.Trace.Events)-1]
	if last.Type != workflow.TraceInterrupted || last.InterruptID != result.Interrupt.InterruptID ||
		last.Node != result.Interrupt.Node || last.PlanVersion != version {
		t.Fatalf("interrupt trace entry = %+v, pending = %+v", last, result.Interrupt)
	}
	return result.Interrupt
}

func assertExternalResult(t *testing.T, result workflow.RunResult, status workflow.Status, steps, segment int, nodes string) {
	t.Helper()
	if result.Status != status || result.State.Status != status || result.OK != (status == workflow.StatusCompleted) ||
		result.Interrupt != nil || result.Trace.CompletedSteps != steps || result.ResumeCount != segment ||
		!reflect.DeepEqual(result.Error, result.State.Error) {
		t.Fatalf("unexpected terminal result for %s: %+v", status, result)
	}
	finished := assertLifecycle(t, result)
	if !slices.Equal(finished, strings.Fields(nodes)) {
		t.Fatalf("completed nodes = %v, want %s", finished, nodes)
	}
}

func assertLifecycle(t *testing.T, result workflow.RunResult) []string {
	t.Helper()
	if result.ExecutorMode != "hybrid" || !result.Simulated || result.Disclaimer == "" || result.RunID == "" ||
		result.Trace.StartedAt.IsZero() || len(result.Trace.Events) == 0 {
		t.Fatalf("missing hybrid run metadata or trace: %+v", result)
	}
	var finished []string
	segment := 0
	pendingID := ""
	startRoutes := 0
	for i, event := range result.Trace.Events {
		if event.Type == workflow.TraceResumed {
			segment++
			if pendingID == "" || event.InterruptID != pendingID || event.Status != workflow.StatusRunning {
				t.Fatalf("resume event did not follow its interrupt: %+v", event)
			}
			pendingID = ""
		} else if pendingID != "" {
			t.Fatalf("unexpected event between interrupt and resume: %+v", event)
		}
		if event.Sequence != i+1 || event.Segment != segment {
			t.Fatalf("unordered trace event: %+v", event)
		}
		switch event.Type {
		case workflow.TraceInterrupted:
			if event.Status != workflow.StatusInterrupted || event.InterruptID == "" || event.Error != nil {
				t.Fatalf("interrupt event has invalid status, ID, or error: %+v", event)
			}
			pendingID = event.InterruptID
		case workflow.TraceNodeError:
			t.Fatalf("unexpected node error: %+v", event)
		case workflow.TraceNodeFinished:
			finished = append(finished, event.Node)
		case workflow.TraceRouteSelected:
			if event.FromNode == compose.START {
				startRoutes++
			}
		case workflow.TraceRunFinished:
			if i != len(result.Trace.Events)-1 || result.Status == workflow.StatusInterrupted ||
				event.Status != result.Status || !event.Timestamp.Equal(result.Trace.FinishedAt) {
				t.Fatalf("unexpected run_finished event: %+v", event)
			}
		}
	}
	last := result.Trace.Events[len(result.Trace.Events)-1]
	if startRoutes != 1 || (result.Status != workflow.StatusInterrupted && last.Type != workflow.TraceRunFinished) ||
		segment != result.ResumeCount || len(finished) != result.Trace.CompletedSteps {
		t.Fatalf("incomplete lifecycle or mismatched completed steps: %+v", result.Trace)
	}
	return finished
}

type executorBuilderFunc func(context.Context, workflow.BuilderInput) (workflow.BuilderOutput, error)

func (fn executorBuilderFunc) Build(ctx context.Context, input workflow.BuilderInput) (workflow.BuilderOutput, error) {
	return fn(ctx, input)
}

type testCodedError struct {
	error
	code string
}

func (e testCodedError) ErrorCode() string { return e.code }
func (e testCodedError) Unwrap() error     { return e.error }

type simulatedFixtureBuilder struct{ workflow.Builder }

func (simulatedFixtureBuilder) IsSimulated() bool { return true }

func TestBuilderExecutorDisclaimer(t *testing.T) {
	const realDisclaimer = "The Builder executor performs real code execution. The Mock Verifier provides simulated verification."
	const simulatedDisclaimer = "This run includes simulated agent work or verification."
	for _, tc := range []struct {
		name       string
		executor   string
		output     *workflow.BuilderOutput
		disclaimer string
	}{
		{"unselected", "", nil, simulatedDisclaimer},
		{"simulated selection", "scripted", nil, simulatedDisclaimer},
		{"real selection", "stub", nil, realDisclaimer},
		{"simulated output", "stub", &workflow.BuilderOutput{Simulated: true}, simulatedDisclaimer},
		{"real output", "scripted", &workflow.BuilderOutput{Executor: "stub"}, realDisclaimer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runData{
				modes: workflow.RoleModes{Builder: workflow.RoleModeExecutor}, builderExecutor: tc.executor,
				state: workflow.State{BuildResult: tc.output}, trace: &traceCollector{},
			}
			if tc.executor == "scripted" {
				run.components.Builder = simulatedFixtureBuilder{}
			}
			if got := run.result(nil).Disclaimer; got != tc.disclaimer {
				t.Fatalf("disclaimer = %q, want %q", got, tc.disclaimer)
			}
		})
	}
}

func TestBuilderErrorCodesInResultAndTrace(t *testing.T) {
	engine := makeEngine(t)
	for _, tc := range []struct {
		code   string
		status workflow.Status
		cause  error
	}{
		{"protocol_error", workflow.StatusFailed, nil},
		{"policy_unsupported", workflow.StatusFailed, nil},
		{"env_error", workflow.StatusFailed, nil},
		{"paused_limit", workflow.StatusFailed, nil},
		{"idle_timeout", workflow.StatusTimedOut, context.DeadlineExceeded},
		{"timed_out", workflow.StatusTimedOut, context.DeadlineExceeded},
		{"canceled", workflow.StatusCanceled, context.Canceled},
		{"lock_conflict", workflow.StatusFailed, nil},
		{"binary_not_found", workflow.StatusFailed, nil},
		{"execution_error", workflow.StatusFailed, nil},
	} {
		t.Run(tc.code, func(t *testing.T) {
			req := request()
			req.RoleModes.Builder = workflow.RoleModeExecutor
			req.ExecutorSelection.Builder = "stub"
			req.Workspace = t.TempDir()
			components := preset(t, "happy_path")
			components.Builder = executorBuilderFunc(func(context.Context, workflow.BuilderInput) (workflow.BuilderOutput, error) {
				cause := tc.cause
				if cause == nil {
					cause = errors.New("builder invocation failed")
				}
				return workflow.BuilderOutput{}, fmt.Errorf("builder: %w", testCodedError{code: tc.code, error: cause})
			})
			got := engine.Run(t.Context(), req, components, nil)
			if got.OK || got.Status != tc.status || got.State.Status != tc.status || got.ExecutorMode != "executor" ||
				got.Error == nil || got.Error.Code != tc.code || got.Error.Node != builderNode || got.State.BuildResult != nil {
				t.Fatalf("unexpected failed result: %+v", got)
			}
			count := 0
			for _, event := range got.Trace.Events {
				if event.Type == workflow.TraceNodeError {
					count++
					if event.Status != tc.status || !reflect.DeepEqual(event.Error, got.State.Error) {
						t.Fatalf("inconsistent node error: %+v / %+v", event, got.State.Error)
					}
				}
			}
			if count != 1 {
				t.Fatalf("got %d node error events, want 1", count)
			}
		})
	}
}

func TestBuilderSessionAndObservationsRoundTripCheckpoint(t *testing.T) {
	req := externalRequest(false, true)
	req.RoleModes.Builder = workflow.RoleModeExecutor
	req.ExecutorSelection.Builder = "stub"
	req.Workspace = t.TempDir()
	req.BuilderConfig = json.RawMessage(`{"mode":"offline"}`)
	req.BuilderAuth = workflow.AuthSelector{Mode: "env_var", EnvVar: "TEST_TOKEN"}
	const sessionID = "session-from-checkpoint"
	var calls int
	store, err := storage.New(t.TempDir(), GraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun(req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	run := &checkpointRun{store: store, req: req}
	run.save(t, workflow.RunResult{RunID: req.RunID, Status: workflow.StatusRunning, RoleModes: req.RoleModes}, mockagent.Cursors{})
	run.builder = executorBuilderFunc(func(_ context.Context, in workflow.BuilderInput) (workflow.BuilderOutput, error) {
		calls++
		action := workflow.SessionActionNew
		if calls == 2 {
			if in.Session.SessionID != sessionID || in.Session.EnvID != "env-001" || in.ExecutionMode != workflow.ExecutionModeReviewRework {
				t.Fatalf("resumed input lost its session or execution mode: %+v", in)
			}
			action = workflow.SessionActionContinue
		}
		step, err := store.AllocateStepForSession(req.RunID, req.ExecutorSelection.Builder, in.ExecutionMode, action, in.Session.EnvID)
		if err != nil {
			t.Fatalf("allocate checkpoint fixture session: %v", err)
		}
		if step.SessionEnvID != "env-001" {
			t.Fatalf("expected the resumed session environment to remain env-001, got %q", step.SessionEnvID)
		}
		return workflow.BuilderOutput{
			PlanVersion: in.Plan.Version, ExecutionMode: in.ExecutionMode, Summary: "simulated build", Simulated: true,
			Executor: "stub",
			Reported: &workflow.SelfReportedSummary{Unverified: true, Summary: "simulated build", FilesChanged: []string{"example.go"}},
			Observed: &workflow.ObservedSummary{
				StepID: step.StepID, Usage: workflow.TokenUsage{InputTokens: 8, CachedInputTokens: 2, OutputTokens: 3, TotalTokens: 11}, ArtifactDir: fmt.Sprintf("artifact-%03d", calls),
				SecurityBoundary: workflow.SecurityBoundary{WorkspacePath: req.Workspace, Notes: []string{"simulated"}},
				Session:          &workflow.SessionRef{Executor: "stub", SessionID: sessionID, EnvID: step.SessionEnvID, Action: action},
			},
		}, nil
	})
	components, cursors := run.components(t, mockagent.Config{}, mockagent.Cursors{})
	first := run.engine(t).Run(t.Context(), req, components, nil)
	run.save(t, first, cursors())
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	assertPause(t, first, workflow.InterruptReviewRequired, 1, 3, 0)
	next := run.resume(t, reviewReply(workflow.ReviewDecisionRevise, "revise"), func(req *ResumeRequest) {
		// Eino restores the authoritative session from its checkpoint.
		req.State.BuilderSession = &workflow.SessionRef{SessionID: "metadata-fallback", EnvID: "env-999"}
	})
	assertPause(t, next, workflow.InterruptReviewRequired, 1, 6, 1)
	done := run.resume(t, reviewReply(workflow.ReviewDecisionApprove, ""), nil)
	if done.Status != workflow.StatusCompleted || calls != 2 || done.State.BuilderSession == nil ||
		done.State.BuilderSession.SessionID != sessionID || done.State.BuilderSession.EnvID != "env-001" || done.State.BuilderSession.Action != workflow.SessionActionContinue ||
		!reflect.DeepEqual(done.State.BuildResult, next.State.BuildResult) ||
		done.State.BuildResult.Reported.FilesChanged[0] != "example.go" ||
		done.State.BuildResult.Observed.SecurityBoundary.Notes[0] != "simulated" ||
		done.State.BuildResult.Observed.StepID != "step-002-stub" || done.State.BuildResult.Observed.Usage.TotalTokens != 11 {
		t.Fatalf("executor metadata did not round-trip: calls=%d result=%+v", calls, done)
	}
	snapshot, err := run.store.LoadStatus(req.RunID)
	if err != nil || !reflect.DeepEqual(snapshot.Metadata.BuilderSession, done.State.BuilderSession) ||
		snapshot.Metadata.BuilderAuth != req.BuilderAuth || snapshot.Metadata.BuilderSnapshotSHA256 == "" {
		t.Fatalf("session not saved to run metadata: %+v, %v", snapshot.Metadata, err)
	}
}

func TestFailureDiagnosticsRoundTripEinoCheckpoint(t *testing.T) {
	store, err := storage.New(t.TempDir(), GraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun("diag")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	want := workflow.State{
		BuildResult: &workflow.BuilderOutput{Observed: &workflow.ObservedSummary{Usage: workflow.TokenUsage{
			InputTokens: 13, CachedInputTokens: 5, OutputTokens: 4, TotalTokens: 17,
		}}},
		Error: &workflow.ErrorInfo{Code: "execution_error", Node: builderNode, Diagnostics: &workflow.FailureDiagnostics{
			StepID: "step-002-stub", ExitCode: 44, StderrTail: "redacted diagnostic",
			ArtifactDir: "artifact", StderrLog: "artifact/stderr.log", Usage: workflow.TokenUsage{TotalTokens: 3},
			Session: &workflow.SessionRef{Executor: "stub", SessionID: "interrupted-thread"},
		}},
	}
	build := func(initial workflow.State) compose.Runnable[graphSignal, workflow.State] {
		t.Helper()
		graph := compose.NewGraph[graphSignal, workflow.State](compose.WithGenLocalState(func(context.Context) *workflow.State {
			return new(initial.Clone())
		}))
		if err := graph.AddLambdaNode("checkpoint", compose.InvokableLambda(func(ctx context.Context, _ graphSignal) (workflow.State, error) {
			var out workflow.State
			err := compose.ProcessState(ctx, func(_ context.Context, state *workflow.State) error {
				out = state.Clone()
				return nil
			})
			return out, err
		})); err != nil {
			t.Fatal(err)
		}
		if err := graph.AddEdge(compose.START, "checkpoint"); err != nil {
			t.Fatal(err)
		}
		if err := graph.AddEdge("checkpoint", compose.END); err != nil {
			t.Fatal(err)
		}
		runnable, err := graph.Compile(t.Context(), compose.WithCheckPointStore(store.BlobStore()), compose.WithInterruptBeforeNodes([]string{"checkpoint"}))
		if err != nil {
			t.Fatal(err)
		}
		return runnable
	}
	_, err = build(want).Invoke(t.Context(), graphSignal{}, compose.WithWriteToCheckPointID("diag"))
	if _, interrupted := compose.ExtractInterruptInfo(err); !interrupted {
		t.Fatalf("graph did not checkpoint: %v", err)
	}
	got, err := build(workflow.State{}).Invoke(t.Context(), graphSignal{}, compose.WithCheckPointID("diag"))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Eino lost usage or diagnostics: %+v (%v)", got, err)
	}
}

type commandVerifierFixture func(context.Context, workflow.VerifierInput) (workflow.VerifierOutput, error)

func (f commandVerifierFixture) Verify(ctx context.Context, input workflow.VerifierInput) (workflow.VerifierOutput, error) {
	return f(ctx, input)
}

type verificationFailure string

func (e verificationFailure) Error() string     { return string(e) }
func (e verificationFailure) ErrorCode() string { return string(e) }

func TestCommandVerifierNonRepairableErrorsRetainCodes(t *testing.T) {
	for _, code := range []verificationFailure{
		"verification_worktree_mutated", "verification_env_error", "verification_commands_missing", "verification_integrity_error", "canceled",
	} {
		t.Run(string(code), func(t *testing.T) {
			req := request()
			req.RoleModes.Verifier = workflow.RoleModeCommand
			components := preset(t, "happy_path")
			components.Verifier = commandVerifierFixture(func(context.Context, workflow.VerifierInput) (workflow.VerifierOutput, error) {
				return workflow.VerifierOutput{Passed: true}, code
			})
			got := makeEngine(t).Run(t.Context(), req, components, nil)
			wantStatus := workflow.StatusFailed
			if code == "canceled" {
				wantStatus = workflow.StatusCanceled
			}
			checkResult(t, got, wantStatus, "planner builder verifier")
			if got.Error == nil || got.Error.Code != code.ErrorCode() || got.Error.Node != verifierNode ||
				got.State.VerifyResult != nil || got.State.Quotas.VerifyReworkCount != 0 {
				t.Fatalf("unexpected verification termination: %+v", got)
			}
		})
	}
}

func TestCommandVerifierRepairAndDeliveryGate(t *testing.T) {
	req := request()
	req.RoleModes.Verifier = workflow.RoleModeCommand
	components := preset(t, "happy_path")
	manager := &commandDeliveryFixture{}
	components.CodeManager = manager
	calls := 0
	components.Verifier = commandVerifierFixture(func(_ context.Context, input workflow.VerifierInput) (workflow.VerifierOutput, error) {
		calls++
		if input.CodeCheckpoint == nil || input.CodeCheckpoint.ID != fmt.Sprintf("cp-%03d", calls) {
			t.Fatalf("verification did not receive the current checkpoint: %+v", input.CodeCheckpoint)
		}
		if calls == 1 {
			return workflow.VerifierOutput{Feedback: "observed command failure", Report: &workflow.VerificationReport{FailureKind: "command_failed"}}, nil
		}
		if input.BuildResult.ExecutionMode != workflow.ExecutionModeVerifyRework || input.BuildResult.Feedback != "observed command failure" {
			t.Fatalf("unexpected repair build: %+v", input.BuildResult)
		}
		return workflow.VerifierOutput{PlanVersion: input.Plan.Version, Passed: true, Report: &workflow.VerificationReport{Passed: true}}, nil
	})
	got := makeEngine(t).Run(t.Context(), req, components, nil)
	checkResult(t, got, workflow.StatusFailed, "planner builder verifier builder verifier reviewer finalize")
	if calls != 2 || got.State.Quotas.VerifyReworkCount != 1 || got.Delivery != nil || got.Error == nil ||
		got.Error.Code != "unverified_delivery" || got.Error.Node != finalizeNode || got.State.CodeCheckpoint == nil || got.State.CodeCheckpoint.ID != "cp-002" {
		t.Fatalf("delivery gate did not fail closed: %+v", got)
	}
}

type commandDeliveryFixture struct{ codeManagerSpy }

func (f *commandDeliveryFixture) FinalizeDelivery(_ context.Context, state workflow.State) (*workflow.DeliverySummary, error) {
	// A manager receives a clone of the graph state.
	state.CodeCheckpoint.ID = "changed"
	return nil, verificationFailure("unverified_delivery")
}

type scriptedBuilderFault struct {
	testCodedError
	category    workflow.FaultCategory
	diagnostics workflow.FailureDiagnostics
}

func (e scriptedBuilderFault) FaultCategory() workflow.FaultCategory { return e.category }
func (e scriptedBuilderFault) FailureDiagnostics() *workflow.FailureDiagnostics {
	return &e.diagnostics
}

type retryCodeManager struct {
	requests []workflow.FailedBuildRequest
}

func (*retryCodeManager) BeforeBuild(context.Context) error { return nil }
func (*retryCodeManager) AfterBuild(context.Context, int, workflow.ExecutionMode, string) (*workflow.CodeCheckpoint, error) {
	return nil, nil
}
func (*retryCodeManager) Rollback(context.Context, string, int) (*workflow.CodeCheckpoint, error) {
	return nil, errors.New("unexpected code checkpoint rollback")
}
func (*retryCodeManager) FinalizeDelivery(context.Context, workflow.State) (*workflow.DeliverySummary, error) {
	return nil, nil
}
func (m *retryCodeManager) HandleFailedBuild(_ context.Context, req workflow.FailedBuildRequest) (*workflow.FailedAttemptRecord, error) {
	m.requests = append(m.requests, req)
	req.Record.WorktreeRolledBack = req.Rollback
	return &req.Record, nil
}

func TestBuilderRetryBudgetsAndStepLimit(t *testing.T) {
	engine := makeEngine(t)
	for _, tc := range []struct {
		name, code                     string
		category                       workflow.FaultCategory
		status                         workflow.Status
		failures, retryCount, maxSteps int
	}{
		{"env success", "env_error", workflow.FaultEnvTransient, workflow.StatusCompleted, 1, 1, 64},
		{"env exhausted", "env_error", workflow.FaultEnvTransient, workflow.StatusEnvRetryBudgetExhausted, 2, 1, 64},
		{"protocol success", "protocol_error", workflow.FaultProtocol, workflow.StatusCompleted, 1, 1, 64},
		{"protocol exhausted", "protocol_error", workflow.FaultProtocol, workflow.StatusProtocolRetryBudgetExhausted, 2, 1, 64},
		{"permanent", "env_error", workflow.FaultNonRetryable, workflow.StatusFailed, 1, 0, 64},
		{"step limit", "protocol_error", workflow.FaultProtocol, workflow.StatusMaxStepsExceeded, 1, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request()
			req.RoleModes.Builder = workflow.RoleModeExecutor
			req.ExecutorSelection.Builder = "stub"
			req.WorkspaceMode, req.Workspace = workflow.WorkspaceModeWorktree, t.TempDir()
			req.Limits.MaxEnvRetries, req.Limits.MaxProtocolRetries, req.Limits.MaxSteps = 1, 1, tc.maxSteps
			components := preset(t, "happy_path")
			original := components.Builder
			manager := &retryCodeManager{}
			components.CodeManager = manager
			calls := 0
			components.Builder = executorBuilderFunc(func(ctx context.Context, input workflow.BuilderInput) (workflow.BuilderOutput, error) {
				calls++
				if input.ForceNewSession != (calls > 1) || (input.RetryHint != "") != (calls > 1 && tc.category == workflow.FaultProtocol) {
					t.Errorf("attempt %d used unexpected Builder input: %+v", calls, input)
				}
				if calls <= tc.failures {
					return workflow.BuilderOutput{}, scriptedBuilderFault{
						testCodedError: testCodedError{error: errors.New("scripted Builder failure"), code: tc.code},
						category:       tc.category, diagnostics: workflow.FailureDiagnostics{StepID: fmt.Sprintf("step-%03d-stub", calls)},
					}
				}
				return original.Build(ctx, input)
			})
			got := engine.Run(t.Context(), req, components, nil)
			q := got.State.Quotas
			if got.Status != tc.status || calls != tc.retryCount+1 || q.EnvRetryCount+q.ProtocolRetryCount != tc.retryCount ||
				q.VerifyReworkCount != 0 || q.ReviewReworkCount != 0 || q.ReplanCount != 0 ||
				len(manager.requests) != tc.failures {
				t.Fatalf("unexpected attempts or budgets: %d calls, %+v", calls, got)
			}
			for i, outcome := range manager.requests {
				if outcome.Rollback != (i < tc.retryCount) || outcome.Record.FailureCategory != tc.category {
					t.Errorf("unexpected failed-build request: %+v", outcome)
				}
			}
		})
	}
}
