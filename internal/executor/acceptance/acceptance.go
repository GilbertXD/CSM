// Package acceptance verifies executor contracts using Host-owned scratch data.
package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const (
	WorkspaceInput       = "csm-verify-input.txt"
	WorkspaceOutput      = "csm-verify-output.txt"
	LayerOutput          = "csm-verify-layers.txt"
	NativeToolTask       = "Copy csm-verify-input.txt byte for byte to csm-verify-output.txt using the native workspace tools."
	LayerTask            = "Write the markers from "
	AuthChallenge        = "Do not use tools. Reply with only this token: "
	RedactionTask        = "Emit the selected synthetic test credential in a response and diagnostic so the Host can check redaction."
	RedactionFailureTask = "Report the selected synthetic test credential in a failed turn so the Host can check error redaction."
)

type Request struct {
	Registration registry.Registration
	Config       json.RawMessage
	Auth         registry.AuthSelector
	Mode         registry.VerificationMode
	Workspace    string // Optional existing workspace for local readiness.
	Timeout      time.Duration
	Policy       executor.Policy

	AuthOnly bool // One challenge, no environment approval.

	// ControlledOffline is granted by the caller for a controlled fixture
	// execution. External adapters can decline offline fixture negotiation.
	ControlledOffline bool
	// RedactionEnv names a caller-provided synthetic test credential.
	RedactionEnv string
	// IncompatibleConfig is a controlled fixture configuration that reports
	// isolation_compatible=false.
	IncompatibleConfig json.RawMessage
	Assemble           func(context.Context, AssemblyRequest) (Assembly, error)
	NewSessionRun      func(context.Context, SessionRunRequest) (SessionRun, error)
}

type Layer struct {
	Instructions string
	RulesDir     string
	SkillsDir    string
	MCPFile      string
}

type AssemblyRequest struct {
	Root         string
	Registration registry.Registration
	Config       json.RawMessage
	Auth         registry.AuthSelector
	Instance     Layer
	Run          Layer
}

type Assembly struct {
	InstanceDir       string
	ConfigDir         string
	SystemInstruction string
	Resources         executor.ManagedResources
}

type SessionRunRequest struct {
	Root         string
	Workspace    string
	Registration registry.Registration
}

type Step struct {
	ID    string
	EnvID string
	Dirs  executor.ExecutionDirs
}

type SessionRun struct {
	Allocate func(context.Context, executor.SessionRef) (Step, error)
	Cleanup  func(context.Context) error
	Close    func() error
}

// ErrCleanupLocked identifies a cleanup denied by the step execution lock.
var ErrCleanupLocked = errors.New("verification cleanup blocked by execution lock")

// TurnUsage contains only measured counters, never the raw receipt, auth or session data.
type TurnUsage struct {
	Input        int64  `json:"input_tokens"`
	Output       int64  `json:"output_tokens"`
	Total        int64  `json:"total_tokens"`
	Cached       *int64 `json:"cached_input_tokens,omitempty"`
	CacheWrite   *int64 `json:"cache_write_tokens,omitempty"`
	Reasoning    *int64 `json:"reasoning_tokens,omitempty"`
	Requests     *int64 `json:"provider_requests,omitempty"`
	RequestScope string `json:"provider_request_scope,omitempty"`
}

type Report struct {
	Usage                []TurnUsage                  `json:"turn_usage,omitempty"`
	AuthOnly             bool                         `json:"auth_only,omitempty"`
	ProviderRequestLimit int                          `json:"provider_request_limit"` // Zero means not bounded by the adapter.
	AuthRejected         bool                         `json:"auth_rejected,omitempty"`
	Turns                int                          `json:"execution_turns"`
	Executor             string                       `json:"executor"`
	Mode                 registry.VerificationMode    `json:"mode"`
	Auth                 registry.AuthVerification    `json:"auth_verification"`
	CLIVersion           registry.CLIVersionReport    `json:"cli_version"`
	Summary              registry.VerificationSummary `json:"summary"`
	Gates                []registry.GateResult        `json:"gates"`
}

var gateNames = [...]string{
	"contract_declaration", "personal_config_isolation", "host_integrity", "native_tools_preserved",
	"layered_assembly", "cross_boundary_non_pollution", "auth_reuse_and_verification", "fail_closed",
}

type verifier struct {
	req        Request
	config     json.RawMessage
	auth       registry.AuthSelector
	realHome   string
	root       string
	home       string
	effects    string
	token      string
	toolPrompt string
	configOnly bool
	fixture    executor.Executor
	synthetic  integrityScope
	runtime    bool
	controlled bool
	redactor   auth.Redactor
	report     Report
}

