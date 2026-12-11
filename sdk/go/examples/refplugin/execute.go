package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
	"github.com/GilbertXD/CSM/sdk/go/resources"
)

type targetInput struct {
	Prompt        string
	Session       cepp.SessionRef
	NativeAmbient bool
}

func (r reference) Execute(ctx context.Context, p cepp.ExecuteRunParams, emitter *plugin.EventEmitter) (cepp.ExecuteRunResult, error) {
	report := &cepp.ExecutionReport{}
	fail := func(detail *cepp.ErrorDetail) (cepp.ExecuteRunResult, error) {
		return cepp.ExecuteRunResult{OK: new(false), ErrorDetail: *detail, Reported: report}, nil
	}
	if detail := policyFailure(p.Policy); detail != nil {
		return fail(detail)
	}
	if p.RequireOutputSchema || len(p.OutputSchema) != 0 {
		return fail(&cepp.ErrorDetail{Outcome: cepp.OutcomePolicyUnsupported, FailureKind: cepp.FailurePolicyUnsupported, Message: "The reference target emits text output."})
	}
	cfg, err := decodeConfig(p.Config)
	if err != nil {
		return fail(blocked("Invalid reference executor configuration."))
	}
	binary, err := cfg.binary()
	if err != nil {
		return fail(&cepp.ErrorDetail{Outcome: cepp.OutcomeBlocked, FailureKind: cepp.FailureBinaryNotFound, Message: "Reference CLI is unavailable."})
	}
	dirs := []string{p.Workspace, p.Dirs.StepArtifactDir, p.Dirs.SessionDataDir}
	if p.Dirs.InstanceConfigDir != "" {
		dirs = append(dirs, p.Dirs.InstanceConfigDir)
	}
	if err := isolation.ValidateNonOverlappingDirs(dirs...); err != nil {
		return fail(blocked("Execution directories overlap."))
	}
	snapshot, err := resources.LoadSnapshot(p.SystemInstruction, p.Resources)
	if err != nil {
		return fail(blocked("Could not verify managed resources."))
	}
	staged, err := resources.StageToSession(snapshot, p.Dirs.SessionDataDir, p.Workspace, p.Dirs.InstanceConfigDir, resources.StageLayout{})
	if err != nil {
		return fail(blocked("Could not stage managed resources."))
	}
	defer os.RemoveAll(staged.Dir)
	home := filepath.Join(p.Dirs.SessionDataDir, "home")
	if err := isolation.EnsurePrivateDir(home); err != nil {
		return fail(blocked("Could not prepare private target home."))
	}
	tmp, err := isolation.StepTempDir(p.Dirs.StepArtifactDir)
	if err != nil {
		return fail(blocked("Could not prepare private target temp directory."))
	}
	defer os.RemoveAll(tmp)
	env := make(map[string]string, len(p.LaunchEnv)+6)
	for name, value := range p.LaunchEnv {
		if err := isolation.ValidateEnvVar(name, "REF_TARGET_TOKEN", "REF_TARGET_AUTH_FILE",
			"REF_INSTRUCTIONS", "REF_RULES", "REF_SKILLS", "REF_MCP"); err != nil {
			return fail(blocked("A launch environment variable conflicts with the target environment."))
		}
		env[name] = value
	}
	redactor, err := r.launchAuth(p, home, env)
	if err != nil {
		return fail(blocked("Could not prepare local authentication."))
	}
	emitter.SetRedactor(redactor)
	env["REF_INSTRUCTIONS"], env["REF_RULES"], env["REF_SKILLS"], env["REF_MCP"] =
		staged.InstructionsFile, staged.RulesDir, staged.SkillsDir, staged.MCPFile

	session := p.Session
	session.Executor = r.Metadata().Name
	switch session.Action {
	case "", cepp.SessionNew:
		session.Action, session.SessionID, session.RecoveryKey = cepp.SessionNew, rand.Text(), rand.Text()
	case cepp.SessionContinue:
		if session.SessionID == "" {
			return fail(blocked("Continuation requires a session ID."))
		}
		session.RecoveryKey = rand.Text()
	case cepp.SessionRecoverTurn:
		if session.SessionID == "" || session.RecoveryKey == "" {
			return fail(blocked("Recovery requires a session ID and turn key."))
		}
	default:
		return fail(blocked("Unsupported session action."))
	}
	session.RecoveryKind = "reference_turn"
	input, err := json.Marshal(targetInput{Prompt: p.Prompt, Session: session, NativeAmbient: p.Auth.Mode == cepp.AuthNativeAmbient})
	if err != nil {
		return cepp.ExecuteRunResult{}, err
	}
	const stdoutLog, stderrLog = "stdout.log", "stderr.log"
	stdout := filepath.Join(p.Dirs.StepArtifactDir, stdoutLog)
	stderr := filepath.Join(p.Dirs.StepArtifactDir, stderrLog)
	cli, err := plugin.RunCLI(ctx, plugin.RunCLIOptions{
		Path: binary, Args: []string{"--target"}, Dir: p.Workspace,
		Env: isolation.BuildMinimalEnv(home, tmp, env), Stdin: strings.NewReader(string(input)),
		Timeout: milliseconds(p.Policy.TimeoutMs), IdleTimeout: milliseconds(p.Policy.IdleTimeoutMs),
		SeparateProcessGroup: cfg.SeparateProcessGroup, Redactor: redactor,
		StdoutLogPath: stdout, StderrLogPath: stderr,
		OnLine: func(stream plugin.Stream, line string) {
			line = strings.ToValidUTF8(line, "\uFFFD")
			if stream == plugin.Stdout {
				_ = emitter.Progress(line)
			} else {
				_ = emitter.Log(line)
			}
		},
	})
	report.DurationMs = cli.Duration.Milliseconds()
	report.StdoutBytes, report.StderrBytes, report.StderrTruncated = cli.StdoutBytes, cli.StderrBytes, cli.StderrTruncated
	report.StderrTail = strings.ToValidUTF8(cli.StderrTail, "\uFFFD")
	if _, statErr := os.Stat(stdout); statErr == nil {
		report.Artifacts.StdoutLog = stdoutLog
	}
	if _, statErr := os.Stat(stderr); statErr == nil {
		report.Artifacts.StderrLog = stderrLog
	}
	if cli.ExitCode >= 0 {
		report.TargetExitCode = new(int64(cli.ExitCode))
	}
	if state, stateErr := readState(home); stateErr == nil && state.SessionID == session.SessionID {
		report.Session = &session
	}
	if err != nil {
		detail := cliFailure(err, report.StderrTail)
		return fail(&detail)
	}
	if report.Session == nil {
		return fail(blocked("Target did not record the reference session."))
	}
	return cepp.ExecuteRunResult{OK: new(true),
		ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone},
		Output:      &cepp.AgentOutput{Text: strings.ToValidUTF8(cli.StdoutTail, "\uFFFD")}, Reported: report}, nil
}

