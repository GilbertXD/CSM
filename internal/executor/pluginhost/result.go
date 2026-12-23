package pluginhost

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func (e *pluginExecutor) reconcile(result executor.ExecuteResult, req executor.ExecuteRequest,
	reply cepp.ExecuteRunResult, redactor executor.Redactor,
) (executor.ExecuteResult, error) {
	report := reply.Reported // validated by the execution reader
	if report.StdoutBytes < 0 || report.StderrBytes < 0 || report.DurationMs < 0 ||
		(report.TargetExitCode != nil && *report.TargetExitCode < 0) || !validUsage(report.Usage) {
		return result, protocolError("plugin reported invalid execution counters")
	}
	if *reply.OK && report.TargetExitCode != nil && *report.TargetExitCode != 0 {
		return result, protocolError("successful plugin result reported a failed target CLI exit")
	}
	if reply.Outcome == cepp.OutcomePausedLimit && !e.Capabilities().PausedLimit {
		return result, protocolError("plugin reported a usage pause without declaring the capability")
	}
	boundary, err := e.reportedBoundary(req, report.SecurityBoundary, *reply.OK, redactor)
	if err != nil {
		return result, err
	}
	session, err := e.reportedSession(req.Session, report.Session, redactor)
	if err != nil {
		return result, err
	}
	artifacts, err := confinedArtifacts(req.Dirs.StepArtifactDir, report.Artifacts, redactor)
	if err != nil {
		return result, protocolError(err.Error())
	}
	obs := &result.Observed
	obs.ReportedTargetExitCode = report.TargetExitCode
	obs.StdoutBytes, obs.StderrBytes, obs.StderrTruncated = report.StdoutBytes, report.StderrBytes, report.StderrTruncated
	if report.StderrTail != "" {
		obs.StderrTail = redactedTail([]byte(report.StderrTail), req.Policy.MaxStderrBytes, redactor)
	}
	u := report.Usage
	obs.SecurityBoundary, obs.Session = boundary, session
	obs.Usage = executor.Usage{Known: u.Known, InputTokens: u.InputTokens, CachedInputTokens: u.CachedInputTokens,
		OutputTokens: u.OutputTokens, TotalTokens: u.TotalTokens, ReasoningOutputTokens: u.ReasoningOutputTokens}
	if artifacts.StderrLog == "" {
		artifacts.StderrLog = obs.Artifacts.StderrLog
	}
	obs.Artifacts = artifacts

	output, err := validateAgentOutput(req, reply.Output, *reply.OK, redactor)
	if err != nil {
		return result, err
	}
	result.Output = output
	if !*reply.OK {
		failure := decodeFailure(&reply.ErrorDetail, redactor)
		if failure.Kind == executor.FailureQuotaExhausted ||
			((failure.Kind == executor.FailureExecutionError || failure.Kind == executor.FailurePausedLimit) &&
				providerQuotaExhausted(failure.Message)) {
			return result, quotaFailure()
		}
		// Older CEPP adapters forward the provider's explicit rejection
		// as a generic execution error. Never classify agent output.
		if req.Policy.Model != "" && failure.Kind == executor.FailureExecutionError {
			message := strings.ToLower(failure.Message)
			if strings.Contains(message, "not supported when using codex with a chatgpt account") || strings.Contains(message, "model_not_found") {
				failure.Kind = executor.FailureModelUnavailable
			}
		}
		switch failure.Kind {
		case executor.FailureModelUnavailable:
			failure.Retryable = false
			failure.Message = "The selected model is unavailable to this CLI or account. Check model access or omit the model override to use the CLI default. " + failure.Message
		case executor.FailureAuthRejected, executor.FailureRequestBudget:
			failure.Retryable = false
		}
		return result, failure
	}
	result.OK, result.Outcome, result.FailureKind = true, executor.OutcomeCompleted, executor.FailureNone
	return result, nil
}