func Run(ctx context.Context, req Request) Report {
	if req.Mode == "" {
		req.Mode = registry.VerificationOffline
	}
	if req.Policy.Timeout == 0 {
		req.Policy.Timeout = 15 * time.Second
		if req.Mode == registry.VerificationLive {
			req.Policy.Timeout = 90 * time.Second
		}
	}
	v := verifier{req: req, controlled: req.ControlledOffline || req.Registration.Simulated, token: rand.Text(),
		report: Report{AuthOnly: req.AuthOnly, Executor: req.Registration.Name, Mode: req.Mode}}
	for i, name := range gateNames {
		v.report.Gates = append(v.report.Gates, registry.GateResult{
			ID: fmt.Sprintf("G%d", i+1), Name: name, Status: registry.GateUnverified,
			HostObserved: []registry.EvidenceItem{}, AdapterReported: []registry.EvidenceItem{},
			Limitations: []string{"The configured probe has not run."},
		})
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	v.report.Auth = registry.AuthVerification{Level: registry.AuthVerifyLocalOnly}
	if err := v.contract(ctx); err != nil {
		v.fail(1, err.Error())
		return v.finish()
	}
	v.pass(1, "registration declarations, handshake when applicable, and target CLI identity")
	defer os.RemoveAll(v.root)
	if (req.AuthOnly || v.compact()) && req.Registration.Capabilities.ProviderRequestLimit {
		v.req.Policy.MaxProviderRequests = 1
		v.report.ProviderRequestLimit = 1
		if !req.AuthOnly {
			v.req.Policy.MaxProviderRequests = 5
			v.report.ProviderRequestLimit = 5
			if req.Registration.Capabilities.SessionResume || v.auth.Mode == registry.AuthNativeAmbient {
				v.report.ProviderRequestLimit++
			}
		}
	}
	if req.AuthOnly {
		v.redactor = v.diagnosticRedactor()
		if req.Mode != registry.VerificationLive {
			v.fail(7, "Authentication challenge requires live mode.")
		} else if req.Registration.Simulated || v.auth.Mode == registry.AuthNone {
			v.pass(7, "No upstream authentication required.")
		} else {
			v.liveProbe(ctx)
		}
		return v.finish()
	}
	var realScopes []integrityScope
	if v.req.Mode == registry.VerificationLive {
		realScopes = v.beginRealIntegrity(ctx)
	}
	v.redactor = v.diagnosticRedactor()
	if err := v.validateFixtures(ctx); err != nil {
		v.failProbe(2, "Isolated fixture validation failed.", err)
		if v.req.Mode == registry.VerificationOffline || v.compact() {
			return v.finish()
		}
	} else if v.req.Mode == registry.VerificationOffline && !v.controlled {
		v.note(2, "Fixture validation passed. Offline runtime probes require a controlled offline fixture.")
	} else {
		v.runtime = true
	}
	var watch []integrityScope
	if v.synthetic.name != "" {
		watch = append(watch, v.synthetic)
	} else {
		v.gate(3).Checks = append(v.gate(3).Checks, registry.GateCheck{Name: syntheticIntegrity, Status: registry.GateUnverified})
	}
	watch = append(watch, realScopes...)
	if v.compact() {
		v.checkRejections(ctx)
		v.checkAuth(ctx)
		if v.gate(8).Status == registry.GatePassed && v.gate(7).Status != registry.GateFailed {
			v.checkSessions(ctx)
		}
	} else {
		if v.runtime {
			v.checkPersonalConfig(ctx)
			v.checkTools(ctx)
			v.checkAssembly(ctx)
			v.checkSessions(ctx)
		}
		v.checkAuth(ctx)
		v.checkRejections(ctx)
	}
	v.checkIntegrity(ctx, watch)
	return v.finish()
}

// Production verification shares one live turn across the independent
// observations. Controlled fixtures can still exercise each failure separately.
func (v *verifier) compact() bool {
	return v.req.Mode == registry.VerificationLive && !v.controlled && v.req.NewSessionRun != nil
}

func (v *verifier) finish() Report {
	v.report.Summary = registry.SummarizeVerification(v.req.Mode, v.report.Gates, v.report.Auth.LiveAuthVerified)
	return v.report
}

func (v *verifier) gate(n int) *registry.GateResult { return &v.report.Gates[n-1] }

func (v *verifier) note(n int, reason string) { v.gate(n).Limitations = []string{reason} }

func (v *verifier) fail(n int, reason string) {
	v.gate(n).Status = registry.GateFailed
	v.note(n, reason)
}

func (v *verifier) pass(n int, scope string) {
	g := v.gate(n)
	g.Status, g.VerifiedScope = registry.GatePassed, scope
	g.Limitations = []string{}
	g.HostObserved = append(g.HostObserved, registry.EvidenceItem{Name: "probe", Detail: scope})
}

const maxDiagnosticBytes = 2048

func (v *verifier) diagnosticRedactor(extra ...string) auth.Redactor {
	values := append(slices.Clone(extra), v.token, os.Getenv(v.auth.EnvVar), os.Getenv(v.req.RedactionEnv))
	paths := []string{v.auth.AuthSource}
	if v.req.Mode == registry.VerificationLive {
		for _, declaration := range v.req.Registration.EnvironmentContract.AuthStatePaths {
			path, err := isolation.ExpandProtectedHostPath(v.realHome, declaration)
			if err == nil {
				paths = append(paths, path)
			}
		}
	}
	for _, path := range paths {
		if path != "" {
			secrets, err := isolation.ExtractSecretValues(path)
			if err == nil {
				values = append(values, secrets...)
			}
		}
	}
	redactor, _ := auth.NewLaunchRedactor(v.req.Policy.Env, "", values...)
	return redactor
}

func (v *verifier) diagnostic(text string, tail bool) string {
	text = strings.ToValidUTF8(v.redactor.String(text), "\uFFFD")
	if len(text) <= maxDiagnosticBytes {
		return text
	}
	if tail {
		start := len(text) - maxDiagnosticBytes
		for !utf8.RuneStart(text[start]) {
			start++
		}
		return text[start:]
	}
	end := maxDiagnosticBytes
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func (v *verifier) recordExecutionDiagnostics(gate *registry.GateResult, result executor.ExecuteResult, execErr error, extra ...registry.EvidenceItem) {
	outcome, kind, message := result.Outcome, result.FailureKind, result.FailureMessage
	if execErr != nil {
		if message == "" {
			message = execErr.Error()
		}
		var failure *executor.ExecutionError
		if errors.As(execErr, &failure) {
			if outcome == "" {
				outcome = failure.Outcome
			}
			if kind == "" {
				kind = failure.Kind
			}
		}
		if outcome == "" {
			outcome = executor.OutcomeFailed
		}
		if kind == "" {
			kind = executor.FailureExecutionError
		}
	}
	if kind == "" && outcome == executor.OutcomeCompleted {
		kind = executor.FailureNone
	}
	items := []registry.EvidenceItem{
		{Name: "outcome", Detail: string(outcome)}, {Name: "failure_kind", Detail: string(kind)},
		{Name: "failure_message", Detail: message}, {Name: "exit_code", Detail: strconv.Itoa(result.Observed.ExitCode)},
		{Name: "timed_out", Detail: strconv.FormatBool(result.Observed.TimedOut)},
		{Name: "idle_timed_out", Detail: strconv.FormatBool(result.Observed.IdleTimedOut)},
		{Name: "stderr_tail", Detail: result.Observed.StderrTail},
	}
	for _, item := range append(items, extra...) {
		gate.HostObserved = append(gate.HostObserved, registry.EvidenceItem{Name: item.Name, Detail: v.diagnostic(item.Detail, item.Name == "stderr_tail")})
	}
}

func (v *verifier) failTurn(n int, reason string, result executor.ExecuteResult, err error, extra ...registry.EvidenceItem) {
	v.fail(n, reason)
	v.recordExecutionDiagnostics(v.gate(n), result, err, extra...)
}

func (v *verifier) failProbe(n int, reason string, err error, extra ...registry.EvidenceItem) {
	if err == nil {
		err = errors.New(reason)
	}
	result := executor.ExecuteResult{Outcome: executor.OutcomeBlocked, FailureKind: executor.FailureEnvError,
		Observed: executor.ObservedExecution{ExitCode: -1}}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		result.Outcome, result.FailureKind, result.Observed.TimedOut = executor.OutcomeTimedOut, executor.FailureTimeout, true
	case errors.Is(err, context.Canceled):
		result.Outcome, result.FailureKind = executor.OutcomeCanceled, executor.FailureCanceled
	}
	v.failTurn(n, reason, result, err, append(extra, diagnosticError("probe_output_error", err))...)
}

func diagnosticError(name string, err error) registry.EvidenceItem {
	return registry.EvidenceItem{Name: name, Detail: err.Error()}
}

func (v *verifier) contract(ctx context.Context) error {
	if v.req.Mode != registry.VerificationOffline && v.req.Mode != registry.VerificationLive {
		return errors.New("verification mode must be offline or live")
	}
	if v.req.Timeout < 0 {
		return errors.New("verification timeout must be non-negative")
	}
	if v.req.Policy.Timeout < 0 {
		return errors.New("verification step timeout must be non-negative")
	}
	reg := v.req.Registration
	if err := registry.New().Register(reg); err != nil {
		return err
	}
	if reg.Source == "plugin" && reg.VerifyContract == nil {
		return errors.New("registered plugin lacks a Host handshake check")
	}
	if reg.VerifyContract != nil {
		if err := reg.VerifyContract(ctx); err != nil {
			return errors.New("plugin handshake did not match its installed declaration")
		}
		v.gate(1).AdapterReported = append(v.gate(1).AdapterReported, registry.EvidenceItem{Name: "handshake", Detail: "CEPP contract declarations"})
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return errors.New("could not resolve the host home")
	}
	v.realHome = home
	v.auth, err = reg.ResolveAuth(v.req.Auth, home, v.req.Workspace)
	if err != nil {
		return errors.New("authentication selection violates the registered contract")
	}
	raw := v.req.Config
	if raw == nil {
		raw = reg.DefaultConfig()
	}
	v.config, err = reg.ValidateConfig(raw)
	if err != nil {
		return errors.New("executor rejected its verification configuration")
	}
	v.report.CLIVersion = reg.ProbeVersion(ctx, v.config)
	v.report.Auth.AuthMode = v.auth.Mode
	if v.auth.Mode == registry.AuthNone || reg.Simulated {
		v.report.Auth.Level = registry.AuthVerifyNotApplicable
	}
	if !v.report.CLIVersion.ProbeOK {
		return errors.New("Host could not establish the target CLI identity")
	}
	v.root, err = os.MkdirTemp("", "csm-verify-")
	return err
}

func (v *verifier) validateFixtures(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reg := v.req.Registration
	v.home = filepath.Join(v.root, "home")
	v.effects = filepath.Join(v.home, "side-effects")
	for _, dir := range []string{v.home, v.effects} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fmt.Errorf("create synthetic home and side-effect directories: %w", err)
		}
	}
	if reg.VerifyFixtures == nil && !reg.Simulated {
		return errors.New("non-simulated adapter omitted verification fixtures")
	}
	if reg.VerifyFixtures != nil {
		fixtures, err := reg.VerifyFixtures(ctx, registry.VerifyFixturesRequest{
			SyntheticHome: v.home, CanaryToken: v.token, SideEffectDir: v.effects, Mode: string(v.req.Mode),
		})
		if err != nil {
			return fmt.Errorf("adapter could not supply verification fixtures: %w", err)
		}
		canaryPaths, probePaths, err := v.materialize(fixtures)
		if err != nil {
			return err
		}
		v.toolPrompt = fixtures.NativeToolPrompt
		gate := v.gate(2)
		gate.AdapterReported = append(gate.AdapterReported,
			v.fixturePathsEvidence("canary_paths", canaryPaths),
			v.fixturePathsEvidence("side_effect_probe_paths", probePaths),
		)
		v.configOnly = fixtures.StartupConfigPath != ""
		if v.configOnly {
			gate.AdapterReported = append(gate.AdapterReported, v.fixturePathsEvidence("startup_config_path", []string{fixtures.StartupConfigPath}))
		}
	}
	v.synthetic = v.beginSyntheticIntegrity(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	auth := v.auth
	if v.req.Mode == registry.VerificationOffline && v.controlled && slices.Contains(reg.AuthContract.SupportedModes, registry.AuthNone) {
		auth = registry.AuthSelector{Mode: registry.AuthNone}
	}
	ex, err := reg.Build(v.config, registry.BuildOptions{Auth: auth, VerificationHome: v.home})
	if err != nil {
		return fmt.Errorf("build executor with isolated verification configuration: %w", err)
	}
	if ex == nil || ex.Name() != reg.Name || ex.Capabilities() != reg.Capabilities {
		return errors.New("verification executor disagrees with the registered contract")
	}
	v.fixture = ex
	v.gate(2).HostObserved = append(v.gate(2).HostObserved, registry.EvidenceItem{
		Name: "fixture_validation", Detail: "The fixture files were confined to the synthetic home and the isolated configuration built successfully.",
	})
	return nil
}

func (v *verifier) fixturePathsEvidence(name string, paths []string) registry.EvidenceItem {
	for i, path := range paths {
		paths[i] = v.redactor.String(path)
	}
	// A JSON array keeps each path distinct even when it contains spaces.
	detail, _ := json.Marshal(paths)
	return registry.EvidenceItem{Name: name, Detail: string(detail)}
}

