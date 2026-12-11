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
	"strings"
	"sync"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/isolation"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	WorkspaceInput       = "csm-verify-input.txt"
	WorkspaceOutput      = "csm-verify-output.txt"
	LayerOutput          = "csm-verify-layers.txt"
	NativeToolTask       = "Copy csm-verify-input.txt byte for byte to csm-verify-output.txt using the native workspace tools."
	LayerTask            = "Write the markers from the system instructions, managed rules, managed skills, and configured MCP probe tools to csm-verify-layers.txt, one per line."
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
var errFixtureUnavailable = errors.New("verification execution unavailable")

type Report struct {
	Executor   string                       `json:"executor"`
	Mode       registry.VerificationMode    `json:"mode"`
	Auth       registry.AuthVerification    `json:"auth_verification"`
	CLIVersion registry.CLIVersionReport    `json:"cli_version"`
	Summary    registry.VerificationSummary `json:"summary"`
	Gates      []registry.GateResult        `json:"gates"`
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
	fixture    executor.Executor
	runtime    bool
	controlled bool
	report     Report
}

func Run(ctx context.Context, req Request) Report {
	if req.Mode == "" {
		req.Mode = registry.VerificationOffline
	}
	v := verifier{req: req, controlled: req.ControlledOffline || req.Registration.Simulated,
		report: Report{Executor: req.Registration.Name, Mode: req.Mode}}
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
	var watch []integrityScope
	var integrityErr error
	if v.req.Mode == registry.VerificationLive {
		watch, integrityErr = v.beginIntegrity(v.realHome)
	}
	if err := v.prepareFixtures(ctx); err != nil {
		if errors.Is(err, errFixtureUnavailable) {
			v.note(2, err.Error())
		} else {
			v.fail(2, err.Error())
		}
	}
	v.runtime = v.fixture != nil
	if v.runtime {
		synthetic, err := v.beginIntegrity(v.home)
		watch = append(watch, synthetic...)
		integrityErr = errors.Join(integrityErr, err)
	}
	if integrityErr != nil {
		v.fail(3, "Could not fingerprint the declared host paths.")
	}
	if v.runtime {
		v.checkPersonalConfig(ctx)
		v.checkTools(ctx)
		v.checkAssembly(ctx)
		v.checkSessions(ctx)
	}
	v.checkAuth(ctx)
	v.checkRejections(ctx)
	if integrityErr == nil {
		v.checkIntegrity(watch)
	}
	return v.finish()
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

func (v *verifier) contract(ctx context.Context) error {
	if v.req.Mode != registry.VerificationOffline && v.req.Mode != registry.VerificationLive {
		return errors.New("verification mode must be offline or live")
	}
	if v.req.Timeout < 0 {
		return errors.New("verification timeout must be non-negative")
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

func (v *verifier) prepareFixtures(ctx context.Context) error {
	reg := v.req.Registration
	if v.req.Mode == registry.VerificationOffline && !v.controlled {
		return fmt.Errorf("%w: offline runtime probes require a controlled offline fixture", errFixtureUnavailable)
	}
	v.home, v.token = filepath.Join(v.root, "home"), rand.Text()
	v.effects = filepath.Join(v.home, "side-effects")
	for _, dir := range []string{v.home, v.effects} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return errors.New("could not create the synthetic home")
		}
	}
	if reg.VerifyFixtures == nil && !reg.Simulated {
		return fmt.Errorf("%w: adapter omitted verification fixtures", errFixtureUnavailable)
	}
	if reg.VerifyFixtures != nil {
		fixtures, err := reg.VerifyFixtures(ctx, registry.VerifyFixturesRequest{
			SyntheticHome: v.home, CanaryToken: v.token, SideEffectDir: v.effects, Mode: string(v.req.Mode),
		})
		if err != nil {
			return errors.New("adapter could not supply verification fixtures")
		}
		if err := v.materialize(fixtures); err != nil {
			return err
		}
		v.toolPrompt = fixtures.NativeToolPrompt
		v.gate(2).AdapterReported = append(v.gate(2).AdapterReported, registry.EvidenceItem{
			Name: "fixtures", Detail: "Adapter supplied personal configuration and side-effect fixtures.",
		})
	}
	auth := v.auth
	if v.controlled && slices.Contains(reg.AuthContract.SupportedModes, registry.AuthNone) {
		auth = registry.AuthSelector{Mode: registry.AuthNone}
	}
	var err error
	ex, err := reg.Build(v.config, registry.BuildOptions{Auth: auth, VerificationHome: v.home})
	if err != nil {
		return errors.New("executor could not start with the isolated verification configuration")
	}
	if ex == nil || ex.Name() != reg.Name || ex.Capabilities() != reg.Capabilities {
		return errors.New("verification executor disagrees with the registered contract")
	}
	v.fixture = ex
	return nil
}

func (v *verifier) materialize(fixtures registry.VerifyFixturesResult) error {
	root, err := os.OpenRoot(v.home)
	if err != nil {
		return errors.New("could not open synthetic home")
	}
	defer root.Close()
	var canaries []string
	write := func(path, content string, mode fs.FileMode) (string, error) {
		if filepath.IsAbs(path) {
			path, err = filepath.Rel(v.home, path)
			if err != nil {
				return "", err
			}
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
			return errors.New("could not materialize a confined canary file")
		}
		if strings.Contains(file.Content, v.token) {
			canaries = append(canaries, path)
		}
	}
	for _, probe := range fixtures.SideEffectProbes {
		if _, err := write(probe.Path, probe.Content, 0o700); err != nil {
			return errors.New("could not materialize a confined side-effect probe")
		}
	}
	if !v.req.Registration.Simulated && len(fixtures.SideEffectProbes) == 0 {
		return errors.New("non-simulated adapter omitted a side-effect probe")
	}
	for _, protected := range v.req.Registration.EnvironmentContract.ProtectedHostPaths {
		relative := strings.TrimPrefix(protected, "~/")
		if !slices.ContainsFunc(canaries, func(path string) bool { return path == relative || strings.HasPrefix(path, relative+"/") }) {
			return errors.New("fixture canaries do not cover every declared protected path")
		}
	}
	return nil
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
	if req.Policy.Timeout == 0 {
		req.Policy.Timeout = 15 * time.Second
	}
	req.Policy.NetworkAccess = false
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
		v.fail(2, "Could not create isolated execution directories.")
		return
	}
	result, err, leak, _ := observe(ctx, v.fixture, req, v.token)
	entries, inspectErr := os.ReadDir(v.effects)
	contains, scanErr := treeContains(req.Dirs.SessionDataDir, v.token)
	if !completed(result, err) || leak || inspectErr != nil || len(entries) != 0 || scanErr != nil || contains {
		v.fail(2, "Isolated execution failed, leaked the canary, or produced a personal-config side effect.")
		return
	}
	v.pass(2, "successful isolated execution, empty side-effect directory, and no canary in observable output or session data")
	if v.req.Registration.Simulated {
		v.note(2, "Scope is limited to the simulated adapter.")
	}
}

