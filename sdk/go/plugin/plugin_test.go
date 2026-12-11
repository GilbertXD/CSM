package plugin_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
	"github.com/GilbertXD/CSM/sdk/go/plugintest"
)

type executeHandler struct {
	plugin.Handler
	fn func(context.Context, cepp.ExecuteRunParams, *plugin.EventEmitter) (cepp.ExecuteRunResult, error)
}

func (h executeHandler) Execute(ctx context.Context, p cepp.ExecuteRunParams, e *plugin.EventEmitter) (cepp.ExecuteRunResult, error) {
	return h.fn(ctx, p, e)
}

func TestServerFramingCancelPanicAndConcurrentEmit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const secret = "very-secret-token"
	var emitter *plugin.EventEmitter
	var workers sync.WaitGroup
	h := plugintest.NewInProcess(executeHandler{fn: func(ctx context.Context, _ cepp.ExecuteRunParams, e *plugin.EventEmitter) (cepp.ExecuteRunResult, error) {
		emitter = e
		for range 12 {
			workers.Go(func() {
				for range 20 {
					err := e.Log(secret)
					if err != nil && !errors.Is(err, plugin.ErrStreamClosed) {
						t.Error(err)
					}
				}
			})
		}
		<-ctx.Done()
		var canceled plugin.Cancellation
		if !errors.As(context.Cause(ctx), &canceled) || canceled.Reason != cepp.CancelContext {
			return cepp.ExecuteRunResult{}, fmt.Errorf("unexpected cancel cause: %w", context.Cause(ctx))
		}
		return cepp.ExecuteRunResult{OK: new(false), Reported: &cepp.ExecutionReport{},
			ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCanceled, FailureKind: cepp.FailureCanceled, Message: "Canceled."}}, nil
	}})
	var sent bool
	result, err := h.Execute(ctx, cepp.ExecuteRunParams{StepID: "step", LaunchEnv: map[string]string{"CREDENTIAL": secret}}, func(p cepp.ExecuteEventParams) {
		if p.Message != "[REDACTED]" {
			t.Errorf("redaction failed: %q", p.Message)
		}
		if !sent {
			sent = true
			if err := h.Cancel(cepp.CancelContext); err != nil {
				t.Error(err)
			}
		}
	})
	workers.Wait()
	if err != nil || !sent || result.Outcome != cepp.OutcomeCanceled {
		t.Fatalf("execution: %+v %v", result, err)
	}
	if err := emitter.Log("late event"); !errors.Is(err, plugin.ErrStreamClosed) {
		t.Fatalf("event after final frame: %v", err)
	}
	panicHarness := plugintest.NewInProcess(executeHandler{fn: func(context.Context, cepp.ExecuteRunParams, *plugin.EventEmitter) (cepp.ExecuteRunResult, error) {
		panic(secret)
	}})
	_, err = panicHarness.Execute(ctx, cepp.ExecuteRunParams{StepID: "step"}, nil)
	var rpc *plugintest.RPCError
	if !errors.As(err, &rpc) || rpc.Code != cepp.RPCInternalError || strings.Contains(err.Error(), secret) {
		t.Fatalf("handler panic was not contained: %v", err)
	}
	err = h.Call(ctx, cepp.MethodVerifyFixtures, cepp.VerifyFixturesParams{}, new(cepp.VerifyFixturesResult))
	if !errors.As(err, &rpc) || rpc.Code != cepp.RPCMethodNotFound {
		t.Fatalf("fixture fallback: %v", err)
	}
}