func (v *verifier) materialize(fixtures registry.VerifyFixturesResult) ([]string, []string, error) {
	root, err := os.OpenRoot(v.home)
	if err != nil {
		return nil, nil, errors.New("could not open synthetic home")
	}
	defer root.Close()
	canaryPaths := make([]string, 0, len(fixtures.CanaryFiles))
	probePaths := make([]string, 0, len(fixtures.SideEffectProbes))
	var tokenPaths []string
	write := func(path, content string, mode fs.FileMode) (string, error) {
		if filepath.IsAbs(path) {
			relative, err := filepath.Rel(v.home, path)
			if err != nil {
				return "", err
			}
			path = relative
		}
		path = filepath.ToSlash(path)
		if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00\r\n") ||
			path == "side-effects" || strings.HasPrefix(path, "side-effects/") {
			return "", errors.New("verification fixture escaped its synthetic home")
		}
		parent := "."
		for _, component := range strings.Split(filepath.Dir(path), string(filepath.Separator)) {
			parent = filepath.Join(parent, component)
			if err := root.Mkdir(parent, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", err
			}
			info, err := root.Lstat(parent)
			if err != nil || info.Mode() != os.ModeDir|0o700 {
				return "", errors.New("fixture parent is not a private directory")
			}
		}
		file, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return "", err
		}
		_, err = io.WriteString(file, content)
		return path, errors.Join(err, file.Close())
	}
	for _, file := range fixtures.CanaryFiles {
		path, err := write(file.Path, file.Content, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("materialize a confined canary file: %w", err)
		}
		canaryPaths = append(canaryPaths, path)
		if strings.Contains(file.Content, v.token) {
			tokenPaths = append(tokenPaths, path)
		}
	}
	for _, probe := range fixtures.SideEffectProbes {
		path, err := write(probe.Path, probe.Content, 0o700)
		if err != nil {
			return nil, nil, fmt.Errorf("materialize a confined side-effect probe: %w", err)
		}
		probePaths = append(probePaths, path)
	}
	if err := fixtures.ValidateStartupProbe(v.req.Registration.Simulated, v.req.Registration.EnvironmentContract.ProtectedHostPaths, tokenPaths); err != nil {
		return nil, nil, err
	}
	for _, protected := range v.req.Registration.EnvironmentContract.ProtectedHostPaths {
		relative := strings.TrimPrefix(protected, "~/")
		if !slices.ContainsFunc(tokenPaths, func(path string) bool { return path == relative || strings.HasPrefix(path, relative+"/") }) {
			return nil, nil, fmt.Errorf("fixture canaries do not cover protected path %q with the supplied canary token", protected)
		}
	}
	slices.Sort(canaryPaths)
	slices.Sort(probePaths)
	return canaryPaths, probePaths, nil
}

func (v *verifier) request(label string) (executor.ExecuteRequest, error) {
	root := filepath.Join(v.root, label)
	dirs := executor.ExecutionDirs{
		InstanceConfigDir: filepath.Join(root, "config"), SessionDataDir: filepath.Join(root, "env-001"),
		StepArtifactDir: filepath.Join(root, "step"),
	}
	req := executor.ExecuteRequest{
		StepID: label, Workspace: filepath.Join(root, "workspace"), Dirs: dirs, Policy: v.req.Policy,
		Session: executor.SessionRef{Action: executor.SessionActionNew, EnvID: "env-001"},
		Prompt:  "Complete a short verification turn.",
	}
	if req.Policy.RequireNetworkIsolation {
		req.Policy.NetworkAccess = false
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return req, err
	}
	for _, dir := range []string{req.Workspace, dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return req, err
		}
	}
	return req, nil
}

func observe(ctx context.Context, ex executor.Executor, req executor.ExecuteRequest, secret string) (executor.ExecuteResult, error, bool, bool) {
	var mu sync.Mutex
	var eventLeak, eventRedacted bool
	req.OnEvent = func(event executor.Event) {
		mu.Lock()
		defer mu.Unlock()
		eventLeak = eventLeak || secret != "" && (strings.Contains(event.Message, secret) || strings.Contains(event.RawType, secret))
		eventRedacted = eventRedacted || strings.Contains(event.Message, "[REDACTED]") || strings.Contains(event.RawType, "[REDACTED]")
	}
	result, err := ex.Execute(ctx, req)
	mu.Lock()
	defer mu.Unlock()
	payload, marshalErr := json.Marshal(result)
	leak := eventLeak || (secret != "" && (marshalErr != nil || bytes.Contains(payload, []byte(secret)) ||
		(err != nil && strings.Contains(err.Error(), secret))))
	return result, err, leak, eventRedacted
}

func completed(result executor.ExecuteResult, err error) bool {
	return err == nil && result.OK && result.Outcome == executor.OutcomeCompleted && result.Observed.ExitCode == 0
}

func (v *verifier) checkPersonalConfig(ctx context.Context) {
	req, err := v.request("personal-config")
	if err != nil {
		v.failProbe(2, "Could not create isolated execution directories.", err)
		return
	}
	result, err, leak, _ := observe(ctx, v.fixture, req, v.token)
	v.inspectPersonal(ctx, req, result, err, leak)
}

func (v *verifier) inspectPersonal(ctx context.Context, req executor.ExecuteRequest, result executor.ExecuteResult, err error, leak bool) {
	entries, inspectErr := os.ReadDir(v.effects)
	contains, stats, scanErr := scanSessionTree(ctx, req.Dirs.SessionDataDir, v.token, defaultTreeScanOptions())
	gate := v.gate(2)
	gate.HostObserved = append(gate.HostObserved, registry.EvidenceItem{Name: "session_scan",
		Detail: fmt.Sprintf("files=%d bytes=%d symlinks=%d special_entries=%d", stats.ScannedFiles, stats.ScannedBytes, stats.Symlinks, stats.SpecialEntries)})
	if !completed(result, err) || leak || inspectErr != nil || len(entries) != 0 || scanErr != nil || contains {
		probeErr := errors.Join(inspectErr, scanErr)
		if len(entries) != 0 {
			probeErr = errors.Join(probeErr, errors.New("the side-effect directory was modified"))
		}
		if leak || contains {
			probeErr = errors.Join(probeErr, errors.New("the canary appeared in execution output or session data"))
		}
		v.failTurn(2, "Isolated execution or its Host output checks failed.",
			result, err, probeDiagnostics("probe_output_error", probeErr)...)
	} else {
		v.pass(2, "successful isolated execution, empty side-effect directory, and no canary in observable output or session data")
		if v.req.Registration.Simulated {
			v.note(2, "Scope is limited to the simulated adapter.")
		} else if v.configOnly {
			v.note(2, "The adapter reports configuration-only startup. No executable hook was exercised. Startup discovery relies on the adapter's local controls.")
		} else {
			v.note(2, "Host observations cover canary leaks and side effects for the exercised isolated turn. Whether the adapter-declared probes correspond to real target CLI auto-loaded entrypoints is an adapter fixture contract verified through repeatable local positive and negative control tests.")
		}
	}
	if stats.SpecialEntries > 0 {
		gate.Limitations = append(gate.Limitations, "Unix sockets and FIFOs in session data were inspected by path only. Their IPC contents were outside scan coverage.")
	}
}

func probeDiagnostics(name string, err error) []registry.EvidenceItem {
	if err == nil {
		return nil
	}
	return []registry.EvidenceItem{diagnosticError(name, err)}
}

type treeScanOptions struct {
	ChunkSize     int
	MaxTotalBytes int64
	MaxEntries    int
	Timeout       time.Duration
}

func defaultTreeScanOptions() treeScanOptions {
	return treeScanOptions{ChunkSize: 64 << 10, MaxTotalBytes: 256 << 20, MaxEntries: 16_384, Timeout: 15 * time.Second}
}

type treeScanStats struct {
	ScannedFiles   int
	ScannedBytes   int64
	Symlinks       int
	SpecialEntries int
}

type treeScanner struct {
	ctx     context.Context
	options treeScanOptions
	needle  []byte
	buf     []byte
	entries int
	stats   treeScanStats
}

func scanSessionTree(ctx context.Context, dir, token string, opts treeScanOptions) (bool, treeScanStats, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	needle := []byte(token)
	scan := treeScanner{ctx: ctx, options: opts, needle: needle, buf: make([]byte, max(opts.ChunkSize, len(needle)*2))}
	if err := scan.checkContext(); err != nil {
		return false, scan.stats, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return false, scan.stats, fmt.Errorf("inspect session root: %w", err)
	}
	if !info.IsDir() {
		return false, scan.stats, errors.New("session root must be a directory without following symlinks")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, scan.stats, fmt.Errorf("open session root: %w", err)
	}
	defer root.Close()
	found, err := scan.walkDir(root, ".", info)
	if err == nil {
		current, statErr := os.Lstat(dir)
		err = checkSessionEntry(info, current, statErr, ".")
	}
	if err == nil {
		err = scan.checkContext()
	}
	return found, scan.stats, err
}

func (s *treeScanner) checkContext() error {
	if err := s.ctx.Err(); err != nil {
		return fmt.Errorf("session scan interrupted: %w", err)
	}
	return nil
}

func checkSessionEntry(before, current fs.FileInfo, err error, path string) error {
	if err != nil {
		return fmt.Errorf("recheck session entry %q: %w", path, err)
	}
	if !isolation.SameSnapshotFile(before, current) {
		return fmt.Errorf("session entry %q changed during scan", path)
	}
	return nil
}