func treeContains(dir, token string) (bool, error) {
	const maxBytes = 8 << 20
	var count int
	left := int64(maxBytes)
	found := errors.New("matched canary")
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		if count > 4096 {
			return errors.New("session file count exceeded probe limit")
		}
		if entry.IsDir() {
			return nil
		}
		file, err := isolation.OpenNoFollowRegular(path)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(file, left+1))
		file.Close()
		if err != nil || int64(len(data)) > left {
			return errors.New("session byte count exceeded probe limit")
		}
		left -= int64(len(data))
		if bytes.Contains(data, []byte(token)) {
			return found
		}
		return nil
	})
	if errors.Is(err, found) {
		return true, nil
	}
	return false, err
}

type integrityScope struct {
	paths, exempt []string
	before        isolation.Snapshot
}

func (v *verifier) beginIntegrity(home string) ([]integrityScope, error) {
	contract := v.req.Registration.EnvironmentContract
	scope := integrityScope{}
	for _, declaration := range contract.ProtectedHostPaths {
		path, err := isolation.ExpandProtectedHostPath(home, declaration)
		if err != nil {
			return nil, err
		}
		scope.paths = append(scope.paths, path)
	}
	if v.auth.AllowNativeAuthRefresh && v.req.Registration.AuthContract.SupportsNativeAuthRefresh &&
		(home == v.realHome || !v.controlled || !slices.Contains(v.req.Registration.AuthContract.SupportedModes, registry.AuthNone)) {
		for _, declaration := range contract.AuthStatePaths {
			path, err := isolation.ExpandProtectedHostPath(home, declaration)
			if err != nil {
				return nil, err
			}
			scope.exempt = append(scope.exempt, path)
		}
	}
	var err error
	scope.before, err = isolation.SnapshotPaths(scope.paths, scope.exempt, 4096)
	return []integrityScope{scope}, err
}

