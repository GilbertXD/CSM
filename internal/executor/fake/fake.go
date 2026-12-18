// Package fake provides a simulated executor backed by a controlled subprocess.
package fake

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

const (
	Name          = "fake"
	WorkerCommand = "__csm-fake-executor"

	ScenarioHappyPath          = "happy_path"
	ScenarioProtocolError      = "protocol_error"
	ScenarioEnvError           = "env_error"
	ScenarioPausedLimit        = "paused_limit"
	ScenarioIdleTimeout        = "idle_timeout"
	ScenarioSlow               = "slow"
	ScenarioTransientThenPass  = "transient_tls_then_pass"
	ScenarioTransientAlways    = "transient_tls_always"
	ScenarioProtocolThenPass   = "protocol_error_then_pass"
	ScenarioProtocolAlways     = "protocol_error_always"
	ScenarioPermanentAuth      = "permanent_auth_error"
	ScenarioDirtyFailThenPass  = "dirty_fail_then_pass"
	ScenarioDirtyPauseThenPass = "dirty_paused_limit_then_pass"
	ScenarioOrphanCrash        = "orphan_grandchild_crash"
	scenarioGrandchild         = "cancel_with_grandchild"
	scenarioCredentialEcho     = "credential_redaction"
	scenarioInterrupted        = "interrupted_turn"
	scenarioSchemaMismatch     = "schema_mismatch"

	workerEnv      = "CSM_FAKE_EXECUTOR_SUBPROCESS"
	grandchildEnv  = "CSM_FAKE_GRANDCHILD_LOCK"
	recoveryKeyEnv = "CSM_FAKE_RECOVERY_KEY"
	echoTokenEnv   = "CSM_FAKE_TEST_TOKEN"

	exitEnvironment = 20
	exitProtocol    = 21
	exitTransient   = 22
	outputName      = "result.json"
	grandchildFile  = "grandchild.lock"
	maxOutputBytes  = 1 << 20
)

// Config may override the helper executable and its argument prefix. By
// default the current executable handles WorkerCommand via MaybeRunWorker.
type Config struct {
	Binary   string
	Args     []string
	Scenario string
}

type Executor struct {
	config Config
	// Only package tests can enable an emulated capability profile.
	capabilityProfile *executor.Capabilities
}

var _ executor.Executor = (*Executor)(nil)

func New(config Config) *Executor {
	if config.Scenario == "" {
		config.Scenario = ScenarioHappyPath
	}
	if len(config.Args) == 0 {
		config.Args = []string{WorkerCommand}
	}
	config.Args = slices.Clone(config.Args)
	return &Executor{config: config}
}

func (*Executor) Name() string { return Name }

func (f *Executor) Capabilities() executor.Capabilities {
	if f.capabilityProfile != nil {
		return *f.capabilityProfile
	}
	return executor.Capabilities{
		OutputSchema: true, StreamingEvents: true, SessionResume: true, InterruptedTurnRecovery: true,
		PausedLimit: true,
	}
}

func (f *Executor) Preflight(ctx context.Context, req executor.PreflightRequest) error {
	_, err := f.preflight(ctx, req, executor.ManagedResources{})
	if err == nil {
		return nil
	}
	return redactFailure(err, runtimeRedactor(req.Policy.Env))
}

func (f *Executor) validatePolicy(policy executor.Policy, resources executor.ManagedResources) error {
	if err := executor.ValidatePolicy(f.Capabilities(), policy, resources); err != nil {
		return err
	}
	return executor.ValidateSecurityDefaults(securityDefaults(), policy)
}