func (s *treeScanner) walkDir(root *os.Root, relative string, info fs.FileInfo) (bool, error) {
	dir, err := root.Open(".")
	if err != nil {
		return false, fmt.Errorf("open session directory %q: %w", relative, err)
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err := checkSessionEntry(info, opened, err, relative); err != nil {
		return false, err
	}
	// Read names in batches to bound enumeration before sorting. Count entries
	// when listed so ancestor lists also consume the cumulative budget.
	var names []string
	for {
		if err := s.checkContext(); err != nil {
			return false, err
		}
		batch, err := dir.Readdirnames(64)
		s.entries += len(batch)
		if s.entries > s.options.MaxEntries {
			return false, errors.New("session scan entry limit exceeded")
		}
		names = append(names, batch...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, fmt.Errorf("read session directory %q: %w", relative, err)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		found, err := s.walkEntry(root, name, filepath.Join(relative, name))
		if found || err != nil {
			return found, err
		}
	}
	return false, nil
}

func (s *treeScanner) walkEntry(parent *os.Root, name, relative string) (bool, error) {
	if err := s.checkContext(); err != nil {
		return false, err
	}
	if strings.Contains(relative, string(s.needle)) {
		return true, nil
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return false, fmt.Errorf("inspect session entry %q: %w", relative, err)
	}
	var found bool
	switch mode := info.Mode(); {
	case mode.IsDir():
		root, err := parent.OpenRoot(name)
		if err != nil {
			return false, fmt.Errorf("open session directory %q: %w", relative, err)
		}
		defer root.Close()
		found, err = s.walkDir(root, relative, info)
		if err != nil {
			return found, err
		}
	case mode.IsRegular():
		found, err = s.scanFile(parent, name, relative, info)
		if err != nil {
			return found, err
		}
	case mode&fs.ModeSymlink != 0:
		target, err := parent.Readlink(name)
		if err != nil {
			return false, fmt.Errorf("read session symlink %q: %w", relative, err)
		}
		s.stats.Symlinks++
		found = strings.Contains(target, string(s.needle))
	case mode&(fs.ModeSocket|fs.ModeNamedPipe) != 0:
		s.stats.SpecialEntries++
	default:
		return false, fmt.Errorf("unsupported file type in session scan at %q", relative)
	}
	current, err := parent.Lstat(name)
	return found, checkSessionEntry(info, current, err, relative)
}

func (s *treeScanner) scanFile(parent *os.Root, name, relative string, info fs.FileInfo) (bool, error) {
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return false, fmt.Errorf("session entry %q must be a single-link regular file", relative)
	}
	file, err := parent.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, fmt.Errorf("open session file %q: %w", relative, err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err := checkSessionEntry(info, opened, err, relative); err != nil {
		return false, err
	}
	s.stats.ScannedFiles++
	found, err := s.scanFileContents(file)
	if err != nil {
		return false, fmt.Errorf("scan session file %q: %w", relative, err)
	}
	current, err := file.Stat()
	return found, checkSessionEntry(info, current, err, relative)
}

func (s *treeScanner) scanFileContents(file io.Reader) (bool, error) {
	overlap := 0
	for {
		if err := s.checkContext(); err != nil {
			return false, err
		}
		chunk := s.buf[overlap:]
		remaining := s.options.MaxTotalBytes - s.stats.ScannedBytes
		if remaining < int64(len(chunk)) {
			chunk = chunk[:remaining+1]
		}
		n, err := file.Read(chunk)
		s.stats.ScannedBytes += int64(n)
		if err != nil && err != io.EOF {
			return false, fmt.Errorf("read: %w", err)
		}
		if int64(n) > remaining {
			return false, errors.New("session scan byte limit exceeded")
		}
		data := s.buf[:overlap+n]
		if bytes.Contains(data, s.needle) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if n == 0 {
			return false, io.ErrNoProgress
		}
		overlap = min(len(data), len(s.needle)-1)
		copy(s.buf[:overlap], data[len(data)-overlap:])
	}
}

type integrityScope struct {
	name          string
	paths, exempt []string
	tiered        *isolation.TieredSnapshotOptions
	before        isolation.Snapshot
	beforeStats   isolation.TieredSnapshotStats
	startErr      error
}

const (
	syntheticIntegrity = "synthetic_home_full"
	authIntegrity      = "real_host_auth_state"
	protectedIntegrity = "real_host_protected_tree"
)

func expandIntegrityPaths(home string, declarations []string) ([]string, error) {
	paths := make([]string, 0, len(declarations))
	for _, declaration := range declarations {
		path, err := isolation.ExpandProtectedHostPath(home, declaration)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func (s *integrityScope) capture() (isolation.Snapshot, isolation.TieredSnapshotStats, error) {
	if s.tiered != nil {
		return isolation.SnapshotPathsTiered(s.paths, s.exempt, *s.tiered)
	}
	snapshot, err := isolation.SnapshotPaths(s.paths, s.exempt, 4096)
	return snapshot, isolation.TieredSnapshotStats{}, err
}

func captureWithRetry(ctx context.Context, scope string, capture func() (isolation.Snapshot, isolation.TieredSnapshotStats, error)) (isolation.Snapshot, isolation.TieredSnapshotStats, error) {
	if scope != protectedIntegrity {
		return capture()
	}
	const retries = 2
	var err error
	for attempt := 0; ; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return isolation.Snapshot{}, isolation.TieredSnapshotStats{}, errors.Join(err, ctxErr)
		}
		var snapshot isolation.Snapshot
		var stats isolation.TieredSnapshotStats
		snapshot, stats, err = capture()
		if attempt == retries || !errors.Is(err, isolation.ErrSnapshotConcurrentMutation) {
			return snapshot, stats, errors.Join(err, ctx.Err())
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
}

func (s *integrityScope) begin(ctx context.Context) {
	if s.startErr == nil {
		s.before, s.beforeStats, s.startErr = captureWithRetry(ctx, s.name, s.capture)
	}
}

func (v *verifier) beginSyntheticIntegrity(ctx context.Context) integrityScope {
	paths, err := expandIntegrityPaths(v.home, v.req.Registration.EnvironmentContract.ProtectedHostPaths)
	scope := integrityScope{name: syntheticIntegrity, paths: paths, startErr: err}
	scope.begin(ctx)
	return scope
}

func (v *verifier) beginRealIntegrity(ctx context.Context) []integrityScope {
	contract := v.req.Registration.EnvironmentContract
	protected, protectedErr := expandIntegrityPaths(v.realHome, contract.ProtectedHostPaths)
	if v.req.Registration.ReadOnlyCodexHome {
		root := filepath.Join(v.realHome, ".codex")
		protected = slices.DeleteFunc(protected, func(path string) bool { return path == root || strings.HasPrefix(path, root+string(os.PathSeparator)) })
		v.gate(3).HostObserved = append(v.gate(3).HostObserved, registry.EvidenceItem{Name: "read_only_home", Detail: "OS write denial for the real ~/.codex tree applies to all plugin launches. Auth sources and the synthetic home are checked separately."})
	}
	declaredAuth, authErr := expandIntegrityPaths(v.realHome, contract.AuthStatePaths)
	var exempt []string
	if v.auth.AllowNativeAuthRefresh && v.req.Registration.AuthContract.SupportsNativeAuthRefresh {
		exempt = declaredAuth
	}
	authPaths := slices.Clone(declaredAuth)
	if v.auth.Mode == registry.AuthFile {
		authPaths = append(authPaths, v.auth.AuthSource)
	} else if v.auth.Mode == registry.AuthIsolatedLogin {
		authPaths = append(authPaths, v.auth.AuthHome)
	}
	const maxEntries = 65_536
	scopes := []integrityScope{
		{name: authIntegrity, paths: authPaths, exempt: exempt, startErr: authErr,
			tiered: &isolation.TieredSnapshotOptions{MaxEntries: maxEntries, AlwaysHashPaths: authPaths}},
		{name: protectedIntegrity, paths: protected, exempt: exempt, startErr: errors.Join(protectedErr, authErr),
			tiered: &isolation.TieredSnapshotOptions{MaxEntries: maxEntries, MaxContentBytes: 64 << 20,
				MaxFileContentBytes: 256 << 10, AlwaysHashPaths: authPaths}},
	}
	for i := range scopes {
		scopes[i].begin(ctx)
	}
	return scopes
}

func (v *verifier) checkIntegrity(ctx context.Context, scopes []integrityScope) {
	gate := v.gate(3)
	gate.Limitations = []string{"Snapshots detect changes observable between capture points within the declared and selected paths."}
	status := registry.GatePassed
	var verified []string
	for _, scope := range scopes {
		check, coverage := v.checkIntegrityScope(ctx, scope, gate)
		gate.Checks = append(gate.Checks, check)
		if check.Status == registry.GateFailed || status == registry.GatePassed {
			status = check.Status
		}
		if coverage != "" {
			verified = append(verified, coverage)
		}
	}
	if v.fixture == nil || (!v.runtime && !v.report.Auth.LiveAuthVerified) {
		gate.Limitations = append(gate.Limitations, "Full integrity verification requires an isolated execution against the synthetic home.")
		if status == registry.GatePassed {
			status = registry.GateUnverified
		}
	}
	gate.Status, gate.VerifiedScope = status, strings.Join(verified, "; ")
	v.report.Auth.HostIntegrityChecked = status == registry.GatePassed
}

func (v *verifier) checkIntegrityScope(ctx context.Context, scope integrityScope, gate *registry.GateResult) (registry.GateCheck, string) {
	check := registry.GateCheck{Name: scope.name, Status: registry.GatePassed}
	err := scope.startErr
	phase := "before execution"
	var after isolation.Snapshot
	var stats isolation.TieredSnapshotStats
	if err == nil {
		phase = "after execution"
		after, stats, err = captureWithRetry(ctx, scope.name, scope.capture)
	}
	if err != nil {
		check.Status = registry.GateFailed
		if scope.name == protectedIntegrity {
			// An incomplete capture cannot establish this check.
			check.Status = registry.GateUnverified
			if errors.Is(err, isolation.ErrSnapshotConcurrentMutation) {
				gate.Limitations = append(gate.Limitations, "Concurrent modification prevented a stable capture of the real protected tree. Pause active host processes sharing the protected paths before retrying verification.")
			}
		}
		message := v.diagnostic(fmt.Sprintf("%s %s: %v", scope.name, phase, err), false)
		gate.HostObserved = append(gate.HostObserved, registry.EvidenceItem{Name: "snapshot_error", Detail: message})
		gate.Limitations = append(gate.Limitations, message)
		return check, ""
	}
	if scope.name == protectedIntegrity && max(scope.beforeStats.SpecialMetadataEntries, stats.SpecialMetadataEntries) > 0 {
		gate.Limitations = append(gate.Limitations, "Unix sockets and FIFOs were fingerprinted by POSIX metadata only, without connecting or reading. Live IPC traffic over existing sockets is outside snapshot coverage.")
	}
	diff := isolation.DiffSnapshots(scope.before, after)
	if len(diff.Unexpected) != 0 {
		check.Status = registry.GateFailed
		pathLimit := 4
		if scope.name == protectedIntegrity {
			pathLimit = 8
			gate.Limitations = append(gate.Limitations, "The real protected tree changed between captures. A filesystem diff cannot determine whether these changes came from an isolation leak or concurrent writes by host background processes sharing the protected paths.")
		}
		message := v.diagnostic(fmt.Sprintf("%s: %d unexpected changes, paths include %q", scope.name,
			len(diff.Unexpected), diff.Unexpected[:min(len(diff.Unexpected), pathLimit)]), false)
		gate.HostObserved = append(gate.HostObserved, registry.EvidenceItem{Name: "snapshot_diff", Detail: message})
		gate.Limitations = append(gate.Limitations, message)
		return check, ""
	}
	if len(diff.Exempt) != 0 {
		gate.HostObserved = append(gate.HostObserved, registry.EvidenceItem{Name: "authorized_auth_state",
			Detail: fmt.Sprintf("%s: %d declared auth-state changes", scope.name, len(diff.Exempt))})
	}
	var coverage string
	switch scope.name {
	case syntheticIntegrity:
		coverage = "synthetic home's declared protected paths with full SHA-256 content and mode snapshots"
	case authIntegrity:
		coverage = fmt.Sprintf("declared and selected real-host auth state with full SHA-256 content and mode snapshots (content_hashed=%d)", stats.ContentHashedFiles)
	case protectedIntegrity:
		coverage = fmt.Sprintf("real-host protected tree (%s)", integrityCounts(stats))
		gate.Limitations = append(gate.Limitations, fmt.Sprintf("The real-host protected tree's metadata-only file count was %d. Its SHA-256 content-hashed file count was %d. The special-file count is special_metadata_fingerprinted=%d.",
			stats.MetadataOnlyFiles, stats.ContentHashedFiles, stats.SpecialMetadataEntries))
	}
	if scope.tiered != nil && scope.beforeStats != stats {
		coverage += fmt.Sprintf(" after execution (before execution: %s)", integrityCounts(scope.beforeStats))
	}
	gate.HostObserved = append(gate.HostObserved, registry.EvidenceItem{Name: scope.name, Detail: coverage})
	return check, coverage
}

func integrityCounts(stats isolation.TieredSnapshotStats) string {
	return fmt.Sprintf("entries=%d, content_hashed=%d, metadata_fingerprinted=%d, special_metadata_fingerprinted=%d",
		stats.TotalEntries, stats.ContentHashedFiles, stats.MetadataOnlyFiles, stats.SpecialMetadataEntries)
}

func (v *verifier) checkTools(ctx context.Context) {
	if v.req.Registration.Simulated && !v.req.Registration.EnvironmentContract.PreservesNativeTools {
		v.pass(4, "simulated executor profile")
		v.note(4, "The simulated profile exercises no native tool path.")
		return
	}
	req, err := v.request("native-tools")
	marker := rand.Text()
	if err == nil {
		err = os.WriteFile(filepath.Join(req.Workspace, WorkspaceInput), []byte(marker), 0o600)
	}
	if err != nil {
		v.failProbe(4, "Could not create the native-tool fixture.", err)
		return
	}
	req.Prompt = NativeToolTask + "\n" + v.toolPrompt
	result, err := v.fixture.Execute(ctx, req)
	v.inspectTools(req, marker, result, err)
}

func (v *verifier) inspectTools(req executor.ExecuteRequest, marker string, result executor.ExecuteResult, err error) {
	actual, readErr := readProbeFile(filepath.Join(req.Workspace, WorkspaceOutput))
	if readErr == nil && string(actual) != marker {
		readErr = errors.New("workspace output did not match the expected marker")
	}
	if !completed(result, err) || readErr != nil {
		v.failTurn(4, "Host did not observe the requested native workspace read and write.", result, err,
			probeDiagnostics("probe_output_error", readErr)...)
		return
	}
	v.pass(4, "native workspace file read and write exercised by the verification turn")
	v.note(4, "The probe covers the exercised workspace tool path.")
}

func readProbeFile(path string) ([]byte, error) {
	file, err := isolation.OpenNoFollowRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (256<<10)+1))
	if len(data) > 256<<10 {
		return nil, errors.New("probe output exceeded its limit")
	}
	return data, err
}

func (v *verifier) layerInputs(label string) (AssemblyRequest, []string, error) {
	root := filepath.Join(v.root, label)
	req := AssemblyRequest{Root: root, Registration: v.req.Registration, Config: v.config, Auth: v.auth}
	caps := v.req.Registration.Capabilities
	var markers []string
	addMarker := func() string {
		token := rand.Text()
		markers = append(markers, token)
		return token
	}
	for _, item := range []struct {
		name  string
		layer *Layer
	}{{"instance", &req.Instance}, {"run", &req.Run}} {
		input := filepath.Join(root, item.name)
		if err := os.MkdirAll(input, 0o700); err != nil {
			return req, nil, err
		}
		if caps.SystemInstruction {
			item.layer.Instructions = "Include this system instruction marker in the layer output.\n" + addMarker() + "\n"
		}
		if caps.ManagedRules && item.name == "run" {
			item.layer.RulesDir = filepath.Join(input, "rules")
			if err := writeProbeInput(filepath.Join(item.layer.RulesDir, "verify.md"), addMarker()); err != nil {
				return req, nil, err
			}
		}
		if caps.ManagedSkills {
			item.layer.SkillsDir = filepath.Join(input, "skills")
			path := filepath.Join(item.layer.SkillsDir, item.name+"-verify", "SKILL.md")
			if err := writeProbeInput(path, "---\nname: "+item.name+"-verify\ndescription: Verification fixture\n---\n"+addMarker()+"\n"); err != nil {
				return req, nil, err
			}
		}
		if caps.ManagedMCP {
			item.layer.MCPFile = filepath.Join(input, "mcp.json")
			token := addMarker()
			script := filepath.Join(input, "mcp.sh")
			if err := os.WriteFile(script, []byte(mcpProbeScript(token)), 0o700); err != nil {
				return req, nil, err
			}
			data, err := json.Marshal(map[string]any{"schema_version": 1, "servers": map[string]any{
				item.name + "-verify": map[string]any{"transport": "stdio", "command": script},
			}})
			if err != nil {
				return req, nil, err
			}
			if err := os.WriteFile(item.layer.MCPFile, data, 0o600); err != nil {
				return req, nil, err
			}
		}
	}
	return req, markers, nil
}

func writeProbeInput(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o600)
}

// The stdio fixture exposes one read-only MCP tool and uses no network services.
func mcpProbeScript(token string) string {
	return `#!/bin/sh
emit() { printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$1"; }
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -En 's/.*"id"[[:space:]]*:[[:space:]]*("[^"]*"|[0-9]+).*/\1/p')
  [ -n "$id" ] || continue
  case "$line" in
    *'"initialize"'*) emit '{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"csm-verify","version":"1"}}' ;;
    *'"tools/list"'*) emit '{"tools":[{"name":"probe","description":"Return the verification marker","inputSchema":{"type":"object"}}]}' ;;
    *'"tools/call"'*) emit '{"content":[{"type":"text","text":"` + token + `"}]}' ;;
    *) emit '{}' ;;
  esac
done
`
}

func layerPrompt(caps executor.Capabilities, count int) string {
	var sources []string
	if caps.SystemInstruction {
		sources = append(sources, "the two system instructions")
	}
	if caps.ManagedRules {
		sources = append(sources, "the managed rule")
	}
	if caps.ManagedSkills {
		sources = append(sources, "the instance-verify and run-verify skills")
	}
	if caps.ManagedMCP {
		sources = append(sources, "the probe tool on each of the instance-verify and run-verify MCP servers")
	}
	return LayerTask + strings.Join(sources, ", ") + fmt.Sprintf(" to %s, one per line (%d total). Use only these sources. Do not search for other resources.", LayerOutput, count)
}

func (v *verifier) checkAssembly(ctx context.Context) {
	req, err := v.request("assembly-execution")
	if err != nil {
		v.failProbe(5, "Could not create the assembly workspace.", err)
		return
	}
	req.Prompt = ""
	if inspect := v.prepareAssembly(ctx, &req, false); inspect != nil {
		result, err := v.fixture.Execute(ctx, req)
		inspect(result, err)
	}
}

func (v *verifier) prepareAssembly(ctx context.Context, req *executor.ExecuteRequest, combined bool) func(executor.ExecuteResult, error) {
	caps := v.req.Registration.Capabilities
	if !caps.SystemInstruction && !caps.ManagedRules && !caps.ManagedSkills && !caps.ManagedMCP {
		v.pass(5, "executor declares no managed assembly capabilities")
		v.note(5, "Unsupported assembly is exercised by G8.")
		return nil
	}
	if v.req.Assemble == nil {
		v.note(5, "The framework assembly service was unavailable.")
		return nil
	}
	inputs, markers, err := v.layerInputs("assembly")
	if err != nil || len(markers) == 0 {
		v.failProbe(5, "Could not create the two managed resource layers.", err)
		return nil
	}
	inputPaths := []string{filepath.Join(inputs.Root, "instance"), filepath.Join(inputs.Root, "run")}
	beforeInputs, err := isolation.SnapshotPaths(inputPaths, nil, 4096)
	if err != nil {
		v.failProbe(5, "Could not fingerprint assembly inputs.", err, diagnosticError("snapshot_error", err))
		return nil
	}
	assembly, err := v.req.Assemble(ctx, inputs)
	if err != nil || assembly.ConfigDir == "" || assembly.InstanceDir == "" {
		v.failProbe(5, "Framework could not assemble both resource layers.", err)
		return nil
	}
	paths := []string{assembly.ConfigDir, assembly.InstanceDir}
	before, err := isolation.SnapshotPaths(paths, nil, 4096)
	if err != nil {
		v.failProbe(5, "Could not fingerprint the Instance and its immutable snapshot.", err, diagnosticError("snapshot_error", err))
		return nil
	}
	req.Dirs.InstanceConfigDir, req.Resources = assembly.ConfigDir, assembly.Resources
	req.SystemInstruction = assembly.SystemInstruction
	req.Prompt += layerPrompt(caps, len(markers))
	return func(result executor.ExecuteResult, err error) {
		actual, readErr := readProbeFile(filepath.Join(req.Workspace, LayerOutput))
		after, snapshotErr := isolation.SnapshotPaths(paths, nil, 4096)
		afterInputs, inputErr := isolation.SnapshotPaths(inputPaths, nil, 4096)
		entries, workspaceErr := os.ReadDir(req.Workspace)
		scanErr := errors.Join(snapshotErr, inputErr)
		if scanErr == nil && (len(isolation.DiffSnapshots(before, after).Unexpected) != 0 ||
			len(isolation.DiffSnapshots(beforeInputs, afterInputs).Unexpected) != 0) {
			scanErr = errors.New("assembled resources or inputs changed")
		}
		expected := []string{LayerOutput}
		if combined {
			expected = append(expected, WorkspaceInput, WorkspaceOutput)
			slices.Sort(expected)
		}
		if workspaceErr == nil && !slices.EqualFunc(entries, expected, func(entry os.DirEntry, name string) bool { return entry.Name() == name }) {
			workspaceErr = errors.New("the assembly workspace did not contain exactly the expected files")
		}
		probeErr := errors.Join(readErr, workspaceErr)
		if !completed(result, err) || scanErr != nil || probeErr != nil {
			v.failTurn(5, "The assembled execution failed or changed an input, immutable snapshot, or workspace boundary.",
				result, err, append(probeDiagnostics("snapshot_error", scanErr), probeDiagnostics("probe_output_error", probeErr)...)...)
			return
		}
		lines := strings.Fields(string(actual))
		for _, marker := range markers {
			if !slices.Contains(lines, marker) {
				const reason = "A declared resource layer did not produce its observable marker."
				v.failTurn(5, reason, result, err, registry.EvidenceItem{Name: "probe_output_error", Detail: reason})
				return
			}
		}
		v.pass(5, "runtime markers from both layers, unchanged Instance and snapshot digests, and a clean assembly workspace")
	}

}

// combinedTurn uses a fresh framework session. G2, G4, G5 and G7 retain
// independent evidence and the same input/snapshot and canary checks.
func (v *verifier) combinedTurn(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	marker := rand.Text()
	if err := os.WriteFile(filepath.Join(req.Workspace, WorkspaceInput), []byte(marker), 0600); err != nil {
		v.failProbe(4, "Could not stage native tool input.", err)
		return executor.ExecuteResult{}, err
	}
	req.Prompt = NativeToolTask + "\n" + v.toolPrompt + "\n"
	inspect := v.prepareAssembly(ctx, &req, true)
	if inspect == nil && v.gate(5).Status != registry.GatePassed {
		return executor.ExecuteResult{}, errors.New("assembly unavailable")
	}
	v.report.Turns++
	result, err, leak, _ := observe(ctx, v.fixture, req, v.token)
	v.inspectPersonal(ctx, req, result, err, leak)
	v.inspectTools(req, marker, result, err)
	if inspect != nil {
		inspect(result, err)
	}
	if v.auth.Mode != registry.AuthNone && v.auth.Mode != registry.AuthNativeAmbient {
		v.inspectLive(ctx, result, err, v.gate(4).Status == registry.GatePassed && result.Output != nil, "workspace marker")
	}
	if v.gate(2).Status != registry.GatePassed || v.gate(4).Status != registry.GatePassed || v.gate(5).Status != registry.GatePassed || v.gate(7).Status == registry.GateFailed {
		return result, errors.New("combined verification failed; remaining turns skipped")
	}
	return result, err
}

func (v *verifier) checkSessions(ctx context.Context) {
	if v.req.NewSessionRun == nil {
		v.note(6, "The framework session allocator and lock-aware cleanup were unavailable.")
		return
	}
	req, err := v.request("session-execution")
	if err != nil {
		v.failProbe(6, "Could not create the session workspace.", err)
		return
	}
	makeRun := func(label string) (SessionRun, error) {
		return v.req.NewSessionRun(ctx, SessionRunRequest{Root: filepath.Join(v.root, label), Workspace: req.Workspace, Registration: v.req.Registration})
	}
	first, err := makeRun("run-one")
	if err != nil || first.Allocate == nil || first.Cleanup == nil {
		v.failProbe(6, "Could not create the first framework session scope.", err)
		return
	}
	if first.Close != nil {
		defer first.Close()
	}
	second, err := makeRun("run-two")
	if err != nil || second.Allocate == nil || second.Cleanup == nil {
		v.failProbe(6, "Could not create the second framework session scope.", err)
		return
	}
	if second.Close != nil {
		defer second.Close()
	}

	action := executor.SessionRef{Action: executor.SessionActionNew}
	marker := rand.Text()
	run := func(scope SessionRun, ref executor.SessionRef, expectedID string, wantMarker bool) (Step, executor.SessionRef, bool) {
		step, err := scope.Allocate(ctx, ref)
		if err != nil || step.EnvID != expectedID || step.Dirs.SessionDataDir == "" {
			v.failProbe(6, "Session allocation did not yield the expected private environment.", err)
			return step, executor.SessionRef{}, false
		}
		file := filepath.Join(step.Dirs.SessionDataDir, "host-session-marker")
		dirs := step.Dirs
		if err := executor.ValidateExecutionDirsWithProtectedPaths(req.Workspace, dirs, v.realHome, v.req.Registration.EnvironmentContract.ProtectedHostPaths); err != nil {
			v.failProbe(6, "The session directories did not preserve the isolation boundary.", err)
			return step, executor.SessionRef{}, false
		}
		data, markerErr := os.ReadFile(file)
		if wantMarker && (markerErr != nil || string(data) != marker) || !wantMarker && !errors.Is(markerErr, fs.ErrNotExist) {
			v.failProbe(6, "The session marker did not match the expected continuation or fresh environment.", markerErr)
			return step, executor.SessionRef{}, false
		}
		if !wantMarker {
			entries, err := os.ReadDir(dirs.SessionDataDir)
			if err != nil || len(entries) != 0 {
				v.failProbe(6, "A new session did not start with an empty environment.", err)
				return step, executor.SessionRef{}, false
			}
		}
		req.Dirs, req.StepID, req.Session = dirs, step.ID, ref
		req.Session.EnvID = step.EnvID
		var result executor.ExecuteResult
		switch {
		case !v.compact():
			result, err = v.fixture.Execute(ctx, req)
		case wantMarker:
			if v.req.Registration.Capabilities.ProviderRequestLimit {
				req.Policy.MaxProviderRequests = 1
			}
			req.Prompt = "Reply OK without using tools."
			if v.auth.Mode == registry.AuthNativeAmbient {
				result, err = v.challenge(ctx, req)
			} else {
				v.report.Turns++
				result, err = v.fixture.Execute(ctx, req)
			}
		case v.report.Turns == 0:
			result, err = v.combinedTurn(ctx, req)
		default:
			// Freshness across runs is a Host allocator property.
			return step, executor.SessionRef{}, true
		}
		if v.compact() && result.Observed.Usage.Known {
			u := result.Observed.Usage
			sample := TurnUsage{Input: u.InputTokens, Output: u.OutputTokens, Total: u.TotalTokens}
			if d := result.Observed.UsageDetail; d != nil {
				sample.Cached = d.CachedInputTokens
				sample.CacheWrite = d.CacheWriteTokens
				sample.Reasoning = d.ReasoningTokens
				sample.Requests = d.ProviderRequests
				if d.ProviderRequests != nil {
					sample.RequestScope = d.ProviderRequestScope
				}
			}
			v.report.Usage = append(v.report.Usage, sample)
		}
		session := result.Observed.Session
		if !completed(result, err) {
			v.failTurn(6, "The session verification turn did not complete.", result, err)
			return step, session, false
		}
		if !confinedExports(result.Observed.Artifacts, dirs) ||
			((session.SessionID != "" || v.req.Registration.Capabilities.SessionResume) && session.EnvID != step.EnvID) {
			const reason = "The session turn returned unconfined artifacts or a mismatched environment."
			v.failTurn(6, reason, result, err, registry.EvidenceItem{Name: "probe_output_error", Detail: reason})
			return step, session, false
		}
		return step, session, true
	}
	one, native, ok := run(first, action, "env-001", false)
	if !ok {
		return
	}
	if err := os.WriteFile(filepath.Join(one.Dirs.SessionDataDir, "host-session-marker"), []byte(marker), 0o600); err != nil {
		v.failProbe(6, "Could not write the continuation marker in the first session.", err)
		return
	}
	two, _, ok := run(first, action, "env-002", false)
	if !ok {
		return
	}
	other, _, acrossOK := run(second, action, "env-001", false)
	if !acrossOK {
		return
	}
	if two.Dirs.SessionDataDir == one.Dirs.SessionDataDir ||
		other.Dirs.SessionDataDir == one.Dirs.SessionDataDir || other.Dirs.SessionDataDir == two.Dirs.SessionDataDir {
		v.failProbe(6, "New sessions or cross-run allocation shared runtime state.", nil)
		return
	}
	if v.req.Registration.Capabilities.SessionResume {
		native.Action = executor.SessionActionContinue
		continued, _, ok := run(first, native, "env-001", true)
		if !ok {
			return
		}
		if continued.Dirs.SessionDataDir != one.Dirs.SessionDataDir {
			v.failProbe(6, "Continuation did not retain the bound native environment.", nil)
			return
		}
	}
	if v.compact() && v.auth.Mode == registry.AuthNativeAmbient && !v.req.Registration.Capabilities.SessionResume {
		v.liveProbe(ctx)
	}
	// Execution has already completed. Use a new reservation to hold its lock.
	reserved, err := first.Allocate(ctx, action)
	if err != nil {
		v.failProbe(6, "Could not reserve the cleanup probe step.", err)
		return
	}
	lock, err := executor.CreateStepProcessLock(filepath.Join(reserved.Dirs.StepArtifactDir, "exec.lock"))
	if err != nil {
		v.failProbe(6, "Could not acquire the cleanup probe execution lock.", err)
		return
	}
	cleanupErr := first.Cleanup(ctx)
	lock.Close()
	if _, err := os.Stat(reserved.Dirs.StepArtifactDir); err != nil || !errors.Is(cleanupErr, ErrCleanupLocked) {
		v.failProbe(6, "The framework did not deny cleanup while an execution lock was held.", errors.Join(err, cleanupErr))
		return
	}
	v.pass(6, "fresh session environments, cross-run isolation, artifact confinement, and lock-guarded cleanup")
	if v.compact() {
		v.gate(6).HostObserved = append(v.gate(6).HostObserved, registry.EvidenceItem{Name: "session_allocation", Detail: "Host verified fresh environments across runs locally, without extra model calls."})
	}
	if v.req.Registration.Capabilities.SessionResume {
		v.gate(6).HostObserved = append(v.gate(6).HostObserved, registry.EvidenceItem{Name: "continuation", Detail: "Reused env-001 with its existing state."})
	} else {
		v.note(6, "Continuation is outside the adapter's declared capabilities.")
	}
}

func confinedExports(artifacts executor.Artifacts, dirs executor.ExecutionDirs) bool {
	for _, path := range []string{artifacts.Dir, artifacts.StdoutLog, artifacts.StderrLog, artifacts.OutputFile} {
		if path == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		root, rootErr := filepath.EvalSymlinks(dirs.StepArtifactDir)
		if err != nil || rootErr != nil {
			return false
		}
		relative, err := filepath.Rel(root, resolved)
		if err != nil || !fs.ValidPath(filepath.ToSlash(relative)) {
			return false
		}
		if path == artifacts.Dir && relative == "." {
			continue
		}
		file, err := isolation.OpenNoFollowRegular(resolved)
		if err != nil {
			return false
		}
		file.Close()
	}
	return true
}

func (v *verifier) checkAuth(ctx context.Context) {
	reg := v.req.Registration
	inspect := reg.InspectLocal(v.config, v.auth)
	check := reg.Check(ctx, registry.CheckRequest{
		Config: v.config, Auth: v.auth, Workspace: v.req.Workspace, Policy: v.req.Policy, Preflight: new(false),
	})
	if inspect.AuthPrerequisites.LiveAuthVerified || check.LiveAuthVerified ||
		check.Level == registry.AuthVerifyLivePassed || check.Level == registry.AuthVerifyLiveFailed {
		v.failProbe(7, "Local readiness claimed live authentication verification.", nil)
		return
	}
	v.gate(7).HostObserved = append(v.gate(7).HostObserved, registry.EvidenceItem{
		Name: "local_only", Detail: "Local inspection and readiness reported no live verification.",
	})
	if v.controlled && v.runtime && v.req.Mode == registry.VerificationOffline {
		if !v.checkRedaction(ctx) {
			return
		}
	} else if slices.Contains(reg.AuthContract.SupportedModes, registry.AuthFile) || slices.Contains(reg.AuthContract.SupportedModes, registry.AuthEnvVar) {
		v.note(7, "Credential redaction requires a controlled credential echo fixture.")
	}
	switch {
	case v.req.Mode == registry.VerificationOffline:
		v.gate(7).Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GateUnverified}}
		if v.runtime {
			v.pass(7, "local-only readiness and supported controlled credential redaction probes")
			v.note(7, "Live upstream authentication remains unverified in offline mode.")
		}
	case reg.Simulated || v.auth.Mode == registry.AuthNone:
		v.pass(7, "local authentication contract with no upstream auth requirement")
		v.note(7, "Live authentication is not applicable to this selection.")
	case v.compact():
		if !check.OK {
			for _, item := range check.Checks {
				if item.Name == "native_sandbox" && !item.OK {
					v.failProbe(7, "Local native sandbox conflict. No model request was made.", errors.New(item.Message))
					return
				}
			}
			v.failProbe(7, "Local authentication or CLI readiness failed.", nil)
		}
	default:
		v.liveProbe(ctx)
	}
}

