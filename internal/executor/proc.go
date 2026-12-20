package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/process"
)

const (
	defaultMaxStdoutLineBytes = 1024 * 1024
	defaultMaxStderrBytes     = 16 * 1024
)

// ProcessRequest configures a subprocess for RunProcess. ClassifyLine receives
// raw stdout lines and must return promptly. Only its boolean return counts as
// effective progress. A nil classifier treats stdout as ordinary logs.
type ProcessRequest struct {
	ExecuteRequest
	Path            string
	ProcessLockPath string
	Args            []string
	// BaseEnv replaces the inherited environment when non-nil. Policy.Env
	// is applied on top of either base.
	BaseEnv      []string
	ClassifyLine func(line string) (Event, bool)
	// ClassifyStderrLine emits optional stderr events. Stderr never counts as
	// effective progress. It may be classified concurrently with stdout.
	ClassifyStderrLine func(line string) Event
}

// RunProcess manages subprocess I/O and lifetime. Executors must validate
// policy and session capabilities and configure any actual security boundary
// before calling it. A zero exit code only indicates subprocess success.
// Executors are responsible for validating the agent's structured result.
func RunProcess(ctx context.Context, req ProcessRequest) (observed ObservedExecution, err error) {
	observed.StepID = req.StepID
	observed.ExitCode = -1
	if ctx.Err() != nil {
		failure := contextFailure(ctx.Err())
		recordTermination(&observed, failure)
		return observed, failure
	}

	cmd := exec.Command(req.Path, req.Args...)
	cmd.Dir = req.Workspace
	cmd.Env = req.BaseEnv
	if cmd.Env == nil {
		cmd.Env = cmd.Environ()
	}
	cmd.Env = slices.DeleteFunc(slices.Clone(cmd.Env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		_, overridden := req.Policy.Env[name]
		return overridden
	})
	for name, value := range req.Policy.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	redactor := NewRedactor(environmentMap(cmd.Env))
	defer func() {
		if failure, ok := err.(*ExecutionError); ok {
			failure.Message = redactor.String(failure.Message)
			recordTermination(&observed, failure)
		}
	}()
	if err := validateRuntimeLimits(req.Policy); err != nil {
		return observed, err
	}
	if err := ValidateExecutionDirs(req.Workspace, req.Dirs); err != nil {
		return observed, err
	}
	if cmd.Err != nil {
		return observed, startFailure(cmd.Err)
	}

	artifacts, stdoutLog, stderrLog, err := openProcessLogs(req.Dirs.StepArtifactDir)
	observed.Artifacts = artifacts
	if err != nil {
		return observed, environmentError(err.Error())
	}
	defer stdoutLog.Close()
	defer stderrLog.Close()

	var stdin, stdout, stderr processPipe
	for _, pipe := range []*processPipe{&stdin, &stdout, &stderr} {
		pipe.read, pipe.write, err = os.Pipe()
		if err != nil {
			return observed, environmentError(fmt.Sprintf("open subprocess pipe: %v", err))
		}
		defer pipe.read.Close()
		defer pipe.write.Close()
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin.read, stdout.write, stderr.write
	if ctx.Err() != nil {
		return observed, contextFailure(ctx.Err())
	}
	start := time.Now()
	defer func() { observed.DurationMs = time.Since(start).Milliseconds() }()
	var lock *os.File
	if req.ProcessLockPath != "" {
		if req.ProcessLockPath != filepath.Join(req.Dirs.StepArtifactDir, "exec.lock") {
			return observed, environmentError("process lock must be inside the step artifact directory")
		}
		lock, err = CreateStepProcessLock(req.ProcessLockPath)
		if err != nil {
			return observed, &ExecutionError{Outcome: OutcomeFailed, Kind: FailureLockConflict, Message: err.Error()}
		}
	}
	group, startErr := process.Start(cmd, lock, true)
	if lock != nil {
		lock.Close()
	}
	if startErr != nil {
		return observed, startFailure(startErr)
	}
	defer group.Close()
	if lock != nil {
		if err := RecordProcess(req.Dirs.StepArtifactDir, cmd.Process.Pid, start); err != nil {
			_ = TerminateProcessGroup(group)
			_ = cmd.Wait()
			return observed, environmentError(fmt.Sprintf("record subprocess identity: %v", err))
		}
	}
	stdin.read.Close()
	stdout.write.Close()
	stderr.write.Close()

	emit, finishEvents := DispatchEvents(req.OnEvent, redactor)
	defer finishEvents()
	emit(Event{Timestamp: start, Kind: EventStarted})
	defer func() { emit(Event{Timestamp: time.Now(), Kind: EventCompleted}) }()

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		defer stdin.write.Close()
		// Agents can close stdin or exit before consuming the full prompt.
		_, _ = io.Copy(stdin.write, strings.NewReader(req.Prompt))
	}()

	var lastProgress atomic.Int64
	stdoutDone := make(chan stdoutCapture, 1)
	go func() {
		stdoutDone <- collectStdout(stdout.read, stdoutLog, req, func(event Event) {
			if event.EffectiveProgress {
				lastProgress.Store(time.Since(start).Nanoseconds())
			}
			emit(event)
		})
	}()
	stderrDone := make(chan stderrCapture, 1)
	go func() {
		var onLine func(string)
		if req.ClassifyStderrLine != nil {
			onLine = func(line string) {
				event := req.ClassifyStderrLine(line)
				event.EffectiveProgress = false
				if event.Timestamp.IsZero() {
					event.Timestamp = time.Now()
				}
				emit(event)
			}
		}
		stderrDone <- collectStderr(stderr.read, stderrLog, req.Policy.MaxStderrBytes, onLine)
	}()

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	out, diag, failure, waitErr := awaitProcess(ctx, group, req.Policy, start, &lastProgress, waitDone, stdoutDone, stderrDone, stdin.write, stdout.read, stderr.read)
	<-stdinDone
	observed.ExitCode = cmd.ProcessState.ExitCode()
	observed.EffectiveProgressCount = out.progressCount
	observed.LogEventCount = out.logCount + diag.logCount
	observed.StdoutBytes = out.bytes
	observed.StderrBytes = diag.bytes
	observed.StderrTruncated = diag.bytes > int64(len(diag.tail))
	observed.StderrTail = redactor.String(string(diag.tail))
	if failure != nil {
		return observed, failure
	}
	if waitErr != nil {
		return observed, &ExecutionError{Outcome: OutcomeFailed, Kind: FailureExecutionError, Message: fmt.Sprintf("subprocess: %v", waitErr)}
	}
	return observed, nil
}