func (f *Executor) preflight(ctx context.Context, req executor.PreflightRequest, resources executor.ManagedResources) (string, error) {
	if err := f.validatePolicy(req.Policy, resources); err != nil {
		return "", err
	}
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", failure(executor.OutcomeTimedOut, executor.FailureTimeout, "fake executor deadline exceeded")
		}
		return "", failure(executor.OutcomeCanceled, executor.FailureCanceled, "fake executor canceled")
	}
	if !validScenario(f.config.Scenario) {
		return "", envFailure("unknown fake executor scenario")
	}
	path := f.config.Binary
	if path == "" {
		var err error
		path, err = os.Executable()
		if err != nil {
			return "", envFailure(fmt.Sprintf("resolve fake helper: %v", err))
		}
	}
	path, err := exec.LookPath(path)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return "", failure(executor.OutcomeFailed, executor.FailureBinaryNotFound, fmt.Sprintf("find fake helper: %v", err))
	}
	if err != nil {
		return "", envFailure(fmt.Sprintf("find fake helper: %v", err))
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", envFailure(fmt.Sprintf("resolve fake helper path: %v", err))
	}
	return path, nil
}

func (f *Executor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	boundary := executor.SecurityBoundary{
		SandboxMode:   "none",
		ApprovalMode:  "never",
		WorkspacePath: req.Workspace,
		Notes:         []string{"Fake Executor simulates agent work in a local subprocess."},
	}
	result := executor.ExecuteResult{
		Executor: Name, Simulated: true,
		Observed: executor.ObservedExecution{StepID: req.StepID, ExitCode: -1, SecurityBoundary: boundary},
	}
	redactor := runtimeRedactor(req.Policy.Env)
	fail := func(err error) (executor.ExecuteResult, error) {
		typed := redactFailure(err, redactor)
		// Only the built-in, deliberately malformed test reply is known to
		// have no external effects. Never trust a custom worker on this basis.
		if f.config.Scenario == ScenarioProtocolError && f.config.Binary == "" && slices.Equal(f.config.Args, []string{WorkerCommand}) && typed.Kind == executor.FailureProtocolError {
			typed.ReplaySafe = true
		}
		result.Retryable = typed.Retryable
		result.OK, result.Outcome, result.FailureKind, result.FailureMessage = false, typed.Outcome, typed.Kind, typed.Error()
		result.Observed.TimedOut = typed.Kind == executor.FailureTimeout
		result.Observed.IdleTimedOut = typed.Kind == executor.FailureIdleTimeout
		result.Observed.Canceled = typed.Kind == executor.FailureCanceled
		return result, typed
	}

	caps := f.Capabilities()
	if err := executor.ValidateOutputRequest(caps, req.OutputSchema, req.RequireOutputSchema); err != nil {
		return fail(err)
	}
	if err := executor.ValidateExecutionPolicy(caps, req); err != nil {
		return fail(err)
	}
	binary, err := f.preflight(ctx, executor.PreflightRequest{Workspace: req.Workspace, Policy: req.Policy}, req.Resources)
	if err != nil {
		return fail(err)
	}
	if err := executor.ValidateSessionRequest(caps, req.Session); err != nil {
		return fail(err)
	}
	if req.Session.Executor != "" && req.Session.Executor != Name {
		return fail(failure(executor.OutcomePolicyUnsupported, executor.FailurePolicyUnsupported, "session belongs to another executor"))
	}
	if req.Dirs.InstanceConfigDir == "" || req.Dirs.SessionDataDir == "" {
		return fail(envFailure("fake executor requires instance config and session data directories"))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(envFailure("could not resolve host home"))
	}
	if err := executor.ValidateExecutionDirsWithProtectedPaths(req.Workspace, req.Dirs, home, nil); err != nil {
		return fail(err)
	}
	// Worker arguments are absolute because the child starts in Workspace.
	for _, dir := range []*string{&req.Dirs.InstanceConfigDir, &req.Dirs.SessionDataDir, &req.Dirs.StepArtifactDir} {
		*dir, err = filepath.Abs(*dir)
		if err != nil {
			return fail(envFailure(fmt.Sprintf("resolve fake executor directory: %v", err)))
		}
	}
	if req.Session.Action == "" {
		req.Session.Action = executor.SessionActionNew
	}
	outputPath := filepath.Join(req.Dirs.StepArtifactDir, outputName)
	args := append(slices.Clone(f.config.Args),
		"-scenario", f.config.Scenario,
		"-config-dir", req.Dirs.InstanceConfigDir,
		"-session-dir", req.Dirs.SessionDataDir,
		"-session-id", req.Session.SessionID,
		"-session-action", string(req.Session.Action),
		"-step-id", req.StepID,
		"-parent-pid", fmt.Sprint(os.Getpid()),
		"-o", outputPath,
	)
	schema := bytes.TrimSpace(req.OutputSchema)
	if !caps.OutputSchema {
		schema = nil
	}
	if len(schema) > 0 {
		if len(schema) > maxOutputBytes {
			return fail(envFailure("fake executor schema exceeds size limit"))
		}
		if err := ensurePrivateDir(req.Dirs.StepArtifactDir); err != nil {
			return fail(envFailure(fmt.Sprintf("prepare fake executor artifacts: %v", err)))
		}
		path := filepath.Join(req.Dirs.StepArtifactDir, "schema.json")
		if err := writePrivateFile(path, schema); err != nil {
			return fail(envFailure(fmt.Sprintf("write fake executor schema: %v", err)))
		}
		args = append(args, "-schema", path)
	}
	env := make(map[string]string, len(req.Policy.Env)+3)
	for name, value := range req.Policy.Env {
		env[name] = value
	}
	env[workerEnv], env[grandchildEnv], env[recoveryKeyEnv] = "1", "", req.Session.RecoveryKey
	req.Policy.Env = env
	redactor = runtimeRedactor(env)

	// The standalone fake contract has a fixed artifact set. CSM's managed
	// steps carry an intent and opt in to inherited process tracking.
	var lockPath string
	if _, err := os.Lstat(filepath.Join(req.Dirs.StepArtifactDir, "intent.json")); err == nil || f.config.Scenario == ScenarioOrphanCrash {
		lockPath = filepath.Join(req.Dirs.StepArtifactDir, "exec.lock")
	}
	observed, err := executor.RunProcess(ctx, executor.ProcessRequest{
		ProcessLockPath: lockPath,
		ExecuteRequest:  req, Path: binary, Args: args, ClassifyLine: classifyLine,
	})
	if f.capabilityProfile != nil {
		boundary.NativeSandboxEnforced = f.capabilityProfile.NativeSandbox && req.Policy.RequireNativeSandbox
		boundary.NetworkIsolated = f.capabilityProfile.NetworkIsolation && req.Policy.RequireNetworkIsolation
		boundary.Notes = append(boundary.Notes, "Test profile emulates capability reporting.")
	}
	observed.SecurityBoundary = boundary
	result.Observed = observed
	if err != nil {
		var typed *executor.ExecutionError
		if errors.As(err, &typed) && typed.Kind == executor.FailureExecutionError {
			switch observed.ExitCode {
			case exitEnvironment:
				return fail(envFailure("fake worker environment error: " + strings.TrimSpace(observed.StderrTail)))
			case exitTransient:
				return fail(executor.TransientUpstreamError("scripted upstream TLS handshake timeout"))
			case exitProtocol:
				return fail(protocolFailure("fake worker protocol error: " + strings.TrimSpace(observed.StderrTail)))
			}
		}
		return fail(err)
	}

	reply, err := readWorkerReply(outputPath)
	if err != nil {
		return fail(protocolFailure(fmt.Sprintf("read fake worker result: %v", err)))
	}
	result.Observed.Artifacts.OutputFile = outputPath
	if err := validateReply(reply, req.Session); err != nil {
		return fail(err)
	}
	result.Observed.Session = reply.Session
	result.Observed.Session.EnvID = req.Session.EnvID
	result.Observed.Usage = reply.Usage
	if reply.Outcome == executor.OutcomePausedLimit {
		output := redactor.AgentOutput(executor.AgentOutput{Text: reply.Text})
		result.Output = &output
		return fail(failure(executor.OutcomePausedLimit, executor.FailurePausedLimit, reply.Text))
	}
	output := executor.AgentOutput{Text: reply.Text}
	if len(schema) > 0 {
		data, err := executor.ValidateJSONPayload([]byte(reply.Structured), maxOutputBytes)
		if err != nil {
			return fail(protocolFailure("fake worker structured output format: " + err.Error()))
		}
		if err := executor.ValidateStructuredOutput(schema, data); err != nil {
			return fail(protocolFailure("fake worker structured output schema: " + err.Error()))
		}
		output = executor.AgentOutput{Structured: data}
	}
	clean := redactor.AgentOutput(output)
	if len(output.Structured) > 0 && !bytes.Equal(output.Structured, clean.Structured) {
		if err := executor.ValidateStructuredOutput(schema, clean.Structured); err != nil {
			return fail(protocolFailure("redacted fake worker output schema: " + err.Error()))
		}
	}
	result.Output = &clean
	result.OK, result.Outcome, result.FailureKind = true, executor.OutcomeCompleted, executor.FailureNone
	return result, nil
}