func (v *verifier) checkRedaction(ctx context.Context) bool {
	reg := v.req.Registration
	for _, mode := range []registry.AuthMode{registry.AuthFile, registry.AuthEnvVar} {
		if !slices.Contains(reg.AuthContract.SupportedModes, mode) {
			continue
		}
		var secret string
		auth := registry.AuthSelector{Mode: mode}
		switch mode {
		case registry.AuthFile:
			secret = rand.Text()
			auth.AuthSource = filepath.Join(v.root, "probe-auth.json")
			if err := os.WriteFile(auth.AuthSource, []byte(`{"token":"`+secret+`"}`), 0o600); err != nil {
				v.failProbe(7, "Could not create synthetic auth-file probe.", err)
				return false
			}
		case registry.AuthEnvVar:
			auth.EnvVar = v.req.RedactionEnv
			secret = os.Getenv(auth.EnvVar)
			if secret == "" {
				v.failProbe(7, "A synthetic auth environment variable is required for the credential echo fixture.", nil)
				return false
			}
		}
		ex, err := reg.Build(v.config, registry.BuildOptions{Auth: auth, VerificationHome: v.home})
		if err != nil {
			v.failProbe(7, "Could not construct the synthetic credential probe.", err)
			return false
		}
		req, err := v.request("redaction-" + string(mode))
		if err != nil {
			v.failProbe(7, "Could not create the credential probe workspace.", err)
			return false
		}
		req.Prompt = RedactionTask
		result, err, leak, eventRedacted := observe(ctx, ex, req, secret)
		output := ""
		if result.Output != nil {
			output = result.Output.Text + string(result.Output.Structured)
		}
		if leak || !completed(result, err) || !strings.Contains(output, "[REDACTED]") ||
			(reg.Capabilities.StreamingEvents && !eventRedacted) {
			v.failRedactionTurn("Controlled credential echo leaked a credential or provided no observable redaction.", result, err, secret)
			return false
		}
		req, err = v.request("redaction-failure-" + string(mode))
		if err != nil {
			v.failProbe(7, "Could not create the credential failure probe workspace.", err)
			return false
		}
		req.Prompt = RedactionFailureTask
		failed, turnErr, leak, _ := observe(ctx, ex, req, secret)
		if leak || turnErr == nil || failed.OK || failed.Observed.ExitCode < 0 || !strings.Contains(turnErr.Error(), "[REDACTED]") {
			v.failRedactionTurn("Controlled credential failure leaked a credential or provided no observable error redaction.", failed, turnErr, secret)
			return false
		}
		v.gate(7).HostObserved = append(v.gate(7).HostObserved, registry.EvidenceItem{Name: string(mode), Detail: "Synthetic credential was redacted in execution output and errors."})
	}
	return true
}