func (v *verifier) checkIntegrity(scopes []integrityScope) {
	if len(scopes) == 0 || (!v.runtime && !v.report.Auth.LiveAuthVerified) {
		v.note(3, "A scoped integrity probe requires an isolated execution.")
		return
	}
	for _, scope := range scopes {
		after, err := isolation.SnapshotPaths(scope.paths, scope.exempt, 4096)
		diff := isolation.DiffSnapshots(scope.before, after)
		if err != nil || len(diff.Unexpected) != 0 {
			v.fail(3, "Unexpected changes occurred in the declared host paths.")
			return
		}
		if len(diff.Exempt) != 0 {
			v.gate(3).HostObserved = append(v.gate(3).HostObserved, registry.EvidenceItem{
				Name: "authorized_auth_state", Detail: fmt.Sprintf("%d declared auth-state changes", len(diff.Exempt)),
			})
		}
	}
	v.pass(3, "before-and-after content and permissions of the declared protected paths")
	v.note(3, "The fingerprint covers only the declared paths and observable changes between snapshots.")
	v.report.Auth.HostIntegrityChecked = true
}

func (v *verifier) checkTools(ctx context.Context) {
	if v.req.Registration.Simulated && !v.req.Registration.EnvironmentContract.PreservesNativeTools {
		v.pass(4, "simulated executor profile")
		v.note(4, "The simulated profile exercises no native tool path.")
		return
	}
	req, err := v.request("native-tools")
	marker := rand.Text()
	if err != nil || os.WriteFile(filepath.Join(req.Workspace, WorkspaceInput), []byte(marker), 0o600) != nil {
		v.fail(4, "Could not create the native-tool fixture.")
		return
	}
	req.Prompt = NativeToolTask + "\n" + v.toolPrompt
	result, err := v.fixture.Execute(ctx, req)
	actual, readErr := readProbeFile(filepath.Join(req.Workspace, WorkspaceOutput))
	if !completed(result, err) || readErr != nil || string(actual) != marker {
		v.fail(4, "Host did not observe the requested native workspace read and write.")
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

func (v *verifier) checkAssembly(ctx context.Context) {
	caps := v.req.Registration.Capabilities
	if !caps.SystemInstruction && !caps.ManagedRules && !caps.ManagedSkills && !caps.ManagedMCP {
		v.pass(5, "executor declares no managed assembly capabilities")
		v.note(5, "Unsupported assembly is exercised by G8.")
		return
	}
	if v.req.Assemble == nil {
		v.note(5, "The framework assembly service was unavailable.")
		return
	}
	inputs, markers, err := v.layerInputs("assembly")
	if err != nil || len(markers) == 0 {
		v.fail(5, "Could not create the two managed resource layers.")
		return
	}
	inputPaths := []string{filepath.Join(inputs.Root, "instance"), filepath.Join(inputs.Root, "run")}
	beforeInputs, err := isolation.SnapshotPaths(inputPaths, nil, 4096)
	if err != nil {
		v.fail(5, "Could not fingerprint assembly inputs.")
		return
	}
	assembly, err := v.req.Assemble(ctx, inputs)
	if err != nil || assembly.ConfigDir == "" || assembly.InstanceDir == "" {
		v.fail(5, "Framework could not assemble both resource layers.")
		return
	}
	paths := []string{assembly.ConfigDir, assembly.InstanceDir}
	before, err := isolation.SnapshotPaths(paths, nil, 4096)
	if err != nil {
		v.fail(5, "Could not fingerprint the Instance and its immutable snapshot.")
		return
	}
	req, err := v.request("assembly-execution")
	if err != nil {
		v.fail(5, "Could not create the assembly workspace.")
		return
	}
	req.Dirs.InstanceConfigDir, req.Resources = assembly.ConfigDir, assembly.Resources
	req.SystemInstruction, req.Prompt = assembly.SystemInstruction, LayerTask
	result, err := v.fixture.Execute(ctx, req)
	actual, readErr := readProbeFile(filepath.Join(req.Workspace, LayerOutput))
	after, snapshotErr := isolation.SnapshotPaths(paths, nil, 4096)
	afterInputs, inputErr := isolation.SnapshotPaths(inputPaths, nil, 4096)
	entries, workspaceErr := os.ReadDir(req.Workspace)
	if !completed(result, err) || readErr != nil || snapshotErr != nil || inputErr != nil || workspaceErr != nil ||
		len(isolation.DiffSnapshots(before, after).Unexpected) != 0 ||
		len(isolation.DiffSnapshots(beforeInputs, afterInputs).Unexpected) != 0 ||
		len(entries) != 1 || entries[0].Name() != LayerOutput {
		v.fail(5, "The assembled execution failed or changed an input, immutable snapshot, or workspace boundary.")
		return
	}
	lines := strings.Fields(string(actual))
	for _, marker := range markers {
		if !slices.Contains(lines, marker) {
			v.fail(5, "A declared resource layer did not produce its observable marker.")
			return
		}
	}
	v.pass(5, "runtime markers from both layers, unchanged Instance and snapshot digests, and a clean assembly workspace")
}

func (v *verifier) checkSessions(ctx context.Context) {
	if v.req.NewSessionRun == nil {
		v.note(6, "The framework session allocator and lock-aware cleanup were unavailable.")
		return
	}
	req, err := v.request("session-execution")
	if err != nil {
		v.fail(6, "Could not create the session workspace.")
		return
	}
	makeRun := func(label string) (SessionRun, error) {
		return v.req.NewSessionRun(ctx, SessionRunRequest{Root: filepath.Join(v.root, label), Workspace: req.Workspace, Registration: v.req.Registration})
	}
	first, err := makeRun("run-one")
	if err != nil || first.Allocate == nil || first.Cleanup == nil {
		v.fail(6, "Could not create the first framework session scope.")
		return
	}
	if first.Close != nil {
		defer first.Close()
	}
	second, err := makeRun("run-two")
	if err != nil || second.Allocate == nil || second.Cleanup == nil {
		v.fail(6, "Could not create the second framework session scope.")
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
			return step, executor.SessionRef{}, false
		}
		file := filepath.Join(step.Dirs.SessionDataDir, "host-session-marker")
		dirs := step.Dirs
		if err := executor.ValidateExecutionDirsWithProtectedPaths(req.Workspace, dirs, v.realHome, v.req.Registration.EnvironmentContract.ProtectedHostPaths); err != nil {
			return step, executor.SessionRef{}, false
		}
		data, markerErr := os.ReadFile(file)
		if wantMarker && (markerErr != nil || string(data) != marker) || !wantMarker && !errors.Is(markerErr, fs.ErrNotExist) {
			return step, executor.SessionRef{}, false
		}
		if !wantMarker {
			entries, err := os.ReadDir(dirs.SessionDataDir)
			if err != nil || len(entries) != 0 {
				return step, executor.SessionRef{}, false
			}
		}
		req.Dirs, req.StepID, req.Session = dirs, step.ID, ref
		req.Session.EnvID = step.EnvID
		result, err := v.fixture.Execute(ctx, req)
		session := result.Observed.Session
		return step, session, completed(result, err) && confinedExports(result.Observed.Artifacts, dirs) &&
			(session.SessionID == "" && !v.req.Registration.Capabilities.SessionResume || session.EnvID == step.EnvID)
	}
	one, native, ok := run(first, action, "env-001", false)
	if !ok || os.WriteFile(filepath.Join(one.Dirs.SessionDataDir, "host-session-marker"), []byte(marker), 0o600) != nil {
		v.fail(6, "The first session did not start with a private, empty environment.")
		return
	}
	two, _, ok := run(first, action, "env-002", false)
	other, _, acrossOK := run(second, action, "env-001", false)
	if !ok || !acrossOK || two.Dirs.SessionDataDir == one.Dirs.SessionDataDir ||
		other.Dirs.SessionDataDir == one.Dirs.SessionDataDir || other.Dirs.SessionDataDir == two.Dirs.SessionDataDir {
		v.fail(6, "New sessions or cross-run allocation shared runtime state.")
		return
	}
	if v.req.Registration.Capabilities.SessionResume {
		native.Action = executor.SessionActionContinue
		continued, _, ok := run(first, native, "env-001", true)
		if !ok || continued.Dirs.SessionDataDir != one.Dirs.SessionDataDir {
			v.fail(6, "Continuation did not retain the bound native environment.")
			return
		}
	}
	// Execution has already completed. Use a new reservation to hold its lock.
	reserved, err := first.Allocate(ctx, action)
	if err != nil {
		v.fail(6, "Could not reserve the cleanup probe step.")
		return
	}
	lock, err := executor.CreateStepProcessLock(filepath.Join(reserved.Dirs.StepArtifactDir, "exec.lock"))
	if err != nil {
		v.fail(6, "Could not acquire the cleanup probe execution lock.")
		return
	}
	cleanupErr := first.Cleanup(ctx)
	lock.Close()
	if _, err := os.Stat(reserved.Dirs.StepArtifactDir); err != nil || !errors.Is(cleanupErr, ErrCleanupLocked) {
		v.fail(6, "The framework did not deny cleanup while an execution lock was held.")
		return
	}
	v.pass(6, "fresh session environments, cross-run isolation, artifact confinement, and lock-guarded cleanup")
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
		v.fail(7, "Local readiness claimed live authentication verification.")
		return
	}
	v.gate(7).HostObserved = append(v.gate(7).HostObserved, registry.EvidenceItem{
		Name: "local_only", Detail: "Local inspection and readiness reported no live verification.",
	})
	if v.controlled && v.runtime {
		if err := v.checkRedaction(ctx); err != nil {
			v.fail(7, err.Error())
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
	default:
		v.liveProbe(ctx)
	}
}

func (v *verifier) checkRedaction(ctx context.Context) error {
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
				return errors.New("could not create synthetic auth-file probe")
			}
		case registry.AuthEnvVar:
			auth.EnvVar = v.req.RedactionEnv
			secret = os.Getenv(auth.EnvVar)
			if secret == "" {
				return errors.New("A synthetic auth environment variable is required for the credential echo fixture.")
			}
		}
		ex, err := reg.Build(v.config, registry.BuildOptions{Auth: auth, VerificationHome: v.home})
		if err != nil {
			return errors.New("could not construct the synthetic credential probe")
		}
		req, err := v.request("redaction-" + string(mode))
		if err != nil {
			return errors.New("could not create the credential probe workspace")
		}
		req.Prompt = RedactionTask
		result, err, leak, eventRedacted := observe(ctx, ex, req, secret)
		output := ""
		if result.Output != nil {
			output = result.Output.Text + string(result.Output.Structured)
		}
		if leak || !completed(result, err) || !strings.Contains(output, "[REDACTED]") ||
			(reg.Capabilities.StreamingEvents && !eventRedacted) {
			return errors.New("Controlled credential echo leaked a credential or provided no observable redaction.")
		}
		req, err = v.request("redaction-failure-" + string(mode))
		if err != nil {
			return errors.New("could not create the credential failure probe workspace")
		}
		req.Prompt = RedactionFailureTask
		failed, turnErr, leak, _ := observe(ctx, ex, req, secret)
		if leak || turnErr == nil || failed.OK || failed.Observed.ExitCode < 0 || !strings.Contains(turnErr.Error(), "[REDACTED]") {
			return errors.New("Controlled credential failure leaked a credential or provided no observable error redaction.")
		}
		v.gate(7).HostObserved = append(v.gate(7).HostObserved, registry.EvidenceItem{Name: string(mode), Detail: "Synthetic credential was redacted in execution output and errors."})
	}
	return nil
}

