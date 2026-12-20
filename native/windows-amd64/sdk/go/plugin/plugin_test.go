package plugin_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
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
	dir, err := hostfs.MkdirTemp(t.TempDir(), "private-")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := filepath.Join(dir, "stdout.log"), filepath.Join(dir, "stderr.log")
	var callbackMu sync.Mutex
	var stdoutChunks, stderrChunks strings.Builder
	cli, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
		Path: os.Args[0], Args: []string{"-test.run=^TestCLIOutputHelper$"},
		Env:           append(os.Environ(), "CSM_CLI_OUTPUT_HELPER=split", "GORACE=atexit_sleep_ms=0"),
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
		if err != nil || statErr != nil || !hostfs.PrivateFile(log.path, info) || string(data) != log.want || log.callbacks != log.want {
			t.Fatalf("%s: %q %v %v callbacks=%q", log.path, data, err, statErr, log.callbacks)
		}
	}
	for _, tc := range []struct {
		name          string
		timeout, idle time.Duration
		want          error
	}{{"timeout", 500 * time.Millisecond, 0, context.DeadlineExceeded}, {"idle", 0, 500 * time.Millisecond, plugin.ErrIdleTimeout}} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
				Path: os.Args[0], Args: []string{"-test.run=^TestCLIOutputHelper$"},
				Env:     append(os.Environ(), "CSM_CLI_OUTPUT_HELPER=sleep", "GORACE=atexit_sleep_ms=0"),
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

func TestCLIOutputHelper(t *testing.T) {
	switch os.Getenv("CSM_CLI_OUTPUT_HELPER") {
	case "split":
		fmt.Fprint(os.Stdout, "token_")
		fmt.Fprint(os.Stderr, "token_")
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(os.Stdout, "12345 tail")
		fmt.Fprint(os.Stderr, "12345 diagnostic")
	case "sleep":
		signal.Ignore(os.Interrupt)
		fmt.Print("tail")
		time.Sleep(30 * time.Second)
	default:
		return
	}
	os.Exit(0)
}