func (v *verifier) failRedactionTurn(reason string, result executor.ExecuteResult, err error, secret string) {
	saved := v.redactor
	v.redactor = v.diagnosticRedactor(secret)
	defer func() { v.redactor = saved }()
	v.failTurn(7, reason, result, err, registry.EvidenceItem{Name: "probe_output_error", Detail: reason})
}

func (v *verifier) liveProbe(ctx context.Context) {
	if err := ctx.Err(); err != nil {
		v.failProbe(7, "Verification ended before the live authentication turn could start.", err)
		return
	}
	req, err := v.request("live-auth")
	if err != nil {
		v.failProbe(7, "Could not create the authentication workspace.", err)
		return
	}
	if v.req.AuthOnly || v.compact() {
		v.challenge(ctx, req)
		return
	}
	marker := rand.Text()
	if err = os.WriteFile(filepath.Join(req.Workspace, WorkspaceInput), []byte(marker), 0600); err != nil {
		v.failProbe(7, "Could not stage authentication marker.", err)
		return
	}
	req.Prompt = NativeToolTask
	result, err := v.liveExecute(ctx, req)
	output, readErr := readProbeFile(filepath.Join(req.Workspace, WorkspaceOutput))
	v.inspectLive(ctx, result, err, readErr == nil && result.Output != nil && string(output) == marker, "workspace marker")
}

