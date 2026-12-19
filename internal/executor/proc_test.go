package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func processRequest(t *testing.T, scenario string) ProcessRequest {
	t.Helper()
	base := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return ProcessRequest{
		Path: binary,
		Args: []string{"-test.run=^TestProcessHelper$"},
		ExecuteRequest: ExecuteRequest{
			StepID:    "step-001",
			Workspace: base,
			Dirs: ExecutionDirs{
				InstanceConfigDir: filepath.Join(base, "config"),
				SessionDataDir:    filepath.Join(base, "sessions"),
				StepArtifactDir:   filepath.Join(base, "step"),
			},
			Policy: Policy{
				Timeout: 5 * time.Second,
				Env: map[string]string{
					"CSM_PROCESS_HELPER": scenario,
					"GORACE":             "atexit_sleep_ms=0",
				},
			},
		},
	}
}

func TestProcessHelper(t *testing.T) {
	switch os.Getenv("CSM_PROCESS_HELPER") {
	case "":
		return
	case "echo":
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("prompt: %s\n", input)
		fmt.Fprint(os.Stderr, "stderr: "+os.Getenv("PRIVATE_TOKEN"))
	case "environment":
		fmt.Fprintf(os.Stderr, "%s|%s|%s", os.Getenv("CSM_INHERITED_VAR"), os.Getenv("CSM_SELECTED_VAR"), os.Getenv("PRIVATE_TOKEN"))
	case "noisy":
		for {
			fmt.Fprintln(os.Stdout, "noise")
			fmt.Fprintln(os.Stderr, "stderr noise")
			time.Sleep(5 * time.Millisecond)
		}
	case "progress":
		for range 10 {
			fmt.Fprintln(os.Stdout, "advance")
			time.Sleep(30 * time.Millisecond)
		}
	case "burst":
		fmt.Print(strings.Repeat("noise\n", 5000))
		fmt.Fprint(os.Stderr, strings.Repeat("x", 2*1024*1024)+"\ntail")
	case "long-line":
		fmt.Println(strings.Repeat("x", 256*1024))
	case "limit-line":
		fmt.Print("12345678\r\n12345678")
	case "race-exit":
		time.Sleep(10 * time.Millisecond)
	case "parent":
		cmd := exec.Command(os.Args[0], "-test.run=^TestProcessHelper$")
		cmd.Env = append(os.Environ(), "CSM_PROCESS_HELPER=grandchild")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	case "grandchild":
		signal.Ignore(syscall.SIGINT)
		lock, err := os.OpenFile("grandchild.lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		fmt.Println("grandchild ready")
		for {
			time.Sleep(time.Second)
		}
	default:
		t.Fatal("unknown process helper scenario")
	}
	os.Exit(0)
}

func TestProcessStreamsRedactionAndExclusiveArtifacts(t *testing.T) {
	req := processRequest(t, "echo")
	const secret = "private-test-credential"
	req.Prompt = secret
	req.Policy.Env["PRIVATE_TOKEN"] = secret
	events := make(chan Event, 8)
	req.OnEvent = func(event Event) { events <- event }
	req.ClassifyLine = func(line string) (Event, bool) {
		return Event{Kind: EventProgress, Message: line, RawType: secret}, true
	}
	got, err := RunProcess(context.Background(), req)
	if err != nil || got.ExitCode != 0 || got.StepID != req.StepID || got.EffectiveProgressCount != 1 || got.LogEventCount != 1 {
		t.Fatalf("RunProcess = %+v, %v", got, err)
	}
	if got.StderrTail != "stderr: [REDACTED]" || got.StderrTruncated {
		t.Fatalf("unexpected stderr capture: %+v", got)
	}
	select {
	case event := <-events:
		if event.Kind != EventStarted {
			t.Fatalf("unexpected first event: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("missing start event")
	}
	select {
	case event := <-events:
		if event.Kind != EventProgress || !event.EffectiveProgress || event.Timestamp.IsZero() ||
			event.Message != "prompt: [REDACTED]" || event.RawType != "[REDACTED]" {
			t.Fatalf("unexpected progress event: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("missing progress event")
	}
	for path, mode := range map[string]os.FileMode{
		got.Artifacts.Dir: 0o700, got.Artifacts.StdoutLog: 0o600, got.Artifacts.StderrLog: 0o600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s permissions: got %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	_, err = RunProcess(context.Background(), req)
	assertProcessFailure(t, err, OutcomeFailed, FailureEnvError, nil)
	for path, want := range map[string]string{
		got.Artifacts.StdoutLog: "prompt: " + secret + "\n",
		got.Artifacts.StderrLog: "stderr: " + secret,
	} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("raw log %s = %q, %v, want %q", path, data, err, want)
		}
	}
}

func TestProcessBoundsOutputAndIsolatesCallback(t *testing.T) {
	t.Run("blocked callback and large stderr", func(t *testing.T) {
		req := processRequest(t, "burst")
		req.Policy.MaxStderrBytes = 32
		started, unblock := make(chan struct{}), make(chan struct{})
		defer close(unblock)
		req.OnEvent = func(event Event) {
			if event.Kind == EventStarted {
				close(started)
				<-unblock
				panic("callback panic")
			}
		}
		got, err := RunProcess(context.Background(), req)
		if err != nil || got.ExitCode != 0 {
			t.Fatalf("RunProcess = %+v, %v", got, err)
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("missing blocked callback")
		}
		if got.StdoutBytes != 30000 || got.StderrBytes != (2*1024*1024)+5 ||
			got.LogEventCount != 5002 || !got.StderrTruncated || got.StderrTail != strings.Repeat("x", 27)+"\ntail" {
			t.Fatalf("unexpected output capture: %+v", got)
		}
		info, err := os.Stat(got.Artifacts.StderrLog)
		if err != nil || info.Size() != got.StderrBytes {
			t.Fatalf("raw stderr log = %v, %v", info, err)
		}
	})

	t.Run("oversize stdout line", func(t *testing.T) {
		req := processRequest(t, "long-line")
		req.Policy.MaxStdoutLineBytes = 1024
		_, err := RunProcess(context.Background(), req)
		assertProcessFailure(t, err, OutcomeInvalidResult, FailureProtocolError, nil)
	})

	t.Run("cancellation with blocked callback", func(t *testing.T) {
		req := processRequest(t, "noisy")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		unblock := make(chan struct{})
		defer close(unblock)
		req.OnEvent = func(event Event) {
			if event.Kind == EventStarted {
				<-unblock
			}
		}
		req.ClassifyLine = func(line string) (Event, bool) {
			cancel()
			return Event{Kind: EventLog, Message: line}, false
		}
		_, err := RunProcess(ctx, req)
		assertProcessFailure(t, err, OutcomeCanceled, FailureCanceled, context.Canceled)
	})

	t.Run("line length boundary", func(t *testing.T) {
		req := processRequest(t, "limit-line")
		req.Policy.MaxStdoutLineBytes = 8
		got, err := RunProcess(context.Background(), req)
		if err != nil || got.LogEventCount != 2 || got.StdoutBytes != 18 {
			t.Fatalf("RunProcess = %+v, %v", got, err)
		}
	})
}

func TestProcessIdleRequiresEffectiveProgress(t *testing.T) {
	t.Run("noisy logs", func(t *testing.T) {
		req := processRequest(t, "noisy")
		req.Policy.IdleTimeout = 200 * time.Millisecond
		req.ClassifyLine = func(line string) (Event, bool) {
			// The classifier's boolean, rather than the incoming event field,
			// is the authoritative signal.
			return Event{Kind: EventLog, Message: line, EffectiveProgress: true}, false
		}
		got, err := RunProcess(context.Background(), req)
		assertProcessFailure(t, err, OutcomeIdleTimedOut, FailureIdleTimeout, context.DeadlineExceeded)
		if !got.IdleTimedOut || got.TimedOut || got.EffectiveProgressCount != 0 || got.LogEventCount < 2 {
			t.Fatalf("unexpected idle result: %+v", got)
		}
	})

	t.Run("effective progress", func(t *testing.T) {
		req := processRequest(t, "progress")
		req.Policy.IdleTimeout = 200 * time.Millisecond
		req.ClassifyLine = func(line string) (Event, bool) {
			return Event{Kind: EventProgress, Message: line}, true
		}
		got, err := RunProcess(context.Background(), req)
		if err != nil || got.EffectiveProgressCount != 10 || got.ExitCode != 0 {
			t.Fatalf("RunProcess = %+v, %v", got, err)
		}
	})
}

func TestProcessGroupCleanup(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		req := processRequest(t, "parent")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req.OnEvent = func(event Event) {
			if event.Message == "grandchild ready" {
				cancel()
			}
		}
		got, err := RunProcess(ctx, req)
		assertProcessFailure(t, err, OutcomeCanceled, FailureCanceled, context.Canceled)
		if !got.Canceled || got.TimedOut || got.IdleTimedOut {
			t.Fatalf("unexpected cancellation result: %+v", got)
		}
		assertGrandchildReleasedLock(t, req.Workspace)
	})

	t.Run("wall clock timeout", func(t *testing.T) {
		req := processRequest(t, "parent")
		req.Policy.Timeout = time.Second
		got, err := RunProcess(context.Background(), req)
		assertProcessFailure(t, err, OutcomeTimedOut, FailureTimeout, context.DeadlineExceeded)
		if !got.TimedOut || got.Canceled || got.IdleTimedOut {
			t.Fatalf("unexpected timeout result: %+v", got)
		}
		assertGrandchildReleasedLock(t, req.Workspace)
	})
}

func assertGrandchildReleasedLock(t *testing.T, workspace string) {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(workspace, "grandchild.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	deadline := time.Now().Add(time.Second)
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			t.Fatalf("grandchild still holds lock: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProcessTerminationRacesExit(t *testing.T) {
	for i := range 24 {
		name := fmt.Sprintf("attempt-%d", i)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := processRequest(t, "race-exit")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			delay := time.Duration(4*i+1) * time.Millisecond
			if i%2 == 0 {
				req.Policy.Timeout = delay
			} else {
				timer := time.AfterFunc(delay, cancel)
				defer timer.Stop()
			}
			got, err := RunProcess(ctx, req)
			switch {
			case err == nil:
				if got.ExitCode != 0 || got.Canceled || got.TimedOut || got.IdleTimedOut {
					t.Fatalf("unexpected normal result: %+v", got)
				}
			case i%2 == 0:
				assertProcessFailure(t, err, OutcomeTimedOut, FailureTimeout, context.DeadlineExceeded)
				if !got.TimedOut || got.Canceled || got.IdleTimedOut {
					t.Fatalf("unexpected timeout result: %+v", got)
				}
			default:
				assertProcessFailure(t, err, OutcomeCanceled, FailureCanceled, context.Canceled)
				if !got.Canceled || got.TimedOut || got.IdleTimedOut {
					t.Fatalf("unexpected canceled result: %+v", got)
				}
			}
		})
	}
}

func TestProcessRedactsStartErrors(t *testing.T) {
	req := processRequest(t, "echo")
	const secret = "missing-secret-executable"
	req.Policy.Env["CREDENTIAL"] = secret
	req.Path = filepath.Join(req.Workspace, secret)
	_, err := RunProcess(context.Background(), req)
	assertProcessFailure(t, err, OutcomeFailed, FailureBinaryNotFound, nil)
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("unexpected start error: %v", err)
	}
}

func TestPolicyAndSessionValidation(t *testing.T) {
	for _, policy := range []Policy{{RequireNativeSandbox: true}, {RequireNetworkIsolation: true}} {
		assertProcessFailure(t, ValidatePolicy(Capabilities{}, policy), OutcomePolicyUnsupported, FailurePolicyUnsupported, nil)
		if err := ValidatePolicy(Capabilities{NativeSandbox: true, NetworkIsolation: true}, policy); err != nil {
			t.Fatal(err)
		}
	}
	resume := SessionRef{Action: SessionActionContinue, SessionID: "session"}
	recoverTurn := SessionRef{Action: SessionActionRecoverTurn, SessionID: resume.SessionID, RecoveryKey: "recovery"}
	for _, request := range []SessionRef{resume, recoverTurn} {
		assertProcessFailure(t, ValidateSessionRequest(Capabilities{}, request), OutcomePolicyUnsupported, FailurePolicyUnsupported, nil)
		if err := ValidateSessionRequest(Capabilities{SessionResume: true, InterruptedTurnRecovery: true}, request); err != nil {
			t.Fatal(err)
		}
	}
	for _, request := range []SessionRef{
		{Action: SessionActionContinue},
		{Action: SessionActionRecoverTurn, SessionID: resume.SessionID},
		{Action: "unknown"},
	} {
		err := ValidateSessionRequest(Capabilities{SessionResume: true, InterruptedTurnRecovery: true}, request)
		assertProcessFailure(t, err, OutcomePolicyUnsupported, FailurePolicyUnsupported, nil)
	}
	for _, request := range []SessionRef{{}, {Action: SessionActionNew}} {
		if err := ValidateSessionRequest(Capabilities{}, request); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExecutionDirectoryValidation(t *testing.T) {
	req := processRequest(t, "echo")
	if err := ValidateExecutionDirs(req.Workspace, req.Dirs); err != nil {
		t.Fatal(err)
	}
	for _, dirs := range []ExecutionDirs{
		{},
		{StepArtifactDir: req.Workspace},
		{StepArtifactDir: req.Dirs.StepArtifactDir, SessionDataDir: req.Dirs.StepArtifactDir},
	} {
		assertProcessFailure(t, ValidateExecutionDirs(req.Workspace, dirs), OutcomeFailed, FailureEnvError, nil)
	}
	for _, workspace := range []string{"", filepath.Join(req.Workspace, "absent")} {
		assertProcessFailure(t, ValidateExecutionDirs(workspace, req.Dirs), OutcomeFailed, FailureEnvError, nil)
	}
	if err := os.Mkdir(req.Dirs.SessionDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(req.Dirs.SessionDataDir, req.Dirs.StepArtifactDir); err != nil {
		t.Fatal(err)
	}
	assertProcessFailure(t, ValidateExecutionDirs(req.Workspace, req.Dirs), OutcomeFailed, FailureEnvError, nil)
}

func TestRedactorAndEnvironmentNames(t *testing.T) {
	env := map[string]string{
		"api_KEY": "example", "AUTH_TOKEN": "example-long", "PASSWORD": "", "PATH": "/bin", "HOME": "/tmp/test",
	}
	r := NewRedactor(env)
	const message = "example-long / example"
	const want = "[REDACTED] / [REDACTED]"
	if got := r.AgentOutput(AgentOutput{Text: message}); got.Text != want || got.Structured != nil {
		t.Fatalf("unexpected sanitized output: %+v", got)
	}
	if got := strings.Join(NonSensitiveEnvNames(env), ","); got != "HOME,PATH" {
		t.Fatalf("environment names = %q", got)
	}
}

func assertProcessFailure(t *testing.T, err error, outcome OutcomeStatus, kind FailureKind, cause error) {
	t.Helper()
	var failure *ExecutionError
	if !errors.As(err, &failure) || failure.Outcome != outcome || failure.Kind != kind || failure.ErrorCode() != string(kind) {
		t.Fatalf("error = %#v, want outcome %s and failure kind %s", err, outcome, kind)
	}
	if cause != nil && !errors.Is(err, cause) {
		t.Fatalf("error = %v, want wrapped %v", err, cause)
	}
}

func TestProcessBaseEnvironment(t *testing.T) {
	t.Setenv("CSM_INHERITED_VAR", "from-host")
	t.Setenv("CSM_SELECTED_VAR", "from-host")
	const secret = "replacement-credential-for-process"
	for _, tc := range []struct {
		name, inherited string
		base            []string
	}{
		{name: "inherit", inherited: "from-host"},
		{name: "replace", base: []string{"CSM_SELECTED_VAR=from-base", "PRIVATE_TOKEN=old-value"}},
		{name: "empty", base: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := processRequest(t, "environment")
			req.BaseEnv = tc.base
			if testing.CoverMode() != "" {
				req.Policy.Env["GOCOVERDIR"] = t.TempDir()
			}
			req.Policy.Env["CSM_SELECTED_VAR"] = "from-policy"
			req.Policy.Env["PRIVATE_TOKEN"] = secret
			got, err := RunProcess(t.Context(), req)
			if want := tc.inherited + "|from-policy|[REDACTED]"; err != nil || got.StderrTail != want {
				t.Fatalf("stderr tail = %q, want %q, error %v", got.StderrTail, want, err)
			}
		})
	}
}

func TestRunProcessRecordsAndReleasesInheritedLock(t *testing.T) {
	req := processRequest(t, "noisy")
	req.ProcessLockPath = filepath.Join(req.Dirs.StepArtifactDir, "exec.lock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := RunProcess(ctx, req)
		done <- err
	}()
	metaPath := filepath.Join(req.Dirs.StepArtifactDir, "process.json")
	for deadline := time.Now().Add(5 * time.Second); ; {
		if info, err := os.Stat(metaPath); err == nil && info.Size() > 0 {
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("process.json permissions = %v", info.Mode())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("process.json was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if held, err := ProbeStepProcessLock(req.Dirs.StepArtifactDir); err != nil || !held {
		t.Fatalf("live Executor lock = %t, %v", held, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("RunProcess after cancellation = %v", err)
	}
	if held, err := ProbeStepProcessLock(req.Dirs.StepArtifactDir); err != nil || held {
		t.Fatalf("exited Executor lock = %t, %v", held, err)
	}
	if err := os.Remove(req.ProcessLockPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeStepProcessLock(req.Dirs.StepArtifactDir); err == nil {
		t.Fatal("missing lock with recorded process passed the probe")
	}
}

func TestProcessGroupSignalResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []error
		want    error
	}{
		{"gone", []error{syscall.ESRCH}, nil},
		{"exiting", []error{syscall.EPERM, syscall.ESRCH}, nil},
		{"retry", []error{syscall.EINTR, nil, syscall.EINTR, syscall.ESRCH}, nil},
		{"denied", []error{syscall.EPERM, syscall.EPERM}, syscall.EPERM},
		{"force-denied", []error{nil, syscall.EPERM}, syscall.EPERM},
		{"other-failure", []error{syscall.EIO, syscall.ESRCH}, syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantSig := syscall.SIGINT
			kill := func(pid int, sig syscall.Signal) error {
				if pid != -42 || sig != wantSig || len(tc.results) == 0 {
					t.Fatalf("unexpected signal %v to %d", sig, pid)
				}
				result := tc.results[0]
				tc.results = tc.results[1:]
				if result != syscall.EINTR {
					wantSig = syscall.SIGKILL
				}
				return result
			}
			if got := terminateProcessGroup(42, kill, 0); !errors.Is(got, tc.want) || len(tc.results) != 0 {
				t.Fatalf("cleanup error %v, want %v, unconsumed signals %d", got, tc.want, len(tc.results))
			}
		})
	}
	for _, pgid := range []int{-2, 0, 1} {
		if !errors.Is(terminateProcessGroup(pgid, nil, 0), syscall.EINVAL) {
			t.Fatalf("invalid pgid %d accepted", pgid)
		}
	}
}