func validScenario(scenario string) bool {
	switch scenario {
	case ScenarioHappyPath, ScenarioProtocolError, ScenarioEnvError, ScenarioPausedLimit, ScenarioIdleTimeout,
		ScenarioSlow, scenarioGrandchild, scenarioCredentialEcho, scenarioInterrupted,
		ScenarioTransientThenPass, ScenarioTransientAlways, ScenarioProtocolThenPass, ScenarioProtocolAlways,
		ScenarioPermanentAuth, ScenarioDirtyFailThenPass, ScenarioDirtyPauseThenPass, ScenarioOrphanCrash, scenarioSchemaMismatch:
		return true
	default:
		return false
	}
}

func runtimeRedactor(overrides map[string]string) executor.Redactor {
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok {
			env[name] = value
		}
	}
	for name, value := range overrides {
		env[name] = value
	}
	return executor.NewRedactor(env)
}

func failure(outcome executor.OutcomeStatus, kind executor.FailureKind, message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: outcome, Kind: kind, Message: message}
}

func envFailure(message string) *executor.ExecutionError {
	return failure(executor.OutcomeFailed, executor.FailureEnvError, message)
}

func protocolFailure(message string) *executor.ExecutionError {
	return failure(executor.OutcomeInvalidResult, executor.FailureProtocolError, message)
}