func TestRunCLIPrivateLogsTimeoutAndIdleTimeout(t *testing.T) {
	const secret = "token_12345"
	dir := t.TempDir()
	stdout, stderr := filepath.Join(dir, "stdout.log"), filepath.Join(dir, "stderr.log")
	var callbackMu sync.Mutex
	var stdoutChunks, stderrChunks strings.Builder
	cli, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
		Path: "/bin/sh", Args: []string{"-c", "printf token_; printf token_ >&2; sleep .05; printf '12345 tail'; printf '12345 diagnostic' >&2"},
		StdoutLogPath: stdout, StderrLogPath: stderr,
		Redactor: auth.NewRedactorForValues([]string{"tok", "token", secret}),
		OnChunk: func(kind plugin.Stream, chunk []byte) {
			callbackMu.Lock()
			defer callbackMu.Unlock()
			if kind == plugin.Stdout {
				stdoutChunks.Write(chunk)
			} else {
				stderrChunks.Write(chunk)
			}
		},
	})
	if err != nil || cli.ExitCode != 0 || cli.StdoutTail != "[REDACTED] tail" || cli.StderrTail != "[REDACTED] diagnostic" {
		t.Fatalf("result: %+v %v", cli, err)
	}
	for _, log := range []struct{ path, want, callbacks string }{
		{stdout, cli.StdoutTail, stdoutChunks.String()}, {stderr, cli.StderrTail, stderrChunks.String()},
	} {
		data, err := os.ReadFile(log.path)
		info, statErr := os.Stat(log.path)
		if err != nil || statErr != nil || info.Mode().Perm() != 0o600 || string(data) != log.want || log.callbacks != log.want {
			t.Fatalf("%s: %q %v %v callbacks=%q", log.path, data, err, statErr, log.callbacks)
		}
	}
	for _, tc := range []struct {
		name          string
		timeout, idle time.Duration
		want          error
	}{{"timeout", 150 * time.Millisecond, 0, context.DeadlineExceeded}, {"idle", 0, 150 * time.Millisecond, plugin.ErrIdleTimeout}} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
				Path: "/bin/sh", Args: []string{"-c", "trap '' INT; printf tail; exec /bin/sleep 30"},
				Timeout: tc.timeout, IdleTimeout: tc.idle, GracePeriod: 30 * time.Millisecond, SeparateProcessGroup: true,
				Redactor: auth.NewRedactorForValues([]string{"very-long-secret"}), StdoutLogPath: stdout,
			})
			if !errors.Is(err, tc.want) || out.StdoutTail != "tail" || out.Duration > 4*time.Second {
				t.Fatalf("result: %+v, %v", out, err)
			}
			data, err := os.ReadFile(stdout)
			if err != nil || string(data) != "tail" {
				t.Fatalf("trailing log: %q %v", data, err)
			}
		})
	}
}

func TestLockPluginHelper(t *testing.T) {
	mode := os.Getenv("SDK_LOCK_HELPER")
	if mode == "" {
		return
	}
	lock, ok := plugin.InheritedLockFD()
	if !ok {
		t.Fatal("missing inherited execution lock")
	}
	_ = lock.Close() // The runner must still be able to forward the original FD.
	_, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
		Path: "/bin/sh", Args: []string{"-c", `printf '%s\n' "$$" > "$1"; exec /bin/sleep 30`, "sh", os.Getenv("SDK_CHILD_PID")},
		SeparateProcessGroup: mode == "separate",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunCLIHostGroupKillAndInheritedLock(t *testing.T) {
	for _, mode := range []string{"same", "separate"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "exec.lock")
			lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "pid")
			cmd := exec.Command(os.Args[0], "-test.run=^TestLockPluginHelper$")
			cmd.Env = append(os.Environ(), "SDK_LOCK_HELPER="+mode, "SDK_CHILD_PID="+marker, cepp.ExecLockEnv+"=3")
			cmd.ExtraFiles = []*os.File{lock}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				if cmd.ProcessState == nil {
					_ = cmd.Wait()
				}
			}()
			_ = lock.Close()
			var child int
			eventually(t, func() bool {
				raw, _ := os.ReadFile(marker)
				child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
				return child > 1
			})
			if mode == "separate" {
				defer syscall.Kill(-child, syscall.SIGKILL)
			}
			if !locked(t, path) {
				t.Fatal("running plugin should hold its execution lock")
			}
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatal("plugin survived group kill")
			}
			if mode == "separate" {
				if err := syscall.Kill(child, 0); err != nil || !locked(t, path) {
					t.Fatalf("surviving child did not retain the lock: %v", err)
				}
				if err := syscall.Kill(-child, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
			eventually(t, func() bool { return !locked(t, path) })
		})
	}
}

func locked(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return err != nil
}

func eventually(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