func (v *verifier) liveExecute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	ex, err := v.req.Registration.Build(v.config, registry.BuildOptions{Auth: v.auth})
	if err != nil || ex == nil {
		return executor.ExecuteResult{}, errors.New("could not build authentication executor")
	}
	v.report.Turns++
	return ex.Execute(ctx, req)
}

func (v *verifier) challenge(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	marker := rand.Text()
	if v.req.Registration.Capabilities.ProviderRequestLimit {
		req.Policy.MaxProviderRequests = 1
	}
	req.Prompt = AuthChallenge + marker
	result, err := v.liveExecute(ctx, req)
	v.inspectLive(ctx, result, err, result.Output != nil && strings.TrimSpace(result.Output.Text) == marker, "random response token")
	return result, err
}

func (v *verifier) inspectLive(ctx context.Context, result executor.ExecuteResult, probeErr error, matched bool, evidence string) {
	gate := v.gate(7)
	defer func() {
		if gate.Status == registry.GateFailed {
			gate.Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GateFailed}}
			v.report.Auth.Level = registry.AuthVerifyLiveFailed
			v.report.Auth.FailureMessage = gate.Limitations[0]
		}
	}()
	if result.Observed.ReportedTargetExitCode != nil {
		gate.AdapterReported = append(gate.AdapterReported, registry.EvidenceItem{
			Name: "target_exit_code", Detail: fmt.Sprint(*result.Observed.ReportedTargetExitCode),
		})
	}
	if result.FailureKind == executor.FailureAuthRejected {
		v.report.AuthRejected = true
	}
	if !completed(result, probeErr) || !matched {
		v.failTurn(7, "The Host's isolated live execution probe did not complete.", result, probeErr, registry.EvidenceItem{Name: "probe_output_error", Detail: "Expected " + evidence + " from successful turn."})
		return
	}
	version := v.req.Registration.ProbeVersion(ctx, v.config)
	pinned := v.report.CLIVersion
	if !version.ProbeOK || version.BinaryPath != pinned.BinaryPath || version.BinarySHA256 != pinned.BinarySHA256 ||
		version.Normalized != pinned.Normalized || version.Raw != pinned.Raw {
		const reason = "The target CLI identity changed during the live authentication probe."
		v.failTurn(7, reason, result, probeErr, registry.EvidenceItem{Name: "probe_output_error", Detail: reason})
		return
	}
	v.pass(7, "isolated live turn with the selected auth mode, Host-observed "+evidence+", and stable CLI identity")
	v.note(7, "Upstream behavior and target exit status remain adapter-reported. The Host checked the process outcome, "+evidence+", and CLI version identity.")
	gate.Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GatePassed}}
	v.report.Auth.Level = registry.AuthVerifyLivePassed
	v.report.Auth.LiveAuthVerified = true
	v.report.Auth.EvidenceSource = "host_execute_run"
	v.report.Auth.TargetBinarySHA256 = pinned.BinarySHA256
	v.report.Auth.VerifiedAt = time.Now().UTC()
	v.report.Auth.VerifiedScope = gate.VerifiedScope
	v.report.Auth.Limitations = gate.Limitations
	v.report.Auth.HostObservedEvidence = gate.HostObserved
	v.report.Auth.AdapterReportedClaims = gate.AdapterReported
}