// RecordProcess records the launch PID. Only a Unix process group uses it for cleanup.
func RecordProcess(dir string, pid int, started time.Time) error {
	file, err := os.OpenFile(filepath.Join(dir, "process.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	record := struct {
		PID       int       `json:"pid"`
		PGID      int       `json:"pgid"`
		StartedAt time.Time `json:"started_at"`
	}{pid, pid, started.UTC()}
	return errors.Join(json.NewEncoder(file).Encode(record), file.Close())
}

type processPipe struct {
	read, write *os.File
}

func environmentMap(entries []string) map[string]string {
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		if name, value, ok := strings.Cut(entry, "="); ok {
			env[name] = value
		}
	}
	return env
}

func startFailure(err error) *ExecutionError {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return &ExecutionError{Outcome: OutcomeFailed, Kind: FailureBinaryNotFound, Message: fmt.Sprintf("start subprocess: %v", err)}
	}
	return environmentError(fmt.Sprintf("start subprocess: %v", err))
}

func contextFailure(err error) *ExecutionError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &ExecutionError{Outcome: OutcomeTimedOut, Kind: FailureTimeout, Message: "subprocess deadline exceeded"}
	}
	return &ExecutionError{Outcome: OutcomeCanceled, Kind: FailureCanceled, Message: "subprocess canceled"}
}

func recordTermination(observed *ObservedExecution, failure *ExecutionError) {
	observed.TimedOut = failure.Kind == FailureTimeout
	observed.IdleTimedOut = failure.Kind == FailureIdleTimeout
	observed.Canceled = failure.Kind == FailureCanceled
}