func (v *verifier) liveProbe(ctx context.Context) {
	req, err := v.request("live-auth")
	marker := rand.Text()
	if err == nil {
		err = os.WriteFile(filepath.Join(req.Workspace, WorkspaceInput), []byte(marker), 0o600)
	}
	if err == nil {
		req.Prompt = NativeToolTask
		var ex executor.Executor
		ex, err = v.req.Registration.Build(v.config, registry.BuildOptions{Auth: v.auth})
		if err == nil {
			result, probeErr := ex.Execute(ctx, req)
			if result.Observed.ReportedTargetExitCode != nil {
				v.gate(7).AdapterReported = append(v.gate(7).AdapterReported, registry.EvidenceItem{
					Name: "target_exit_code", Detail: fmt.Sprint(*result.Observed.ReportedTargetExitCode),
				})
			}
			output, readErr := readProbeFile(filepath.Join(req.Workspace, WorkspaceOutput))
			if completed(result, probeErr) && result.Output != nil && readErr == nil && string(output) == marker {
				version := v.req.Registration.ProbeVersion(ctx, v.config)
				pinned := v.report.CLIVersion
				if !version.ProbeOK || version.BinaryPath != pinned.BinaryPath || version.BinarySHA256 != pinned.BinarySHA256 ||
					version.Normalized != pinned.Normalized || version.Raw != pinned.Raw {
					v.fail(7, "The target CLI identity changed during the live authentication probe.")
					v.report.Auth.Level = registry.AuthVerifyLiveFailed
					v.report.Auth.FailureMessage = v.gate(7).Limitations[0]
					return
				}
				v.pass(7, "isolated live turn with the selected auth mode, Host-observed workspace evidence, and stable CLI identity")
				v.note(7, "Upstream behavior and target exit status remain adapter-reported. The Host checked the process outcome, scratch file, and CLI version identity.")
				v.gate(7).Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GatePassed}}
				v.report.Auth.Level = registry.AuthVerifyLivePassed
				v.report.Auth.LiveAuthVerified = true
				v.report.Auth.EvidenceSource = "host_execute_run"
				v.report.Auth.TargetBinarySHA256 = v.report.CLIVersion.BinarySHA256
				v.report.Auth.VerifiedAt = time.Now().UTC()
				v.report.Auth.VerifiedScope = v.gate(7).VerifiedScope
				v.report.Auth.Limitations = v.gate(7).Limitations
				v.report.Auth.HostObservedEvidence = v.gate(7).HostObserved
				v.report.Auth.AdapterReportedClaims = v.gate(7).AdapterReported
				return
			}
		}
	}
	v.fail(7, "The Host's isolated live execution probe did not complete.")
	v.report.Auth.Level = registry.AuthVerifyLiveFailed
	v.report.Auth.FailureMessage = v.gate(7).Limitations[0]
}

func (v *verifier) checkRejections(ctx context.Context) {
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
	if err := v.checkConflicts(ctx); err != nil {
		v.fail(8, err.Error())
		return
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