func redactFailure(err error, redactor executor.Redactor) *executor.ExecutionError {
	var typed *executor.ExecutionError
	if errors.As(err, &typed) {
		clean := *typed
		clean.Message = redactor.String(typed.Error())
		return &clean
	}
	return failure(executor.OutcomeFailed, executor.FailureExecutionError, redactor.String(err.Error()))
}

type workerEvent struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func classifyLine(line string) (executor.Event, bool) {
	var event workerEvent
	if json.Unmarshal([]byte(line), &event) == nil && event.Type != "" {
		if event.Type == "progress" {
			return executor.Event{Kind: executor.EventProgress, Message: event.Message, RawType: event.Type}, true
		}
		return executor.Event{Kind: executor.EventLog, Message: event.Message, RawType: event.Type}, false
	}
	return executor.Event{Kind: executor.EventLog, Message: line}, false
}

type workerReply struct {
	Outcome    executor.OutcomeStatus `json:"outcome"`
	Text       string                 `json:"text"`
	Structured string                 `json:"structured,omitempty"`
	Session    executor.SessionRef    `json:"session"`
	Usage      executor.Usage         `json:"usage"`
}

func readWorkerReply(path string) (workerReply, error) {
	var reply workerReply
	data, err := readPrivateFile(path, maxOutputBytes)
	if err != nil {
		return reply, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&reply); err != nil {
		return reply, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return reply, errors.New("expected a single result object")
	}
	return reply, nil
}

