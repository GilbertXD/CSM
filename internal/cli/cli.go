package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Run executes a CLI command with explicit streams and returns its exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (len(args) == 1 && args[0] == "ping") {
		if _, err := fmt.Fprintln(stdout, `{"status":"ok","name":"CSM"}`); err != nil {
			fmt.Fprintf(stderr, "[MOCK] Write connectivity response: %q\n", err.Error())
			return 1
		}
		return 0
	}

	var result workflow.RunResult
	if args[0] == "run" {
		result = runWorkflow(ctx, args[1:], stderr)
	} else {
		result = cliFailure(workflow.RunRequest{}, "invalid_arguments",
			fmt.Errorf("expected csm ping or csm run, got %q", strings.Join(args, " ")), stderr)
	}
	if err := json.NewEncoder(stdout).Encode(result); err != nil {
		fmt.Fprintf(stderr, "[MOCK] Write workflow result: %q\n", err.Error())
		return 1
	}

	switch result.Status {
	case workflow.StatusCompleted:
		return 0
	case workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted, workflow.StatusMaxStepsExceeded:
		return 2
	case workflow.StatusTimedOut:
		return 124
	case workflow.StatusCanceled:
		return 130
	default:
		return 1
	}
}

func runWorkflow(ctx context.Context, args []string, stderr io.Writer) workflow.RunResult {
	req := workflow.RunRequest{Limits: workflow.DefaultRunLimits()}
	flags := flag.NewFlagSet("csm run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&req.Requirement, "task", "", "task requirement")
	flags.StringVar(&req.TaskID, "task-id", "", "task identifier")
	maxRework := flags.Int("max-rework", 0, "default for both rework limits")
	flags.IntVar(&req.Limits.MaxVerifyReworks, "max-verify-reworks", req.Limits.MaxVerifyReworks, "verification rework limit")
	flags.IntVar(&req.Limits.MaxReviewReworks, "max-review-reworks", req.Limits.MaxReviewReworks, "review rework limit")
	flags.IntVar(&req.Limits.MaxReplans, "max-replans", req.Limits.MaxReplans, "replan limit")
	flags.IntVar(&req.Limits.MaxSteps, "max-steps", req.Limits.MaxSteps, "graph step limit")
	timeout := flags.Duration("timeout", 0, "run timeout (zero disables the timeout)")
	scenario := flags.String("mock-scenario", "happy_path", "named mock scenario")
	configSource := flags.String("mock-config", "", "mock configuration JSON or file path")
	if err := flags.Parse(args); err != nil {
		return cliFailure(req, "invalid_arguments", err, stderr)
	}
	if flags.NArg() != 0 {
		return cliFailure(req, "invalid_arguments", fmt.Errorf("unexpected positional arguments %q", flags.Args()), stderr)
	}
	if flagWasSet(flags, "max-rework") {
		if *maxRework < 0 {
			return cliFailure(req, "invalid_arguments", errors.New("max-rework must be non-negative"), stderr)
		}
		if !flagWasSet(flags, "max-verify-reworks") {
			req.Limits.MaxVerifyReworks = *maxRework
		}
		if !flagWasSet(flags, "max-review-reworks") {
			req.Limits.MaxReviewReworks = *maxRework
		}
	}
	if *timeout < 0 {
		return cliFailure(req, "invalid_arguments", errors.New("timeout must be non-negative"), stderr)
	}
	if err := req.Validate(); err != nil {
		return cliFailure(req, "invalid_request", err, stderr)
	}
	config, err := mockConfig(*scenario, *configSource)
	if err != nil {
		return cliFailure(req, "invalid_mock_config", err, stderr)
	}
	components, err := mockagent.NewComponents(config)
	if err != nil {
		return cliFailure(req, "invalid_mock_config", err, stderr)
	}
	engine, err := orchestration.NewEngine(ctx)
	if err != nil {
		return cliFailure(req, "engine_setup", err, stderr)
	}

	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	return engine.Run(ctx, req, components, func(event workflow.TraceEvent) {
		logDiagnostic(stderr, event)
	})
}

func flagWasSet(flags *flag.FlagSet, name string) bool {
	found := false
	flags.Visit(func(option *flag.Flag) {
		if option.Name == name {
			found = true
		}
	})
	return found
}

func mockConfig(scenario, source string) (mockagent.Config, error) {
	if source == "" {
		return mockagent.Preset(scenario)
	}
	trimmed := strings.TrimSpace(source)
	if strings.HasPrefix(trimmed, "{") || json.Valid([]byte(trimmed)) {
		return mockagent.ParseConfig([]byte(trimmed))
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return mockagent.Config{}, fmt.Errorf("read mock config: %w", err)
	}
	return mockagent.ParseConfig(data)
}

func cliFailure(req workflow.RunRequest, code string, err error, stderr io.Writer) workflow.RunResult {
	now := time.Now()
	info := &workflow.ErrorInfo{Code: code, Message: err.Error()}
	event := workflow.TraceEvent{
		Sequence: 1, Timestamp: now, Type: workflow.TraceRunFinished,
		Status: workflow.StatusFailed, Summary: info.Message, Error: info,
	}
	logDiagnostic(stderr, event)
	return workflow.RunResult{
		Simulated: true, ExecutorMode: mockagent.ExecutorMode, Disclaimer: workflow.SimulatedRunDisclaimer,
		TaskID: req.TaskID, Status: workflow.StatusFailed, Error: info,
		State: workflow.State{
			TaskID: req.TaskID, Requirement: req.Requirement, Status: workflow.StatusFailed,
			ExecutionMode: workflow.ExecutionModeBuild, Error: info,
			Quotas: workflow.Quotas{
				MaxVerifyReworks: req.Limits.MaxVerifyReworks,
				MaxReviewReworks: req.Limits.MaxReviewReworks,
				MaxReplans:       req.Limits.MaxReplans,
			},
		},
		Trace: workflow.ExecutionTrace{
			StartedAt: now, FinishedAt: now, NodeSequence: []string{}, Events: []workflow.TraceEvent{event},
		},
	}
}

func logDiagnostic(stderr io.Writer, event workflow.TraceEvent) {
	switch event.Type {
	case workflow.TraceNodeStarted:
		fmt.Fprintf(stderr, "[MOCK] %s started\n", event.Node)
	case workflow.TraceNodeFinished:
		fmt.Fprintf(stderr, "[MOCK] %s finished (%d ms)\n", event.Node, event.DurationMs)
	case workflow.TraceRouteSelected:
		fmt.Fprintf(stderr, "[MOCK] %s -> %s\n", event.FromNode, event.ToNode)
	case workflow.TraceRunFinished:
		if event.Error != nil {
			fmt.Fprintf(stderr, "[MOCK] Run finished with %s (%d ms) %q\n", event.Status, event.DurationMs, event.Error.Message)
		} else {
			fmt.Fprintf(stderr, "[MOCK] Run finished with %s (%d ms)\n", event.Status, event.DurationMs)
		}
	}
}