func openProcessLogs(dir string) (artifacts Artifacts, stdout, stderr *os.File, err error) {
	if err := hostfs.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return artifacts, nil, nil, fmt.Errorf("create step artifact directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return artifacts, nil, nil, fmt.Errorf("open step artifact directory: %w", err)
	}
	defer root.Close()

	// Confirm the opened directory still matches the allocated path and is
	// private before opening the raw logs.
	pathInfo, err := os.Lstat(dir)
	if err != nil {
		return artifacts, nil, nil, fmt.Errorf("inspect step artifact directory: %w", err)
	}
	rootInfo, err := root.Stat(".")
	if err != nil {
		return artifacts, nil, nil, fmt.Errorf("inspect opened step artifact directory: %w", err)
	}
	if !pathInfo.IsDir() || !os.SameFile(pathInfo, rootInfo) || !hostfs.PrivateDir(dir, rootInfo) {
		return artifacts, nil, nil, errors.New("step artifact directory must be a private 0700 directory")
	}
	artifacts.Dir = dir
	stdout, err = root.OpenFile("stdout.log", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return artifacts, nil, nil, fmt.Errorf("create stdout log: %w", err)
	}
	artifacts.StdoutLog = filepath.Join(dir, "stdout.log")
	stderr, err = root.OpenFile("stderr.log", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		stdout.Close()
		return artifacts, nil, nil, fmt.Errorf("create stderr log: %w", err)
	}
	artifacts.StderrLog = filepath.Join(dir, "stderr.log")
	return artifacts, stdout, stderr, nil
}

func awaitProcess(ctx context.Context, group *process.Group, policy Policy, start time.Time, lastProgress *atomic.Int64,
	waitDone <-chan error, stdoutDone <-chan stdoutCapture, stderrDone <-chan stderrCapture, stdin, stdout, stderr *os.File,
) (out stdoutCapture, diag stderrCapture, failure *ExecutionError, waitErr error) {
	timeout, stopTimeout := processTimer(start, policy.Timeout)
	defer stopTimeout()
	idle, stopIdle := processTimer(start, policy.IdleTimeout)
	defer stopIdle()
	timeoutDone, idleDone := timeoutChannel(timeout), timeoutChannel(idle)

	for waitDone != nil && failure == nil {
		select {
		case waitErr = <-waitDone:
			waitDone = nil
		case out = <-stdoutDone:
			stdoutDone = nil
			failure = out.failure
		case diag = <-stderrDone:
			stderrDone = nil
			failure = diag.failure
		case <-ctx.Done():
			failure = contextFailure(ctx.Err())
		case <-timeoutDone:
			failure = contextFailure(context.DeadlineExceeded)
		case <-idleDone:
			sinceProgress := time.Since(start) - time.Duration(lastProgress.Load())
			if remaining := policy.IdleTimeout - sinceProgress; remaining > 0 {
				idle.Reset(remaining)
			} else {
				failure = &ExecutionError{Outcome: OutcomeIdleTimedOut, Kind: FailureIdleTimeout, Retryable: true, Message: "subprocess reached the effective-progress idle timeout"}
			}
		}
	}

	stdin.Close()
	// Also tear down descendants when the group leader exits normally.
	teardownErr := TerminateProcessGroup(group)
	if waitDone != nil {
		waitErr = <-waitDone
	}

	// A descendant can leave the process group and retain pipe descriptors.
	// Bound the final drain even when that happens.
	closePipes := time.AfterFunc(250*time.Millisecond, func() {
		stdout.Close()
		stderr.Close()
	})
	defer closePipes.Stop()
	if stdoutDone != nil {
		out = <-stdoutDone
	}
	if stderrDone != nil {
		diag = <-stderrDone
	}
	if failure == nil {
		failure = out.failure
	}
	if failure == nil {
		failure = diag.failure
	}
	if failure == nil && teardownErr != nil {
		failure = &ExecutionError{Outcome: OutcomeFailed, Kind: FailureExecutionError, Message: fmt.Sprintf("tear down subprocess group: %v", teardownErr)}
	}
	return out, diag, failure, waitErr
}

func processTimer(start time.Time, limit time.Duration) (*time.Timer, func()) {
	if limit == 0 {
		return nil, func() {}
	}
	timer := time.NewTimer(time.Until(start.Add(limit)))
	return timer, func() { timer.Stop() }
}

func timeoutChannel(timer *time.Timer) <-chan time.Time {
	if timer == nil {
		return nil
	}
	return timer.C
}

type stdoutCapture struct {
	bytes, progressCount, logCount int64
	failure                        *ExecutionError
}

type countingWriter struct {
	io.Writer
	bytes int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.bytes += int64(len(p))
	return w.Writer.Write(p)
}