func validateReply(reply workerReply, expected executor.SessionRef) error {
	if (reply.Outcome != executor.OutcomeCompleted && reply.Outcome != executor.OutcomePausedLimit) ||
		strings.TrimSpace(reply.Text) == "" {
		return protocolFailure("fake worker returned an invalid outcome or empty text")
	}
	actual := reply.Session
	if actual.Executor != Name || actual.Action != expected.Action ||
		(expected.Action != executor.SessionActionNew && actual.SessionID != expected.SessionID) {
		return protocolFailure("fake worker returned an inconsistent session reference")
	}
	if actual.SessionID == "" {
		if reply.Outcome != executor.OutcomePausedLimit || actual.RecoveryKey != "" {
			return protocolFailure("fake worker returned an empty session ID")
		}
	} else if !validSessionID(actual.SessionID) {
		return protocolFailure("fake worker returned an invalid session ID")
	}
	return nil
}

type sampleSchema struct {
	Type       json.RawMessage            `json:"type"`
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
	Additional json.RawMessage            `json:"additionalProperties"`
	Enum       []json.RawMessage          `json:"enum"`
	Items      json.RawMessage            `json:"items"`
}

// sampleJSON generates an example from a validated schema. Where the schema
// allows it, the example includes the worker's message in a string value.
func sampleJSON(raw, message json.RawMessage) json.RawMessage {
	switch string(bytes.TrimSpace(raw)) {
	case "", "true":
		return message
	case "false":
		return nil
	}
	var schema sampleSchema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil
	}
	if len(schema.Enum) > 0 {
		for _, value := range schema.Enum {
			if executor.ValidateStructuredOutput(raw, value) == nil {
				return value
			}
		}
		return nil
	}
	var types []string
	if len(schema.Type) == 0 {
		// Try a useful shape when keywords imply one. Without a type
		// constraint the message itself is also a valid example.
		if len(schema.Properties) > 0 || len(schema.Required) > 0 {
			if value := schema.sampleObject(message); value != nil {
				return value
			}
		}
		if len(schema.Items) > 0 {
			return schema.sampleType("array", message)
		}
		return message
	}
	if json.Unmarshal(schema.Type, &types) != nil {
		var name string
		if json.Unmarshal(schema.Type, &name) != nil {
			return nil
		}
		types = []string{name}
	}
	var first json.RawMessage
	for _, name := range types {
		value := schema.sampleType(name, message)
		if bytes.Contains(value, message) {
			return value
		}
		if first == nil {
			first = value
		}
	}
	return first
}

func (s sampleSchema) sampleType(name string, message json.RawMessage) json.RawMessage {
	switch name {
	case "string":
		return message
	case "object":
		return s.sampleObject(message)
	case "array":
		item := sampleJSON(s.Items, message)
		if item == nil {
			return json.RawMessage("[]")
		}
		data, _ := json.Marshal([]json.RawMessage{item})
		return data
	case "integer", "number":
		return json.RawMessage("0")
	case "boolean":
		return json.RawMessage("false")
	case "null":
		return json.RawMessage("null")
	default:
		return nil
	}
}

func (s sampleSchema) sampleObject(message json.RawMessage) json.RawMessage {
	object := make(map[string]json.RawMessage, len(s.Required))
	hasMessage := false
	for _, name := range s.Required {
		property, declared := s.Properties[name]
		if !declared {
			property = s.Additional
		}
		value := sampleJSON(property, message)
		if value == nil {
			return nil
		}
		object[name] = value
		hasMessage = hasMessage || bytes.Contains(value, message)
	}
	if !hasMessage {
		for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
			if _, required := object[name]; required {
				continue
			}
			if value := sampleJSON(s.Properties[name], message); bytes.Contains(value, message) {
				object[name] = value
				break
			}
		}
	}
	data, _ := json.Marshal(object)
	return data
}