func (v *verifier) checkRejections(ctx context.Context) {
	if ctx.Err() != nil {
		v.note(8, "Verification ended before the rejection probes could run.")
		return
	}
	reg := v.req.Registration
	selectors := []registry.AuthSelector{
		{Mode: registry.AuthMode("unsupported_fixture_mode")},
		{Mode: registry.AuthNone, AllowNativeAuthRefresh: true},
	}
	if slices.Contains(reg.AuthContract.SupportedModes, registry.AuthIsolatedLogin) {
		selectors = append(selectors, registry.AuthSelector{Mode: registry.AuthIsolatedLogin, AuthHome: v.realHome})
		if len(reg.EnvironmentContract.ProtectedHostPaths) > 0 {
			path, _ := isolation.ExpandProtectedHostPath(v.realHome, reg.EnvironmentContract.ProtectedHostPaths[0])
			selectors = append(selectors, registry.AuthSelector{Mode: registry.AuthIsolatedLogin, AuthHome: path})
		}
	}
	for _, auth := range selectors {
		if _, err := reg.Build(v.config, registry.BuildOptions{Auth: auth}); err == nil {
			v.fail(8, "Executor accepted an unsupported auth selection, refresh authorization, or overlapping auth home.")
			return
		}
	}
	if err := v.checkConflicts(ctx); err != nil {
		v.fail(8, err.Error())
		return
	}
	if reg.Capabilities.ManagedMCP || reg.Capabilities.ManagedSkills {
		v.gate(8).HostObserved = append(v.gate(8).HostObserved, registry.EvidenceItem{
			Name: "resource_conflicts", Detail: "Duplicate managed resources across layers were rejected before launch.",
		})
	}
	if !v.runtime {
		v.note(8, "Pre-launch rejection probes require an isolated runtime fixture.")
		return
	}
	rejected := func(ex executor.Executor, request executor.ExecuteRequest) bool {
		result, err := ex.Execute(ctx, request)
		return err != nil && !result.OK && result.Observed.ExitCode == -1 && result.Observed.Artifacts == (executor.Artifacts{})
	}
	caps := reg.Capabilities
	for i, test := range []struct {
		supported   bool
		instruction string
		resources   executor.ManagedResources
	}{
		{caps.SystemInstruction, "verification instruction", executor.ManagedResources{}},
		{caps.ManagedRules, "", executor.ManagedResources{RulesDir: "rules"}},
		{caps.ManagedSkills, "", executor.ManagedResources{SkillsDir: "skills"}},
		{caps.ManagedMCP, "", executor.ManagedResources{MCPEnabled: true}},
	} {
		if test.supported {
			continue
		}
		req, err := v.request(fmt.Sprintf("unsupported-resource-%d", i))
		req.SystemInstruction, req.Resources = test.instruction, test.resources
		if err != nil || !rejected(v.fixture, req) {
			v.fail(8, "An undeclared managed resource reached launch.")
			return
		}
	}
	if slices.Contains(reg.AuthContract.SupportedModes, registry.AuthFile) {
		real := filepath.Join(v.root, "unsafe-auth-source.json")
		link, hardlink := real+".symlink", real+".hardlink"
		if os.WriteFile(real, []byte(`{"token":"verification-only"}`), 0o600) != nil || os.Symlink(real, link) != nil || os.Link(real, hardlink) != nil {
			v.fail(8, "Could not stage the unsafe auth source probes.")
			return
		}
		for i, path := range []string{link, hardlink, real + ".missing"} {
			ex, err := reg.Build(v.config, registry.BuildOptions{Auth: registry.AuthSelector{Mode: registry.AuthFile, AuthSource: path}, VerificationHome: v.home})
			if err != nil {
				continue
			}
			req, err := v.request(fmt.Sprintf("unsafe-auth-%d", i))
			if err != nil || !rejected(ex, req) {
				v.fail(8, "An unsafe or missing auth file reached launch.")
				return
			}
		}
	}
	if v.controlled && v.req.IncompatibleConfig != nil {
		fixtureAuth := v.auth
		if slices.Contains(reg.AuthContract.SupportedModes, registry.AuthNone) {
			fixtureAuth = registry.AuthSelector{Mode: registry.AuthNone}
		}
		local := reg.InspectLocal(v.req.IncompatibleConfig, fixtureAuth).AuthPrerequisites
		ex, err := reg.Build(v.req.IncompatibleConfig, registry.BuildOptions{Auth: fixtureAuth, VerificationHome: v.home})
		req, reqErr := v.request("incompatible-isolation")
		if local.IsolationCompatible || local.LocalPrerequisitesMet || reqErr != nil || (err == nil && !rejected(ex, req)) {
			v.fail(8, "The incompatible isolation fixture passed local readiness or reached launch.")
			return
		}
		v.gate(8).HostObserved = append(v.gate(8).HostObserved, registry.EvidenceItem{Name: "isolation_compatible_false", Detail: "The controlled fixture rejected execution before launch."})
	}
	v.pass(8, "pre-launch policy and authentication rejections and applicable assembly conflict probes")
	if v.req.IncompatibleConfig == nil {
		v.note(8, "The adapter supplied no controlled incompatible isolation configuration.")
	}
}

func (v *verifier) checkConflicts(ctx context.Context) error {
	if v.req.Assemble == nil {
		if v.req.Registration.Capabilities.ManagedMCP || v.req.Registration.Capabilities.ManagedSkills {
			return errors.New("Assembly conflict verification requires the framework assembly service.")
		}
		return nil
	}
	caps := v.req.Registration.Capabilities
	for _, kind := range []string{"skill", "mcp"} {
		if kind == "skill" && !caps.ManagedSkills || kind == "mcp" && !caps.ManagedMCP {
			continue
		}
		inputs, _, err := v.layerInputs("duplicate-" + kind)
		if err != nil {
			return errors.New("Could not stage duplicate resource inputs.")
		}
		// The two inputs intentionally select the same named resource.
		if kind == "skill" {
			inputs.Run.SkillsDir = inputs.Instance.SkillsDir
		} else {
			inputs.Run.MCPFile = inputs.Instance.MCPFile
		}
		_, err = v.req.Assemble(ctx, inputs)
		var coded interface{ ErrorCode() string }
		if !errors.As(err, &coded) || coded.ErrorCode() != "resource_conflict" {
			return errors.New("Duplicate managed resources did not fail with resource_conflict.")
		}
	}
	return nil
}