func cliFailure(err error, stderr string) cepp.ErrorDetail {
	detail := cepp.ErrorDetail{Outcome: cepp.OutcomeFailed, FailureKind: cepp.FailureExecutionError, Message: "Reference CLI failed."}
	var cancel plugin.Cancellation
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		detail.Outcome, detail.FailureKind, detail.Message = cepp.OutcomeTimedOut, cepp.FailureTimeout, "Reference CLI timed out."
	case errors.Is(err, plugin.ErrIdleTimeout):
		detail.Outcome, detail.FailureKind, detail.Message = cepp.OutcomeIdleTimedOut, cepp.FailureIdleTimeout, "Reference CLI stopped producing output."
	case errors.As(err, &cancel):
		switch cancel.Reason {
		case cepp.CancelTimeout:
			detail.Outcome, detail.FailureKind, detail.Message = cepp.OutcomeTimedOut, cepp.FailureTimeout, "Reference CLI timed out."
		case cepp.CancelIdleTimeout:
			detail.Outcome, detail.FailureKind, detail.Message = cepp.OutcomeIdleTimedOut, cepp.FailureIdleTimeout, "Reference CLI stopped producing output."
		default:
			detail.Outcome, detail.FailureKind, detail.Message = cepp.OutcomeCanceled, cepp.FailureCanceled, "Reference CLI canceled."
		}
	case errors.Is(err, context.Canceled):
		detail.Outcome, detail.FailureKind, detail.Message = cepp.OutcomeCanceled, cepp.FailureCanceled, "Reference CLI canceled."
	case strings.TrimSpace(stderr) != "":
		detail.Message = strings.TrimSpace(stderr)
	}
	return detail
}