// MaybeRunWorker is the hidden helper entry point for an executable hosting the
// Fake Executor. Both its command and the runtime marker must be present.
func MaybeRunWorker(args []string, stdin io.Reader, stdout, stderr io.Writer) (code int, handled bool) {
	if len(args) == 0 || args[0] != WorkerCommand || os.Getenv(workerEnv) != "1" {
		return 0, false
	}
	if lockPath, ok := strings.CutPrefix(os.Getenv(grandchildEnv), "orphan:"); ok {
		return runOrphan(lockPath), true
	}
	if lockPath := os.Getenv(grandchildEnv); lockPath != "" {
		return runGrandchild(lockPath, stdout, stderr), true
	}
	return runWorker(args[1:], stdin, stdout, stderr), true
}

type workerOptions struct {
	scenario, output, configDir, sessionDir, sessionID, action string
	schema                                                     string
	stepID                                                     string
	parentPID                                                  int
}

func runWorker(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var opts workerOptions
	flags := flag.NewFlagSet(WorkerCommand, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.scenario, "scenario", "", "fixture scenario")
	flags.StringVar(&opts.output, "o", "", "output file")
	flags.StringVar(&opts.schema, "schema", "", "structured output schema file")
	flags.StringVar(&opts.configDir, "config-dir", "", "instance configuration directory")
	flags.StringVar(&opts.sessionDir, "session-dir", "", "session data directory")
	flags.StringVar(&opts.sessionID, "session-id", "", "session identifier")
	flags.StringVar(&opts.action, "session-action", "", "session action")
	flags.StringVar(&opts.stepID, "step-id", "", "workflow step identifier")
	flags.IntVar(&opts.parentPID, "parent-pid", 0, "executor process ID")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || opts.parentPID <= 0 ||
		opts.output == "" || opts.configDir == "" || opts.sessionDir == "" || !validScenario(opts.scenario) {
		fmt.Fprintln(stderr, "invalid fake worker arguments")
		return exitEnvironment
	}
	stop := watchParent(opts.parentPID)
	defer stop()

	// Digest the prompt without storing its plaintext or buffering its length.
	digest := sha256.New()
	if _, err := io.Copy(digest, stdin); err != nil {
		fmt.Fprintln(stderr, "read fake worker prompt:", err)
		return exitEnvironment
	}
	return executeWorker(opts, hex.EncodeToString(digest.Sum(nil)), stdout, stderr)
}