func collectStdout(pipe io.Reader, log io.Writer, req ProcessRequest, emit func(Event)) stdoutCapture {
	limit := req.Policy.MaxStdoutLineBytes
	if limit == 0 {
		limit = defaultMaxStdoutLineBytes
	}
	raw := &countingWriter{Writer: log}
	scanner := bufio.NewScanner(io.TeeReader(pipe, raw))
	// Reserve room for line delimiters while enforcing the payload limit below.
	scanner.Buffer(make([]byte, min(32*1024, limit+2)), limit+2)
	var result stdoutCapture
	for scanner.Scan() {
		if len(scanner.Bytes()) > limit {
			result.failure = stdoutLineTooLong(limit)
			break
		}
		event := Event{Kind: EventLog, Message: scanner.Text()}
		if req.ClassifyLine != nil {
			classified, progress := req.ClassifyLine(event.Message)
			classified.EffectiveProgress = progress
			event = classified
		}
		if event.EffectiveProgress {
			result.progressCount++
		} else if event.Kind == EventLog {
			result.logCount++
		}
		if event.Timestamp.IsZero() {
			event.Timestamp = time.Now()
		}
		emit(event)
	}
	if err := scanner.Err(); errors.Is(err, bufio.ErrTooLong) {
		result.failure = stdoutLineTooLong(limit)
	} else if err != nil {
		result.failure = environmentError(fmt.Sprintf("capture stdout: %v", err))
	}
	result.bytes = raw.bytes
	return result
}

func stdoutLineTooLong(limit int) *ExecutionError {
	return &ExecutionError{
		Outcome: OutcomeInvalidResult, Kind: FailureProtocolError,
		Message: fmt.Sprintf("stdout line exceeds %d bytes", limit),
	}
}

type stderrCapture struct {
	bytes, logCount int64
	tail            []byte
	failure         *ExecutionError
}

func collectStderr(pipe io.Reader, log io.Writer, limit int, onLine func(string)) (result stderrCapture) {
	if limit == 0 {
		limit = defaultMaxStderrBytes
	}
	var partialLine bool
	var line []byte
	buf := make([]byte, 32*1024)
	for {
		n, err := pipe.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			result.bytes += int64(n)
			result.logCount += int64(bytes.Count(chunk, []byte("\n")))
			partialLine = chunk[n-1] != '\n'
			result.tail = AppendTail(result.tail, chunk, limit)
			if onLine != nil {
				for pending := chunk; len(pending) > 0; {
					part, rest, newline := bytes.Cut(pending, []byte("\n"))
					line = append(line, part[:min(len(part), limit-len(line))]...)
					if newline {
						onLine(string(line))
						line = line[:0]
					}
					pending = rest
				}
			}
			if _, writeErr := log.Write(chunk); writeErr != nil {
				err = writeErr
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				result.failure = environmentError(fmt.Sprintf("capture stderr: %v", err))
			}
			break
		}
	}
	if partialLine {
		if onLine != nil {
			onLine(string(line))
		}
		result.logCount++
	}
	return result
}

// AppendTail retains the last limit bytes of an existing tail and a new chunk.
func AppendTail(tail, chunk []byte, limit int) []byte {
	if len(chunk) >= limit {
		return append(tail[:0], chunk[len(chunk)-limit:]...)
	}
	if excess := len(tail) + len(chunk) - limit; excess > 0 {
		tail = tail[:copy(tail, tail[excess:])]
	}
	return append(tail, chunk...)
}

// DispatchEvents uses a bounded queue so caller code cannot interfere with the
// child process. Delivery may be lossy and callbacks run serially.
func DispatchEvents(callback func(Event), redactor Redactor) (emit func(Event), finish func()) {
	if callback == nil {
		return func(Event) {}, func() {}
	}
	events := make(chan Event, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event := range events {
			invokeEventCallback(callback, event)
		}
	}()
	return func(event Event) {
			event.Message = redactor.String(event.Message)
			event.RawType = redactor.String(event.RawType)
			select {
			case events <- event:
			default:
			}
		}, func() {
			close(events)
			timer := time.NewTimer(10 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				// Release queued events even if the current callback never
				// returns. The closed queue contains at most 64 events.
				for range events {
				}
			}
		}
}

func invokeEventCallback(callback func(Event), event Event) {
	defer func() { recover() }()
	callback(event)
}