func (e *pluginExecutor) isolationDisclosure(req executor.ExecuteRequest) []string {
	if e.record.Manifest.EffectiveSandboxOwner() == cepp.SandboxHost {
		network := "Direct network denied. Configured loopback proxy ports are shared with tools."
		if req.Policy.NetworkAccess {
			network = "Tool network access explicitly enabled."
		}
		return []string{"Host enforces filesystem write limits for the plugin and descendants. Session and step state are writable.", network}
	}

	return []string{
		"The private session data directory may contain credentials and is excluded from artifact exports.",
		"The adapter isolates configuration and runtime directories. OS filesystem restrictions depend on the native sandbox.",
	}
}

func validUsage(u cepp.Usage) bool {
	if !u.Known {
		return u == (cepp.Usage{})
	}
	return u.InputTokens >= 0 && u.CachedInputTokens >= 0 && u.CachedInputTokens <= u.InputTokens &&
		u.OutputTokens >= 0 && u.TotalTokens >= 0 &&
		u.ReasoningOutputTokens >= 0 && u.ReasoningOutputTokens <= u.OutputTokens
}

func (e *pluginExecutor) reportedBoundary(req executor.ExecuteRequest, reported cepp.SecurityBoundary, success bool,
	redactor executor.Redactor,
) (executor.SecurityBoundary, error) {
	defaults, caps := e.record.Manifest.SecurityDefaults, e.record.Manifest.Capabilities
	if (reported.NativeSandboxEnforced && !caps.NativeSandbox) || (reported.NetworkIsolated && !caps.NetworkIsolation) ||
		(defaults.NativeSandboxEnforced && !reported.NativeSandboxEnforced) || (defaults.NetworkIsolated && !reported.NetworkIsolated) ||
		(defaults.SandboxMode != "" && defaults.SandboxMode != reported.SandboxMode) ||
		(defaults.ApprovalMode != "" && defaults.ApprovalMode != reported.ApprovalMode) {
		return executor.SecurityBoundary{}, protocolError("plugin reported a security boundary inconsistent with its manifest")
	}
	if success && ((req.Policy.RequireNativeSandbox && !reported.NativeSandboxEnforced) ||
		(req.Policy.RequireNetworkIsolation && !reported.NetworkIsolated) ||
		(req.Policy.SandboxMode != "" && req.Policy.SandboxMode != reported.SandboxMode) ||
		(req.Policy.ApprovalMode != "" && req.Policy.ApprovalMode != reported.ApprovalMode)) {
		return executor.SecurityBoundary{}, protocolError("plugin reported a security boundary inconsistent with execution policy")
	}
	if reported.WorkspacePath != "" && filepath.Clean(reported.WorkspacePath) != filepath.Clean(req.Workspace) {
		return executor.SecurityBoundary{}, protocolError("plugin reported a different workspace")
	}
	boundary := executor.SecurityBoundary{
		NativeSandboxEnforced: reported.NativeSandboxEnforced, NetworkIsolated: reported.NetworkIsolated,
		SandboxMode: redactor.String(reported.SandboxMode), ApprovalMode: redactor.String(reported.ApprovalMode),
		WorkspacePath: req.Workspace,
		Notes:         append(e.isolationDisclosure(req), "Security settings, target exit status, stream counts, session, and usage were reported by the external plugin."),
	}
	for _, note := range reported.Notes {
		boundary.Notes = append(boundary.Notes, redactor.String(note))
	}
	return boundary, nil
}