func executeWorker(opts workerOptions, promptDigest string, stdout, stderr io.Writer) int {
	emit := func(kind, message string) {
		_ = json.NewEncoder(stdout).Encode(workerEvent{Type: kind, Message: message})
	}

	switch opts.scenario {
	case ScenarioTransientThenPass, ScenarioDirtyFailThenPass, ScenarioProtocolThenPass, ScenarioDirtyPauseThenPass:
		// The scripted fault is once per run. The attempt sequence survives
		// retries and pauses that intentionally allocate a fresh session.
		if opts.stepID != "" && opts.stepID != "step-001-fake" {
			if opts.action != string(executor.SessionActionNew) {
				fmt.Fprintln(stderr, "retry fixture requires a new session")
				return exitEnvironment
			}
			opts.scenario = ScenarioHappyPath
		}
	}
	switch opts.scenario {
	case ScenarioTransientThenPass, ScenarioTransientAlways, ScenarioDirtyFailThenPass,
		ScenarioProtocolThenPass, ScenarioProtocolAlways, ScenarioDirtyPauseThenPass, ScenarioOrphanCrash:
		if err := os.WriteFile("failed-edit.txt", []byte("half-finished simulated edit\n"), 0o600); err != nil {
			fmt.Fprintln(stderr, err)
			return exitEnvironment
		}
		switch opts.scenario {
		case ScenarioProtocolThenPass, ScenarioProtocolAlways:
			return exitProtocol
		case ScenarioDirtyPauseThenPass:
			opts.scenario = ScenarioPausedLimit
		case ScenarioOrphanCrash:
			return spawnOrphan(filepath.Dir(opts.output), stderr)
		default:
			return exitTransient
		}
	case ScenarioPermanentAuth:
		fmt.Fprintln(stderr, "upstream HTTP 401 unauthorized")
		return exitEnvironment
	case ScenarioEnvError:
		fmt.Fprintln(stderr, "scripted environment failure", os.Getenv(echoTokenEnv))
		return exitEnvironment
	case ScenarioIdleTimeout:
		for range 3000 {
			emit("log", "fake worker log")
			fmt.Fprintln(stderr, "fake worker diagnostic")
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprintln(stderr, "no idle timer stopped the fake worker")
		return exitEnvironment
	case scenarioGrandchild:
		return spawnGrandchild(filepath.Join(filepath.Dir(opts.output), grandchildFile), stdout, stderr)
	}

	emit("progress", "fake worker started")
	if opts.scenario == ScenarioSlow {
		for range 60 {
			time.Sleep(250 * time.Millisecond)
			emit("progress", "fake worker simulated progress")
		}
	}
	if opts.scenario == ScenarioProtocolError && opts.schema == "" {
		if err := writePrivateFile(opts.output, []byte("{malformed")); err != nil {
			fmt.Fprintln(stderr, err)
			return exitEnvironment
		}
		return 0
	}

	reply := workerReply{
		Outcome: executor.OutcomeCompleted,
		Text:    "Fake Executor simulated agent work.",
		Session: executor.SessionRef{Executor: Name, Action: executor.SessionAction(opts.action)},
		Usage:   executor.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30, Known: true},
	}
	if opts.scenario == scenarioCredentialEcho {
		token := os.Getenv(echoTokenEnv)
		emit("progress", "fake worker credential: "+token)
		fmt.Fprintln(stderr, "fake diagnostic:", token)
		reply.Text += " Credential: " + token
	}
	if opts.scenario != ScenarioPausedLimit || reply.Session.Action != executor.SessionActionNew {
		code, err := setupWorkerSession(opts, promptDigest, &reply)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return code
		}
	}
	if opts.scenario == ScenarioPausedLimit {
		reply.Outcome = executor.OutcomePausedLimit
		reply.Text = "Fake Executor reached a scripted usage limit."
	}
	if opts.schema != "" && reply.Outcome == executor.OutcomeCompleted {
		switch opts.scenario {
		case ScenarioProtocolError:
			reply.Structured = "{malformed"
		case scenarioSchemaMismatch:
			reply.Structured = "true"
		default:
			schema, err := readPrivateFile(opts.schema, maxOutputBytes)
			if err != nil {
				fmt.Fprintln(stderr, "read fake worker schema:", err)
				return exitEnvironment
			}
			message, _ := json.Marshal(reply.Text)
			reply.Structured = string(sampleJSON(schema, message))
			if reply.Structured == "" {
				fmt.Fprintln(stderr, "fake worker could not generate output for schema")
				return exitProtocol
			}
		}
	}
	if err := writeJSONFile(opts.output, reply); err != nil {
		fmt.Fprintln(stderr, "write fake worker result:", err)
		return exitEnvironment
	}
	emit("progress", "fake worker produced a result")
	return 0
}

type sessionData struct {
	PromptDigest string `json:"prompt_sha256"`
	RecoveryKey  string `json:"recovery_key,omitempty"`
}

