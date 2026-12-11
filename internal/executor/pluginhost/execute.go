package pluginhost

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/cepp"
)

const (
	rpcID             = 1
	cancelWriteBudget = 30 * time.Millisecond
	cancelGrace       = 75 * time.Millisecond
	pipeDrainBudget   = 250 * time.Millisecond
	defaultStderrTail = 16 << 10
)

func (e *pluginExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (result executor.ExecuteResult, err error) {
	result = executor.ExecuteResult{
		Executor: e.Name(), Simulated: e.record.Manifest.Simulated,
		Observed: executor.ObservedExecution{StepID: req.StepID, ExitCode: -1},
	}
	redactor := executor.NewRedactor(nil)
	hostObserved := true
	defer func() {
		if failure, ok := err.(*executor.ExecutionError); ok {
			failure.Message = redactor.String(failure.Message)
			result.Outcome, result.FailureKind, result.FailureMessage, result.Retryable =
				failure.Outcome, failure.Kind, failure.Message, failure.Retryable
			result.Observed.TimedOut = hostObserved && failure.Kind == executor.FailureTimeout
			result.Observed.IdleTimedOut = hostObserved && failure.Kind == executor.FailureIdleTimeout
			result.Observed.Canceled = hostObserved && failure.Kind == executor.FailureCanceled
		}
	}()
	if ctx.Err() != nil {
		return result, contextFailure(ctx.Err())
	}
	if err := e.validateExecute(req); err != nil {
		return result, err
	}
	launchEnv := e.launchEnv(req.Policy.Env)
	secrets := slices.Collect(maps.Values(launchEnv))
	redactor = executor.NewRedactorForValues(secrets)
	params := executeParams(e, req, launchEnv)
	frame, err := cepp.EncodeRequest(rpcID, cepp.MethodExecuteRun, params)
	if err != nil {
		return result, protocolError(err.Error())
	}

	var cancel context.CancelFunc
	if req.Policy.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, req.Policy.Timeout)
		defer cancel()
	}
	dir := filepath.Clean(req.Dirs.StepArtifactDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return result, executionFailure(executor.FailureEnvError, "could not create plugin artifact directory")
	}
	root, err := os.OpenRoot(req.Dirs.StepArtifactDir)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "could not open plugin artifact directory")
	}
	defer root.Close()
	// Inspect the final path component even if the request ends in a separator or dot.
	pathInfo, pathErr := os.Lstat(dir)
	rootInfo, rootErr := root.Stat(".")
	if pathErr != nil || rootErr != nil || !pathInfo.IsDir() || !os.SameFile(pathInfo, rootInfo) || rootInfo.Mode().Perm() != 0o700 {
		return result, executionFailure(executor.FailureEnvError, "plugin artifact directory must be a private 0700 directory")
	}
	lock, err := executor.CreateStepProcessLock(filepath.Join(dir, "exec.lock"))
	if err != nil {
		return result, executionFailure(executor.FailureLockConflict, "could not acquire plugin execution lock")
	}
	defer lock.Close()
	stderrLog, err := root.OpenFile("plugin.stderr.log", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return result, executionFailure(executor.FailureEnvError, "could not create plugin stderr log")
	}
	defer stderrLog.Close()
	result.Observed.Artifacts.Dir = req.Dirs.StepArtifactDir
	result.Observed.Artifacts.StderrLog = filepath.Join(dir, "plugin.stderr.log")
	result.Observed.SecurityBoundary.WorkspacePath = req.Workspace

	var stdin, stdout, stderr pipe
	for _, p := range []*pipe{&stdin, &stdout, &stderr} {
		p.read, p.write, err = os.Pipe()
		if err != nil {
			return result, executionFailure(executor.FailureEnvError, "could not create plugin pipe")
		}
		defer p.read.Close()
		defer p.write.Close()
	}
	cmd := exec.Command(e.record.EntryPath)
	cmd.Dir = filepath.Dir(e.record.EntryPath)
	cmd.Env = append(minimalEnv(), cepp.ExecLockEnv+"="+strconv.Itoa(cepp.ExecLockFD))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin.read, stdout.write, stderr.write
	cmd.ExtraFiles = []*os.File{lock}
	executor.ConfigureProcessGroup(cmd)
	var started time.Time
	err = e.store.start(ctx, e.record, func(string) error {
		started = time.Now()
		return cmd.Start()
	})
	lock.Close()
	if err != nil {
		if ctx.Err() != nil {
			return result, contextFailure(ctx.Err())
		}
		return result, executionFailure(executor.FailureEnvError, "could not start pinned plugin: "+err.Error())
	}
	stdin.read.Close()
	stdout.write.Close()
	stderr.write.Close()

	var startupFailure *executor.ExecutionError
	if err := executor.RecordProcess(req.Dirs.StepArtifactDir, cmd.Process.Pid, started); err != nil {
		startupFailure = executionFailure(executor.FailureEnvError, "could not record plugin process identity")
	}
	emit, finishEvents := executor.DispatchEvents(req.OnEvent, redactor)
	defer finishEvents()
	out, tail, waitErr, failure := runExecution(ctx, cmd, req, frame, stdin.write, stdout.read, stderr.read,
		started, emit, e.Capabilities().StreamingEvents, maxSecretLength(secrets), startupFailure)
	result.Observed.DurationMs = time.Since(started).Milliseconds()
	result.Observed.ExitCode = cmd.ProcessState.ExitCode()
	result.Observed.EffectiveProgressCount = out.progress
	result.Observed.LogEventCount = out.logs
	result.Observed.StderrTail = redactedTail(tail, req.Policy.MaxStderrBytes, redactor)
	if _, err := stderrLog.WriteString(result.Observed.StderrTail); err != nil && failure == nil {
		failure = executionFailure(executor.FailureEnvError, "could not write plugin stderr log")
	}
	if failure != nil {
		return result, failure
	}
	// A clean EOF without a reply is a protocol failure. An abnormal Plugin
	// exit with an otherwise intact stream is a process failure.
	if waitErr != nil && (out.err == nil || errors.Is(out.err, errNoRunReply)) {
		return result, executionFailure(executor.FailureExecutionError, "plugin process exited unsuccessfully")
	}
	if out.err != nil {
		return result, protocolError(out.err.Error())
	}
	hostObserved = false
	return e.reconcile(result, req, out.reply, redactor)
}