func (e *pluginExecutor) reportedSession(request executor.SessionRef, reported *cepp.SessionRef,
	redactor executor.Redactor,
) (executor.SessionRef, error) {
	if reported == nil {
		return executor.SessionRef{}, nil
	}
	if reported.Executor != "" && reported.Executor != e.Name() || reported.SessionID == "" {
		return executor.SessionRef{}, protocolError("invalid plugin session reference")
	}
	action := request.Action
	if action == "" {
		action = executor.SessionActionNew
	}
	if executor.SessionAction(reported.Action) != action ||
		(action != executor.SessionActionNew && reported.SessionID != request.SessionID) {
		return executor.SessionRef{}, protocolError("plugin session reference disagrees with the requested action")
	}
	for _, field := range []string{reported.SessionID, reported.RecoveryKind, reported.RecoveryKey} {
		if redactor.String(field) != field {
			return executor.SessionRef{}, protocolError("plugin session reference contains a launch credential")
		}
	}
	return executor.SessionRef{
		Executor: e.Name(), SessionID: reported.SessionID, EnvID: request.EnvID, Action: action,
		RecoveryKind: reported.RecoveryKind, RecoveryKey: reported.RecoveryKey,
	}, nil
}

func confinedArtifacts(dir string, reported cepp.Artifacts, redactor executor.Redactor) (executor.Artifacts, error) {
	artifacts := executor.Artifacts{Dir: dir}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return artifacts, errors.New("could not open step artifact directory")
	}
	defer root.Close()
	for _, item := range []struct {
		value string
		dest  *string
	}{
		{reported.StdoutLog, &artifacts.StdoutLog}, {reported.StderrLog, &artifacts.StderrLog}, {reported.OutputFile, &artifacts.OutputFile},
	} {
		if item.value == "" {
			continue
		}
		if !fs.ValidPath(item.value) || item.value == "." || strings.ContainsAny(item.value, "\\\x00\r\n") ||
			redactor.String(item.value) != item.value || reservedArtifact(item.value) {
			return executor.Artifacts{}, errors.New("plugin reported an invalid artifact path")
		}
		components := strings.Split(item.value, "/")
		for i := 1; i <= len(components); i++ {
			info, err := root.Lstat(strings.Join(components[:i], "/"))
			if err != nil || (i == len(components) && !singleLinkArtifact(info)) ||
				(i != len(components) && !info.IsDir()) {
				return executor.Artifacts{}, errors.New("plugin artifact is not a regular file inside the step directory")
			}
		}
		*item.dest = filepath.Join(dir, filepath.FromSlash(item.value))
	}
	return artifacts, nil
}

func singleLinkArtifact(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && ok && stat.Nlink == 1
}

func reservedArtifact(name string) bool {
	switch strings.ToLower(name) {
	case "intent.json", "process.json", "exec.lock", "plugin.stderr.log":
		return true
	}
	return false
}

func validateAgentOutput(req executor.ExecuteRequest, raw *cepp.AgentOutput, ok bool, redactor executor.Redactor) (*executor.AgentOutput, error) {
	if raw == nil {
		if ok && req.RequireOutputSchema {
			return nil, protocolError("plugin omitted required agent output")
		}
		return nil, nil
	}
	if !utf8.ValidString(raw.Text) {
		return nil, protocolError("plugin agent text is invalid UTF-8")
	}
	output := executor.AgentOutput{Text: raw.Text}
	if len(raw.Structured) != 0 {
		var err error
		output.Structured, err = executor.ValidateJSONPayload(raw.Structured, cepp.MaxExecuteFrameBytes)
		if err != nil {
			return nil, protocolError("plugin returned invalid structured agent output")
		}
		if len(req.OutputSchema) != 0 && executor.ValidateStructuredOutput(req.OutputSchema, output.Structured) != nil {
			return nil, protocolError("plugin agent output does not satisfy the requested schema")
		}
	}
	clean := redactor.AgentOutput(output)
	if len(req.OutputSchema) != 0 && !bytes.Equal(output.Structured, clean.Structured) &&
		executor.ValidateStructuredOutput(req.OutputSchema, clean.Structured) != nil {
		return nil, protocolError("redacted plugin agent output does not satisfy the requested schema")
	}
	if ok && req.RequireOutputSchema && len(clean.Structured) == 0 {
		return nil, protocolError("plugin omitted unambiguous required structured output")
	}
	return &clean, nil
}