func setupWorkerSession(opts workerOptions, promptDigest string, reply *workerReply) (int, error) {
	for _, dir := range []string{opts.configDir, opts.sessionDir} {
		if err := ensurePrivateDir(dir); err != nil {
			return exitEnvironment, err
		}
	}
	switch reply.Session.Action {
	case executor.SessionActionNew:
		id := rand.Text()
		data := sessionData{PromptDigest: promptDigest}
		if opts.scenario == scenarioInterrupted {
			data.RecoveryKey = rand.Text()
			reply.Session.RecoveryKey = data.RecoveryKey
			reply.Session.RecoveryKind = "fake_interrupted_turn"
			reply.Outcome = executor.OutcomePausedLimit
			reply.Text = "Fake Executor paused a simulated turn."
		}
		if err := writeJSONFile(sessionPath(opts.sessionDir, id), data); err != nil {
			return exitEnvironment, err
		}
		reply.Session.SessionID = id
	case executor.SessionActionContinue, executor.SessionActionRecoverTurn:
		if !validSessionID(opts.sessionID) {
			return exitProtocol, errors.New("invalid fake session ID")
		}
		data, err := readPrivateFile(sessionPath(opts.sessionDir, opts.sessionID), maxOutputBytes)
		if err != nil {
			return exitProtocol, fmt.Errorf("read persisted fake session: %w", err)
		}
		var session sessionData
		if err := json.Unmarshal(data, &session); err != nil || session.PromptDigest == "" {
			return exitProtocol, errors.New("invalid persisted fake session")
		}
		if reply.Session.Action == executor.SessionActionRecoverTurn {
			key := os.Getenv(recoveryKeyEnv)
			if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(session.RecoveryKey)) != 1 {
				return exitProtocol, errors.New("recovery key does not match the interrupted fake turn")
			}
		}
		reply.Session.SessionID = opts.sessionID
		reply.Text += " Persisted prompt SHA-256: " + session.PromptDigest
	default:
		return exitProtocol, errors.New("unsupported fake session action")
	}
	return 0, nil
}

func sessionPath(dir, id string) string { return filepath.Join(dir, id+".json") }

func validSessionID(id string) bool {
	if len(id) < 26 || len(id) > 128 {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < '2' || r > '7')
	})
}

func ensurePrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%q must be a private 0700 directory", path)
	}
	return nil
}

func writeJSONFile(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writePrivateFile(path, data)
}

func writePrivateFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

func readPrivateFile(path string, maxBytes int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("%q must be a private 0600 regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New("fake worker file exceeds size limit")
	}
	return data, err
}

func spawnGrandchild(path string, stdout, stderr io.Writer) int {
	binary, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitEnvironment
	}
	cmd := exec.Command(binary, os.Args[1:]...)
	cmd.Env = append(os.Environ(), grandchildEnv+"="+path)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(stderr, "fake grandchild:", err)
		return exitEnvironment
	}
	return 0
}

func runGrandchild(path string, stdout, stderr io.Writer) int {
	// Keep the lock through SIGINT so the suite exercises escalation to SIGKILL.
	signal.Ignore(syscall.SIGINT)
	lock, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitEnvironment
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		fmt.Fprintln(stderr, err)
		return exitEnvironment
	}
	_ = json.NewEncoder(stdout).Encode(workerEvent{Type: "progress", Message: "fake grandchild ready"})
	for {
		time.Sleep(time.Second)
	}
}

func watchParent(parentPID int) func() {
	check := func() {
		if os.Getppid() == parentPID {
			return
		}
		// RunProcess makes the worker a group leader. Guard the group kill
		// so manual execution cannot signal a shared process group.
		if group, err := syscall.Getpgid(0); err == nil && group == os.Getpid() {
			_ = syscall.Kill(-group, syscall.SIGKILL)
		}
		os.Exit(exitEnvironment)
	}
	check()
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				check()
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

func spawnOrphan(dir string, stderr io.Writer) int {
	binary, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitEnvironment
	}
	cmd := exec.Command(binary, os.Args[1:]...)
	cmd.Env = append(os.Environ(), grandchildEnv+"=orphan:"+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	lock := os.NewFile(3, "inherited exec.lock")
	cmd.ExtraFiles = []*os.File{lock}
	defer lock.Close()
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(stderr, err)
		return exitEnvironment
	}
	return exitEnvironment
}

func runOrphan(dir string) int {
	if err := writePrivateFile(filepath.Join(dir, "orphan-ready"), nil); err != nil {
		return exitEnvironment
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "orphan-release")); err == nil {
			return 0
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0
}