func (e *pluginExecutor) validateExecute(req executor.ExecuteRequest) error {
	if err := e.validatePolicy(req.Policy, req.Resources); err != nil {
		return err
	}
	if err := executor.ValidateSessionRequest(e.Capabilities(), req.Session); err != nil {
		return err
	}
	if req.Session.Executor != "" && req.Session.Executor != e.Name() {
		return &executor.ExecutionError{Outcome: executor.OutcomePolicyUnsupported, Kind: executor.FailurePolicyUnsupported,
			Message: "session belongs to another executor"}
	}
	if err := executor.ValidateOutputRequest(e.Capabilities(), req.OutputSchema, req.RequireOutputSchema); err != nil {
		return err
	}
	if err := executor.ValidateExecutionDirs(req.Workspace, req.Dirs); err != nil {
		return err
	}
	if req.StepID == "" {
		return executionFailure(executor.FailureEnvError, "plugin execution requires a step ID")
	}
	for name, value := range req.Policy.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, '\x00') {
			return executionFailure(executor.FailureEnvError, "invalid plugin launch environment")
		}
	}
	return nil
}

func (e *pluginExecutor) launchEnv(explicit map[string]string) map[string]string {
	env := make(map[string]string, len(explicit)+1)
	if name := e.opts.Auth.EnvVar; name != "" {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	maps.Copy(env, explicit)
	return env
}

func executeParams(e *pluginExecutor, req executor.ExecuteRequest, env map[string]string) cepp.ExecuteRunParams {
	session := cepp.SessionRef{
		Executor: req.Session.Executor, SessionID: req.Session.SessionID, Action: cepp.SessionAction(req.Session.Action),
		RecoveryKind: req.Session.RecoveryKind, RecoveryKey: req.Session.RecoveryKey,
	}
	if session.Action == "" {
		session.Action = cepp.SessionNew
	}
	schema := req.OutputSchema
	if !e.Capabilities().OutputSchema || jsontext.Value(schema).Kind() == 0 {
		schema = nil
	}
	return cepp.ExecuteRunParams{
		Config: e.config, InstanceName: e.opts.InstanceName, Auth: cepp.AuthSelector(e.opts.Auth),
		StepID: req.StepID, Workspace: req.Workspace, Prompt: req.Prompt, Dirs: cepp.ExecutionDirs(req.Dirs),
		Policy: wirePolicy(req.Policy), Session: session, Resources: cepp.ManagedResources(req.Resources), SystemInstruction: req.SystemInstruction,
		OutputSchema: schema, RequireOutputSchema: req.RequireOutputSchema, LaunchEnv: env,
	}
}

type pipe struct{ read, write *os.File }

type executionOutput struct {
	reply          cepp.ExecuteRunResult
	progress, logs int64
	err            error
}

var errNoRunReply = errors.New("plugin output ended without an execution result")

func readExecution(stdout io.Reader, started time.Time, idle time.Duration, streaming bool, lastProgress *atomic.Int64, emit func(executor.Event)) (out executionOutput) {
	reader := cepp.NewReader(stdout)
	replied := false
	for {
		message, err := reader.Read(cepp.MethodExecuteRun)
		if errors.Is(err, io.EOF) {
			if !replied {
				out.err = errNoRunReply
			}
			return out
		}
		if err != nil {
			out.err = err
			return out
		}
		if replied {
			out.err = errors.New("unexpected data after plugin execution result")
			return out
		}
		switch {
		case message.Method == cepp.MethodExecuteEvent && streaming:
			var event cepp.ExecuteEventParams
			if cepp.DecodeObject(message.Params, &event) != nil || !event.Kind.Valid() || event.Timestamp.IsZero() {
				out.err = errors.New("invalid plugin execution event")
				return out
			}
			effective := event.EffectiveProgress && event.Kind.ProgressEligible()
			if effective {
				out.progress++
				arrival := time.Since(started)
				if idle == 0 || arrival-time.Duration(lastProgress.Load()) < idle {
					lastProgress.Store(int64(arrival))
				}
			} else if event.Kind == cepp.EventLog {
				out.logs++
			}
			emit(executor.Event{Timestamp: event.Timestamp.Time, Kind: executor.EventKind(event.Kind),
				EffectiveProgress: effective, Message: event.Message, RawType: event.RawType})
		case message.Method != "" || message.ID != rpcID || message.Error != nil:
			out.err = errors.New("unexpected plugin execution message")
			return out
		default:
			replied = true
			if err := decodeRunResult(message.Result, &out.reply); err != nil {
				out.err = err
				return out
			}
		}
	}
}

func decodeRunResult(raw json.RawMessage, result *cepp.ExecuteRunResult) error {
	if err := cepp.DecodeObject(raw, result); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := cepp.DecodeObject(raw, &fields); err != nil {
		return err
	}
	if err := requireMembers(fields, []string{"ok", "outcome", "failure_kind", "message", "retryable", "reported"}); err != nil {
		return err
	}
	if fields["output"] == nil {
		return errors.New("plugin result omitted output member")
	}
	var report map[string]json.RawMessage
	if err := cepp.DecodeObject(fields["reported"], &report); err != nil {
		return err
	}
	if err := requireMembers(report, []string{"stdout_bytes", "stderr_bytes", "stderr_truncated", "artifacts", "security_boundary", "usage"}); err != nil {
		return err
	}
	if report["target_exit_code"] == nil {
		return errors.New("plugin report omitted target_exit_code member")
	}
	return result.ValidateOutcome()
}

func runExecution(ctx context.Context, cmd *exec.Cmd, req executor.ExecuteRequest, frame []byte,
	stdin, stdout, stderr *os.File, started time.Time, emit func(executor.Event), streaming bool, secretPadding int,
	failure *executor.ExecutionError,
) (out executionOutput, tail []byte, waitErr error, outcome *executor.ExecutionError) {
	var lastProgress atomic.Int64
	writeDone := make(chan error, 1)
	outDone := make(chan executionOutput, 1)
	tailDone := make(chan []byte, 1)
	waitDone := make(chan error, 1)
	startedOK := failure == nil
	go func() {
		if !startedOK {
			writeDone <- os.ErrClosed
			return
		}
		_, err := stdin.Write(frame)
		writeDone <- err
	}()
	go func() {
		outDone <- readExecution(stdout, started, req.Policy.IdleTimeout, streaming, &lastProgress, emit)
	}()
	go func() { tailDone <- captureTail(stderr, req.Policy.MaxStderrBytes, secretPadding) }()
	go func() { waitDone <- cmd.Wait() }()

	var idleTimer *time.Timer
	var idleDone <-chan time.Time
	if req.Policy.IdleTimeout > 0 {
		idleTimer = time.NewTimer(req.Policy.IdleTimeout - time.Since(started))
		idleDone = idleTimer.C
		defer idleTimer.Stop()
	}
	writing := writeDone
	sent := false
	idleRemaining := func() time.Duration {
		return req.Policy.IdleTimeout - (time.Since(started) - time.Duration(lastProgress.Load()))
	}
	for waitDone != nil && failure == nil {
		select {
		case <-ctx.Done():
			failure = contextFailure(ctx.Err())
		case <-idleDone:
			if remaining := idleRemaining(); remaining > 0 {
				idleTimer.Reset(remaining)
			} else {
				failure = idleFailure()
			}
		case waitErr = <-waitDone:
			waitDone = nil
			if ctx.Err() != nil {
				failure = contextFailure(ctx.Err())
			} else if idleTimer != nil && idleRemaining() <= 0 {
				failure = idleFailure()
			}
		case out = <-outDone:
			outDone = nil
			if out.err != nil && !errors.Is(out.err, errNoRunReply) {
				failure = protocolError(out.err.Error())
			}
		case writeErr := <-writing:
			writing = nil
			sent = writeErr == nil
			if writeErr != nil {
				failure = executionFailure(executor.FailureExecutionError, "could not send plugin execution request")
			}
		}
		if failure != nil && ctx.Err() != nil {
			failure = contextFailure(ctx.Err())
		}
	}

	if reason := cancelReason(failure); reason != "" && waitDone != nil {
		if tellCancel(stdin, writing, sent, cepp.ExecuteCancelParams{StepID: req.StepID, Reason: reason}) {
			writing = nil
		}
		timer := time.NewTimer(cancelGrace)
		select {
		case waitErr = <-waitDone:
			waitDone = nil
		case <-timer.C:
		}
		timer.Stop()
	}
	stdin.Close()
	if err := executor.TerminateProcessGroup(cmd.Process.Pid); err != nil && failure == nil {
		failure = executionFailure(executor.FailureExecutionError, "could not terminate plugin process group")
	}
	if waitDone != nil {
		waitErr = <-waitDone
	}
	if writing != nil {
		<-writing
	}
	drain := time.AfterFunc(pipeDrainBudget, func() { stdout.Close(); stderr.Close() })
	defer drain.Stop()
	if outDone != nil {
		out = <-outDone
	}
	tail = <-tailDone
	return out, tail, waitErr, failure
}

// tellCancel returns whether it consumed the request writer's result.
func tellCancel(stdin *os.File, writing <-chan error, sent bool, params cepp.ExecuteCancelParams) bool {
	if err := stdin.SetWriteDeadline(time.Now().Add(cancelWriteBudget)); err != nil {
		return false
	}
	if writing != nil {
		timer := time.NewTimer(cancelWriteBudget)
		defer timer.Stop()
		select {
		case err := <-writing:
			// Preserve a notification boundary when a request was partially sent.
			if err == nil {
				writeCancel(stdin, params)
			}
			return true
		case <-timer.C:
			return false
		}
	}
	if sent {
		writeCancel(stdin, params)
	}
	return false
}

func writeCancel(stdin *os.File, params cepp.ExecuteCancelParams) {
	if frame, err := cepp.EncodeNotification(cepp.MethodExecuteCancel, params); err == nil {
		_, _ = stdin.Write(frame)
	}
}

func captureTail(stderr io.Reader, limit, padding int) []byte {
	if limit == 0 {
		limit = defaultStderrTail
	}
	// Extra lookbehind lets the redactor see a whole credential at the cut.
	limit = min(limit, cepp.MaxExecuteFrameBytes) + padding
	var tail []byte
	buffer := make([]byte, 32<<10)
	for {
		n, err := stderr.Read(buffer)
		tail = executor.AppendTail(tail, buffer[:n], limit)
		if err != nil {
			return tail
		}
	}
}

func redactedTail(tail []byte, limit int, redactor executor.Redactor) string {
	if limit == 0 {
		limit = defaultStderrTail
	}
	text := redactor.String(string(tail))
	return text[max(0, len(text)-min(limit, cepp.MaxExecuteFrameBytes)):]
}

func maxSecretLength(secrets []string) int {
	size := 0
	for _, value := range secrets {
		size = max(size, len(value))
	}
	return size
}

func protocolError(message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeInvalidResult, Kind: executor.FailureProtocolError, Message: message}
}

func executionFailure(kind executor.FailureKind, message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeFailed, Kind: kind, Message: message}
}

func contextFailure(err error) *executor.ExecutionError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &executor.ExecutionError{Outcome: executor.OutcomeTimedOut, Kind: executor.FailureTimeout, Message: "plugin execution timed out"}
	}
	return &executor.ExecutionError{Outcome: executor.OutcomeCanceled, Kind: executor.FailureCanceled, Message: "plugin execution canceled"}
}

func idleFailure() *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeIdleTimedOut, Kind: executor.FailureIdleTimeout, Retryable: true,
		Message: "plugin reached the effective-progress idle timeout"}
}

func cancelReason(failure *executor.ExecutionError) cepp.CancelReason {
	if failure != nil {
		switch failure.Kind {
		case executor.FailureTimeout:
			return cepp.CancelTimeout
		case executor.FailureIdleTimeout:
			return cepp.CancelIdleTimeout
		case executor.FailureCanceled:
			return cepp.CancelContext
		}
	}
	return ""
}
