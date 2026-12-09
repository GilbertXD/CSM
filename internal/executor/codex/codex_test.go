package codex

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestExecutorContract(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "codex-contract-api-key")
	contracttest.Run(t, contracttest.SuiteConfig{
		New: func(t *testing.T, scenario contracttest.Scenario) executor.Executor {
			fixture := map[contracttest.Scenario]string{
				contracttest.MalformedOutput: "malformed", contracttest.ExecutionError: "fail", contracttest.NoisyIdle: "noisy",
				contracttest.Grandchild: "grandchild", contracttest.CredentialEcho: "echo",
			}[scenario]
			cfg := Config{PreflightEnabled: new(false), CopyModelsCache: new(false)}
			if scenario == contracttest.MissingBinary {
				cfg.BinaryPath = filepath.Join(t.TempDir(), "missing-codex")
			} else {
				cfg.BinaryPath = fakeBinary(t, fixture)
			}
			return New(cfg)
		},
		Configure: func(t *testing.T, scenario contracttest.Scenario, req *executor.ExecuteRequest) contracttest.ScenarioHooks {
			if value := req.Policy.Env[contracttest.CredentialEnv]; value != "" {
				req.Policy.Env["OPENAI_API_KEY"] = value
			}
			dirs := req.Dirs
			hooks := contracttest.ScenarioHooks{CheckDirectories: func(t *testing.T) {
				checkMode(t, filepath.Join(dirs.InstanceConfigDir, "output.schema.json"), 0o600)
				checkMode(t, filepath.Join(dirs.SessionDataDir, "test-codex-thread.prompt"), 0o600)
				checkMode(t, filepath.Join(dirs.StepArtifactDir, "schema.json"), 0o600)
				checkMode(t, filepath.Join(dirs.StepArtifactDir, "tmp"), os.ModeDir|0o700)
			}}
			if scenario == contracttest.Grandchild {
				ready := filepath.Join(req.Workspace, "grandchild.ready")
				hooks.WaitForGrandchild = func(ctx context.Context) error {
					tick := time.NewTicker(5 * time.Millisecond)
					defer tick.Stop()
					for {
						if _, err := os.Stat(ready); err == nil {
							return nil
						}
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-tick.C:
						}
					}
				}
				hooks.CheckGrandchildExited = func(t *testing.T) {
					checkMode(t, ready, 0o600)
					f, err := os.Open(filepath.Join(filepath.Dir(ready), "grandchild.lock"))
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					deadline := time.Now().Add(time.Second)
					for {
						err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
						if err == nil {
							return
						}
						if time.Now().After(deadline) {
							t.Fatalf("grandchild retained its lock: %v", err)
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
			}
			return hooks
		},
	})
}

func testRequest(t *testing.T) executor.ExecuteRequest {
	t.Helper()
	root := t.TempDir()
	return executor.ExecuteRequest{
		StepID: "step-1", Workspace: makeDirectory(t, root, "workspace"), Prompt: "write a fixture",
		Dirs: executor.ExecutionDirs{
			InstanceConfigDir: filepath.Join(root, "config"), SessionDataDir: filepath.Join(root, "home"),
			StepArtifactDir: filepath.Join(root, "step-1"),
		},
		Policy: executor.Policy{Timeout: 5 * time.Second, Env: map[string]string{"OPENAI_API_KEY": "test-codex-api-key"}},
	}
}

func makeDirectory(t *testing.T, root, name string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != want {
		t.Fatalf("%s mode = %v (%v), want %v", path, info, err, want)
	}
}

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIsolationAndSecrets(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CSM_UNRELATED_SECRET", "host-secret")
	t.Setenv("HTTPS_PROXY", "http://host-proxy.invalid")
	t.Setenv("http_proxy", "http://host-proxy.invalid")
	home := t.TempDir()
	t.Setenv("HOME", home)
	desktop := makeDirectory(t, home, ".codex")
	original := filepath.Join(desktop, "auth.json")
	const secret = "oauth-fixture-token-1"
	writeFixture(t, original, `{"tokens":{"access_token":"`+secret+`"}}`)
	writeFixture(t, filepath.Join(desktop, "models_cache.json"), `{"models":[]}`)
	wantOriginal, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	ex := New(Config{BinaryPath: fakeBinary(t, "file_echo"), PreflightEnabled: new(false)})
	req := testRequest(t)
	req.Policy.Env = map[string]string{"CSM_POLICY_UNRELATED": "omit-me"}
	events := make(chan executor.Event, 32)
	req.OnEvent = func(event executor.Event) { events <- event }
	got, err := ex.Execute(t.Context(), req)
	if err != nil || got.Simulated || got.Observed.Usage.TotalTokens != 12 || got.Observed.Usage.CachedInputTokens != 4 {
		t.Fatalf("unexpected execution result: %+v (%v)", got, err)
	}
	if got.Reported == nil || !strings.Contains(got.Reported.Summary, "[REDACTED]") ||
		strings.Contains(got.Reported.Summary, secret) || strings.Contains(got.Observed.StderrTail, secret) {
		t.Fatalf("credential was not redacted: %+v", got)
	}
	found := false
	deadline := time.After(time.Second)
	for !found {
		select {
		case event := <-events:
			if strings.Contains(event.Message, secret) {
				t.Fatal("OAuth secret leaked in event")
			}
			found = event.Kind == executor.EventOutputDelta && strings.Contains(event.Message, "[REDACTED]")
		case <-deadline:
			t.Fatal("missing redacted agent message")
		}
	}
	for _, path := range []string{req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir, req.Dirs.StepArtifactDir} {
		checkMode(t, path, os.ModeDir|0o700)
	}
	copyPath := filepath.Join(req.Dirs.SessionDataDir, "auth.json")
	checkMode(t, copyPath, 0o600)
	checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "models_cache.json"), 0o600)
	writeFixture(t, copyPath, `{"tokens":{"access_token":"refreshed-fixture"}}`)
	req.StepID = "step-2"
	req.Dirs.StepArtifactDir += "-next"
	if _, err := ex.Execute(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(copyPath); !strings.Contains(string(data), "refreshed-fixture") {
		t.Fatal("an existing isolated credential was overwritten")
	}
	refreshed := New(Config{BinaryPath: ex.config.BinaryPath, PreflightEnabled: new(false), AuthSource: original, RefreshAuth: true})
	req.StepID = "step-explicit-refresh"
	req.Dirs.StepArtifactDir += "-refresh"
	if _, err := refreshed.Execute(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(copyPath); string(data) != string(wantOriginal) {
		t.Fatal("explicit refresh did not copy the designated credential")
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != string(wantOriginal) {
		t.Fatal("desktop credentials changed")
	}
	entries, err := os.ReadDir(desktop)
	if err != nil || len(entries) != 2 {
		t.Fatalf("unexpected changes to desktop Codex home: %v (%v)", entries, err)
	}

	req = testRequest(t)
	if err := os.Mkdir(req.Dirs.SessionDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, filepath.Join(req.Dirs.SessionDataDir, "auth.json")); err != nil {
		t.Fatal(err)
	}
	failure, err := ex.Execute(t.Context(), req)
	if err == nil || failure.FailureKind != executor.FailureEnvError || failure.Observed.Artifacts.StdoutLog != "" {
		t.Fatalf("symlink auth was accepted: %+v (%v)", failure, err)
	}
}

func TestResumeWithCodexCreatedModelsCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	binary := fakeBinary(t, "")
	fakeScript, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	const cacheContent = `{"models":[]}`
	writeFixture(t, binary, `#!/bin/sh
set -e
cache="$CODEX_HOME/models_cache.json"
if [ ! -e "$cache" ]; then
    printf '%s' '`+cacheContent+`' > "$cache"
    chmod 0644 "$cache"
fi
`+strings.TrimPrefix(string(fakeScript), "#!/bin/sh\n"))

	ex := New(Config{BinaryPath: binary, PreflightEnabled: new(false)})
	req := testRequest(t)
	first, err := ex.Execute(t.Context(), req)
	if err != nil || !first.OK {
		t.Fatalf("first turn failed: %+v (%v)", first, err)
	}
	cachePath := filepath.Join(req.Dirs.SessionDataDir, "models_cache.json")
	checkMode(t, cachePath, 0o644)

	req.StepID = "step-2"
	req.Dirs.StepArtifactDir = filepath.Join(filepath.Dir(req.Dirs.StepArtifactDir), "step-2")
	req.Session = first.Observed.Session
	req.Session.Action = executor.SessionActionContinue
	resumed, err := ex.Execute(t.Context(), req)
	if err != nil || !resumed.OK || resumed.Observed.Session != req.Session {
		t.Fatalf("resume with a Codex-created cache failed: %+v (%v)", resumed, err)
	}
	if data, err := os.ReadFile(cachePath); err != nil || string(data) != cacheContent {
		t.Fatalf("isolated cache content = %q (%v), want %q", data, err, cacheContent)
	}
}

func TestRejectUnsafeIsolatedFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	target := filepath.Join(t.TempDir(), "target.json")
	writeFixture(t, target, `{}`)
	symlink := func(path string) error { return os.Symlink(target, path) }
	hardLink := func(path string) error { return os.Link(target, path) }
	directory := func(path string) error { return os.Mkdir(path, 0o700) }
	permissive := func(path string) error {
		if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
			return err
		}
		return os.Chmod(path, 0o644)
	}
	ex := New(Config{BinaryPath: fakeBinary(t, ""), PreflightEnabled: new(false)})
	for _, tc := range []struct {
		name, file string
		create     func(string) error
	}{
		{"cache symlink", "models_cache.json", symlink},
		{"cache hard link", "models_cache.json", hardLink},
		{"cache directory", "models_cache.json", directory},
		{"auth hard link", "auth.json", hardLink},
		{"auth mode 0644", "auth.json", permissive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t)
			if err := os.Mkdir(req.Dirs.SessionDataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(req.Dirs.SessionDataDir, tc.file)
			if err := tc.create(path); err != nil {
				t.Fatal(err)
			}
			got, err := ex.Execute(t.Context(), req)
			if err == nil || !strings.Contains(err.Error(), path) ||
				got.FailureKind != executor.FailureEnvError || got.Observed.Artifacts.StdoutLog != "" {
				t.Fatalf("unsafe file was accepted: %+v (%v)", got, err)
			}
		})
	}
}

func TestMandatoryFlagsAndProjectDocs(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		req := testRequest(t)
		writeFixture(t, filepath.Join(req.Workspace, "AGENTS.md"), "Use this project's instructions.")
		project := makeDirectory(t, req.Workspace, ".codex")
		writeFixture(t, filepath.Join(project, "config.toml"), "sandbox_mode = 'danger-full-access'\n[sandbox_workspace_write]\nnetwork_access = true")
		rules := makeDirectory(t, project, "rules")
		writeFixture(t, filepath.Join(rules, "override.rules"), "prefix_rule(pattern=[\"anything\"], decision=\"allow\")")
		scenario := ""
		cfg := Config{PreflightEnabled: new(false), CopyModelsCache: new(false)}
		if disabled {
			scenario = "no_docs"
			cfg.AllowProjectDocs = new(false)
			req.Policy.Model, req.Policy.Effort = "fixture-model", "high"
		}
		cfg.BinaryPath = fakeBinary(t, scenario)
		got, err := New(cfg).Execute(t.Context(), req)
		if err != nil || !got.Observed.SecurityBoundary.NetworkIsolated {
			t.Fatalf("project docs disabled=%v: %+v (%v)", disabled, got, err)
		}
	}
	req := testRequest(t)
	req.Policy.SandboxMode = "danger-full-access"
	got, err := New(Config{}).Execute(t.Context(), req)
	if err == nil || got.Outcome != executor.OutcomePolicyUnsupported {
		t.Fatalf("dangerous policy accepted: %+v (%v)", got, err)
	}
	for _, path := range []string{req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir, req.Dirs.StepArtifactDir} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("policy rejection touched %s", path)
		}
	}
}

func TestTurnCompletionAndTransport(t *testing.T) {
	for _, scenario := range []string{"linger", "late_output", "transport", "stderr_transport", "turn_failed"} {
		t.Run(scenario, func(t *testing.T) {
			req := testRequest(t)
			ex := New(Config{BinaryPath: fakeBinary(t, scenario), PreflightEnabled: new(false),
				CopyModelsCache: new(false), PostTurnGrace: 25 * time.Millisecond, MaxConsecutiveTransportErrors: 2})
			got, err := ex.Execute(t.Context(), req)
			if got.Observed.Canceled || got.Observed.TimedOut {
				t.Fatalf("internal termination was misclassified: %+v (%v)", got, err)
			}
			switch scenario {
			case "linger", "late_output":
				if err != nil || !got.OK || got.Observed.Usage.InputTokens != 10 {
					t.Fatalf("completed turn lost: %+v (%v)", got, err)
				}
			case "turn_failed":
				if err == nil || got.FailureKind != executor.FailureExecutionError || !strings.Contains(err.Error(), "[REDACTED]") {
					t.Fatalf("failed turn: %+v (%v)", got, err)
				}
			default:
				if err == nil || got.FailureKind != executor.FailureEnvError || got.Observed.EffectiveProgressCount != 0 || got.Retryable != (scenario == "transport") {
					t.Fatalf("transport failure: %+v (%v)", got, err)
				}
			}
		})
	}
}

func TestContinueFailsClosed(t *testing.T) {
	for _, scenario := range []string{"no_session", "mismatch", "missing_thread", "missing_output", "malformed", "fail"} {
		t.Run(scenario, func(t *testing.T) {
			req := testRequest(t)
			req.Session = executor.SessionRef{Action: executor.SessionActionContinue, SessionID: "previous-thread"}
			if err := os.Mkdir(req.Dirs.SessionDataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if scenario != "no_session" {
				writeFixture(t, filepath.Join(req.Dirs.SessionDataDir, "previous-thread.prompt"), "prior prompt")
			}
			ex := New(Config{BinaryPath: fakeBinary(t, scenario), PreflightEnabled: new(false), CopyModelsCache: new(false)})
			got, err := ex.Execute(t.Context(), req)
			if err == nil || got.Outcome != executor.OutcomeFailed ||
				(got.FailureKind != executor.FailureProtocolError && got.FailureKind != executor.FailureExecutionError) {
				t.Fatalf("unexpected resume result: %+v (%v)", got, err)
			}
			if _, err := os.Stat(filepath.Join(req.Dirs.SessionDataDir, "test-codex-thread.prompt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("resume failure launched a fresh session")
			}
		})
	}
}

func TestPreflightProxyAndDirectTLS(t *testing.T) {
	certificate, roots := preflightCertificate(t)
	t.Setenv("HTTPS_PROXY", "http://unselected.invalid:8080")
	for _, tc := range []struct {
		name, noProxy, target, dialed string
		tunnel                        bool
	}{
		{"connect", "internal.invalid", "upstream.invalid", "proxy.invalid:8080", true},
		{"no_proxy", ".internal.invalid:443", "service.internal.invalid", "service.internal.invalid:443", false},
		{"direct", "", "upstream.invalid", "upstream.invalid:443", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := "https://" + tc.target + "/path-that-must-not-be-requested"
			req := testRequest(t)
			req.Policy.Env["OPENAI_BASE_URL"] = target
			dials := 0
			done := make(chan error, 2)
			cfg := Config{BinaryPath: fakeBinary(t, "proxy"), CopyModelsCache: new(false), preflightRootCAs: roots,
				PreflightDialer: func(_ context.Context, network, address string) (net.Conn, error) {
					dials++
					if network != "tcp" || address != tc.dialed {
						t.Errorf("dialed %s %s, want tcp %s", network, address, tc.dialed)
					}
					client, server := net.Pipe()
					go func() {
						defer server.Close()
						_ = server.SetDeadline(time.Now().Add(time.Second))
						if tc.tunnel {
							req, err := http.ReadRequest(bufio.NewReader(server))
							if err != nil {
								done <- err
								return
							}
							if req.Method != http.MethodConnect || req.Host != tc.target+":443" {
								done <- fmt.Errorf("unexpected proxy request %s %s", req.Method, req.Host)
								return
							}
							if _, err := fmt.Fprint(server, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
								done <- err
								return
							}
						}
						secured := tls.Server(server, &tls.Config{Certificates: []tls.Certificate{certificate}})
						done <- secured.Handshake()
					}()
					return client, nil
				}}
			if tc.name != "direct" {
				cfg.Proxy = ProxyConfig{HTTPSProxy: "http://proxy.invalid:8080", NOProxy: tc.noProxy}
			}
			ex := New(cfg)
			if err := ex.Preflight(t.Context(), executor.PreflightRequest{Workspace: req.Workspace, Policy: req.Policy}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "connect" {
				if got, err := ex.Execute(t.Context(), req); err != nil || !got.OK {
					t.Fatalf("child proxy parity: %+v (%v)", got, err)
				}
			}
			wantDials := 1
			if tc.name == "connect" {
				wantDials = 2
			}
			if dials != wantDials {
				t.Fatalf("dials = %d, want %d", dials, wantDials)
			}
			for range dials {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func preflightCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		DNSNames: []string{"upstream.invalid", "service.internal.invalid"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}

func TestPreflightTimeoutAndCredentials(t *testing.T) {
	req := testRequest(t)
	dials := 0
	cfg := Config{BinaryPath: fakeBinary(t, ""), PreflightTimeout: 30 * time.Millisecond,
		PreflightTargetURL: "https://upstream.invalid", Proxy: ProxyConfig{ALLProxy: "http://proxy.invalid"},
		PreflightDialer: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials++
			left, right := net.Pipe()
			context.AfterFunc(ctx, func() { right.Close() })
			return left, nil
		}}
	preflight := executor.PreflightRequest{Workspace: req.Workspace, Policy: req.Policy}
	err := New(cfg).Preflight(t.Context(), preflight)
	var failure *executor.ExecutionError
	if !errors.As(err, &failure) || failure.Kind != executor.FailureEnvError || !strings.Contains(err.Error(), "deadline exceeded") || dials != 1 {
		t.Fatalf("timeout preflight: %v, dials=%d", err, dials)
	}
	cfg.Proxy.HTTPSProxy = "http://username:proxy-fixture-secret@proxy.invalid"
	err = New(cfg).Preflight(t.Context(), preflight)
	if !errors.As(err, &failure) || failure.Kind != executor.FailureEnvError ||
		!strings.Contains(err.Error(), "credentials") || strings.Contains(err.Error(), "proxy-fixture-secret") || dials != 1 {
		t.Fatalf("credential rejection: %v, dials=%d", err, dials)
	}
	cfg.Proxy = ProxyConfig{}
	cfg.PreflightEnabled = new(false)
	if err := New(cfg).Preflight(t.Context(), preflight); err != nil || dials != 1 {
		t.Fatalf("disabled preflight: %v, dials=%d", err, dials)
	}
}

func TestUsageEvents(t *testing.T) {
	const (
		snapshot = `{"type":"token_count","info":{"total_token_usage":{"input_tokens":24,"cached_input_tokens":6,"output_tokens":12,"reasoning_output_tokens":3}}}`
		older    = `{"type":"event_msg","payload":{"info":{"total_token_usage":{"input_tokens":20,"cached_input_tokens":5,"output_tokens":9,"reasoning_output_tokens":2}}}}`
		last     = `{"type":"token_count","last_token_usage":{"input_tokens":15,"cached_input_tokens":4,"output_tokens":4,"output_tokens_details":{"reasoning_tokens":2}}}`
		finished = `{"type":"turn.completed"}`
		started  = `{"type":"turn.started"}`
	)
	for _, tc := range []struct {
		name       string
		continuing bool
		lines      []string
		want       executor.Usage
	}{
		{
			name:  "unknown",
			lines: []string{finished},
		},
		{
			name:  "known zero",
			lines: []string{`{"type":"turn.completed","usage":{}}`},
			want:  executor.Usage{Known: true},
		},
		{
			name:  "repeated and out of order cumulative snapshots",
			lines: []string{started, older, snapshot, older, last, snapshot, finished, finished},
			want:  executor.Usage{InputTokens: 24, CachedInputTokens: 6, OutputTokens: 12, ReasoningOutputTokens: 3, TotalTokens: 36, Known: true},
		},
		{
			name: "turn usage takes precedence over snapshots and captures reasoning details",
			lines: []string{
				started, snapshot, last,
				`{"type":"turn.completed","usage":{"input_tokens":18,"cached_input_tokens":4,"output_tokens":7,"total_tokens":26,"output_tokens_details":{"reasoning_tokens":2}}}`,
				snapshot, finished,
			},
			want: executor.Usage{InputTokens: 18, CachedInputTokens: 4, OutputTokens: 7, ReasoningOutputTokens: 2, TotalTokens: 26, Known: true},
		},
		{
			name: "continuation computes delta from pre-turn baseline", continuing: true,
			lines: []string{older, started, snapshot, snapshot, older, finished},
			want:  executor.Usage{InputTokens: 4, CachedInputTokens: 1, OutputTokens: 3, ReasoningOutputTokens: 1, TotalTokens: 7, Known: true},
		},
		{
			name: "continued session with no baseline uses last usage", continuing: true,
			lines: []string{started, snapshot, last, last, finished},
			want:  executor.Usage{InputTokens: 15, CachedInputTokens: 4, OutputTokens: 4, ReasoningOutputTokens: 2, TotalTokens: 19, Known: true},
		},
		{
			name: "continued session with only life-to-date usage", continuing: true,
			lines: []string{started, snapshot, finished},
		},
		{
			name:  "failed turn also reports usage",
			lines: []string{`{"type":"turn.failed","message":"fixture failed","usage":{"input_tokens":13,"cached_input_tokens":2,"output_tokens":6,"reasoning_output_tokens":0,"output_tokens_details":{"reasoning_tokens":4}}}`},
			want:  executor.Usage{InputTokens: 13, CachedInputTokens: 2, OutputTokens: 6, TotalTokens: 19, Known: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := eventStream{continuing: tc.continuing, turnDone: make(chan struct{})}
			for _, line := range tc.lines {
				stream.classify(line)
			}
			if stream.usage != tc.want {
				t.Fatalf("usage = %+v, want %+v", stream.usage, tc.want)
			}
		})
	}
}

func TestManagedSkillsIsolation(t *testing.T) {
	host := t.TempDir()
	t.Setenv("HOME", host)
	for _, hostRoot := range []string{".codex", ".agents"} {
		hostSkills := makeDirectory(t, makeDirectory(t, host, hostRoot), "skills")
		writeFixture(t, filepath.Join(makeDirectory(t, hostSkills, "host-only"), "SKILL.md"), "host skill")
	}

	req := testRequest(t)
	home := req.Dirs.SessionDataDir
	skills := makeDirectory(t, makeDirectory(t, filepath.Dir(home), filepath.Base(home)), "skills")
	system := makeDirectory(t, skills, ".system")
	writeFixture(t, filepath.Join(system, "built-in"), "system skill")
	stale := makeDirectory(t, skills, "stale")
	writeFixture(t, filepath.Join(stale, "SKILL.md"), "stale skill")
	snapshot := t.TempDir()
	paths := map[string]string{
		"managed/SKILL.md":          "---\nname: managed\ndescription: Fixture skill.\n---\nManaged",
		"managed/notes/details.txt": "managed supporting file",
	}
	req.Resources = executor.ManagedResources{SkillsDir: snapshot, SkillDigests: writeSkillFiles(t, snapshot, paths)}

	binary := fakeBinary(t, "success")
	wrapper := filepath.Join(t.TempDir(), "verify-skills")
	script := `#!/bin/sh
set -eu
test "$HOME" = "$CODEX_HOME"
test -f "$CODEX_HOME/skills/managed/SKILL.md"
test -f "$CODEX_HOME/skills/managed/notes/details.txt"
test ! -e "$CODEX_HOME/skills/stale"
test ! -e "$CODEX_HOME/skills/host-only"
test ! -e "$HOME/.codex/skills/host-only"
test ! -e "$HOME/.agents/skills/host-only"
test -f "$CODEX_HOME/skills/.system/built-in"
exec ` + "'" + strings.ReplaceAll(binary, "'", "'\\''") + "'" + ` "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := New(Config{BinaryPath: wrapper, PreflightEnabled: new(false)}).Execute(t.Context(), req)
	if err != nil || !got.OK || got.Observed.ExitCode != 0 {
		t.Fatalf("managed skills did not reach subprocess: %+v (%v)", got, err)
	}

	checkMode(t, filepath.Join(skills, "managed"), os.ModeDir|0o700)
	checkMode(t, filepath.Join(skills, "managed", "notes"), os.ModeDir|0o700)
	for name, want := range paths {
		file := filepath.Join(skills, name)
		checkMode(t, file, 0o600)
		if data, err := os.ReadFile(file); err != nil || string(data) != want {
			t.Fatalf("isolated skill file %q = %q (%v)", name, data, err)
		}
	}

	req.StepID = "step-2"
	req.Dirs.StepArtifactDir += "-next"
	req.Resources = executor.ManagedResources{}
	if _, err := New(Config{BinaryPath: binary, PreflightEnabled: new(false)}).Execute(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(skills)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".system" {
		t.Fatalf("stale skill content was retained: %v (%v)", entries, err)
	}
}

func writeSkillFiles(t *testing.T, root string, paths map[string]string) map[string]string {
	t.Helper()
	digests := make(map[string]string, len(paths))
	for name, contents := range paths {
		filename := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filename, contents)
		digests[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))
	}
	return digests
}

func TestRejectHostAgentSkillsAsSessionHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agents := makeDirectory(t, home, ".agents")
	skills := makeDirectory(t, agents, "skills")
	hostSkill := filepath.Join(makeDirectory(t, skills, "host-only"), "SKILL.md")
	writeFixture(t, hostSkill, "host skill")

	req := testRequest(t)
	req.Dirs.SessionDataDir = agents
	res, err := New(Config{BinaryPath: fakeBinary(t, "success"), PreflightEnabled: new(false)}).Execute(t.Context(), req)
	if err == nil || res.FailureKind != executor.FailureEnvError || res.Observed.ExitCode != -1 {
		t.Fatalf("host agent directory accepted as a session home: %+v (%v)", res, err)
	}
	if got, err := os.ReadFile(hostSkill); err != nil || string(got) != "host skill" {
		t.Fatalf("host skill was changed: %q (%v)", got, err)
	}
}

func TestRejectUnsafeManagedSkills(t *testing.T) {
	const name = "example/SKILL.md"
	for _, tc := range []struct {
		name          string
		breakSnapshot func(*testing.T, *executor.ManagedResources)
		want          string
	}{
		{"missing", func(t *testing.T, r *executor.ManagedResources) {
			if err := os.Remove(filepath.Join(r.SkillsDir, name)); err != nil {
				t.Fatal(err)
			}
		}, "missing"},
		{"extra", func(t *testing.T, r *executor.ManagedResources) {
			writeFixture(t, filepath.Join(r.SkillsDir, "example", "extra"), "extra content")
		}, "unexpected"},
		{"tampered", func(t *testing.T, r *executor.ManagedResources) {
			writeFixture(t, filepath.Join(r.SkillsDir, name), "different content")
		}, "digest mismatch"},
		{"symlink", func(t *testing.T, r *executor.ManagedResources) {
			original := filepath.Join(r.SkillsDir, name)
			target := filepath.Join(t.TempDir(), "target")
			if err := os.Rename(original, target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, original); err != nil {
				t.Fatal(err)
			}
		}, "without symlinks or hard links"},
		{"hardlink", func(t *testing.T, r *executor.ManagedResources) {
			if err := os.Link(filepath.Join(r.SkillsDir, name), filepath.Join(filepath.Dir(r.SkillsDir), "other-link")); err != nil {
				t.Fatal(err)
			}
		}, "without symlinks or hard links"},
		{"directory symlink", func(t *testing.T, r *executor.ManagedResources) {
			link := filepath.Join(t.TempDir(), "snapshot-link")
			if err := os.Symlink(r.SkillsDir, link); err != nil {
				t.Fatal(err)
			}
			r.SkillsDir = link
		}, "without symlinks"},
		{"traversal", func(t *testing.T, r *executor.ManagedResources) {
			r.SkillDigests["../SKILL.md"] = r.SkillDigests[name]
		}, "invalid"},
		{"system override", func(t *testing.T, r *executor.ManagedResources) {
			r.SkillDigests[".system/SKILL.md"] = r.SkillDigests[name]
		}, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := makeDirectory(t, t.TempDir(), "snapshot")
			req := testRequest(t)
			req.Resources = executor.ManagedResources{SkillsDir: root, SkillDigests: writeSkillFiles(t, root, map[string]string{name: "managed"})}
			tc.breakSnapshot(t, &req.Resources)
			res, err := New(Config{BinaryPath: fakeBinary(t, "success"), PreflightEnabled: new(false)}).Execute(t.Context(), req)
			if err == nil || res.FailureKind != executor.FailureEnvError || res.Observed.ExitCode != -1 ||
				res.Observed.Artifacts.StdoutLog != "" || !strings.Contains(res.FailureMessage, tc.want) {
				t.Fatalf("corrupt managed skill snapshot was accepted or misreported: %+v (%v)", res, err)
			}
		})
	}
}

func TestRejectManagedMCPBeforeStarting(t *testing.T) {
	req := executor.ExecuteRequest{Resources: executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"example"}}}
	res, err := New(Config{BinaryPath: "never-executed"}).Execute(t.Context(), req)
	var failure *executor.ExecutionError
	if !errors.As(err, &failure) || failure.Kind != executor.FailurePolicyUnsupported ||
		res.Outcome != executor.OutcomePolicyUnsupported || res.Observed.ExitCode != -1 ||
		!strings.Contains(res.FailureMessage, "Codex MCP runtime execution is not implemented") {
		t.Fatalf("unsupported MCP request was accepted: %+v (%v)", res, err)
	}
}

func TestCodexRegistrationContract(t *testing.T) {
	const (
		proxyUser     = "fixture-proxy-user"
		proxyPassword = "fixture-proxy-password"
		proxyURL      = "http://" + proxyUser + ":" + proxyPassword + "@proxy.invalid"
		unknownValue  = "fixture-unknown-config-value"
	)
	auth := registry.AuthSelector{EnvVar: "CSM_CODEX_REGISTRATION_TEST_KEY"}
	t.Setenv(auth.EnvVar, "fixture-registration-api-key")
	t.Setenv("HOME", t.TempDir())

	offlineFixture := func(scenario string) func(*testing.T) registry.CheckRequest {
		return func(t *testing.T) registry.CheckRequest {
			raw, err := json.Marshal(configDocument{BinaryPath: new(fakeBinary(t, scenario))})
			if err != nil {
				t.Fatal(err)
			}
			return registry.CheckRequest{Config: raw, Auth: auth, Workspace: t.TempDir(), Preflight: new(false)}
		}
	}
	contracttest.RunRegistration(t, contracttest.RegistrationSuiteConfig{
		Registration: func(*testing.T) registry.Registration { return Registration() },
		ValidConfig:  json.RawMessage(`{"instance_name":"registration-fixture","preflight_timeout_ms":500}`),
		InvalidConfigs: []contracttest.InvalidConfigCase{
			{
				Name: "proxy_credentials", Raw: json.RawMessage(`{"proxy":{"https_proxy":"` + proxyURL + `"}}`),
				ForbiddenSubstrings: []string{proxyUser, proxyPassword},
			},
			{Name: "zero_timeout", Raw: json.RawMessage(`{"preflight_timeout_ms":0}`)},
			{Name: "negative_timeout", Raw: json.RawMessage(`{"preflight_timeout_ms":-1}`)},
			{Name: "invalid_instance_name", Raw: json.RawMessage(`{"instance_name":"../unsafe"}`)},
			{
				Name: "unknown_field", Raw: json.RawMessage(`{"api_key":"` + unknownValue + `"}`),
				ForbiddenSubstrings: []string{unknownValue},
			},
		},
		ValidFlagOverrides: map[string]any{
			"codex-http-proxy":        "http://proxy.invalid",
			"codex-preflight":         false,
			"codex-preflight-timeout": 350 * time.Millisecond,
		},
		InvalidFlagOverrides: []contracttest.InvalidFlagCase{
			{
				Name: "negative_timeout", Values: map[string]any{"codex-preflight-timeout": -time.Second},
			},
			{
				Name: "proxy_credentials", Values: map[string]any{"codex-https-proxy": proxyURL},
				ForbiddenSubstrings: []string{proxyUser, proxyPassword},
			},
		},
		OfflineCheckRequest: offlineFixture("success"),
		VersionFixtures: map[registry.CompatibilityStatus]func(*testing.T) registry.CheckRequest{
			registry.CompatibilityUnknown:     offlineFixture("version_prerelease"),
			registry.CompatibilityProbeFailed: offlineFixture("version_fails"),
		},
		AuthSelector: func(*testing.T) registry.AuthSelector { return auth },
	})
}

func TestCodexCLIVersionProbe(t *testing.T) {
	reg := Registration()
	support := reg.VersionSupport
	if len(support.VerifiedVersions) != 1 || support.VerifiedVersions[0] != "0.171.0" ||
		support.MinVersion != "" || len(support.IncompatibleVersions) != 0 {
		t.Fatalf("unexpected CLI version support: %+v", support)
	}
	for _, tc := range []struct {
		scenario   string
		normalized string
		status     registry.CompatibilityStatus
	}{
		{"success", "0.171.0", registry.CompatibilityVerified},
		{"version_unknown", "0.172.0", registry.CompatibilityUnknown},
		{"version_prerelease", "0.174.0-alpha.17", registry.CompatibilityUnknown},
		{"version_unparseable", "", registry.CompatibilityProbeFailed},
		{"version_fails", "", registry.CompatibilityProbeFailed},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			raw, err := reg.ApplyFlagOverrides(reg.DefaultConfig(), map[string]any{"codex-bin": fakeBinary(t, tc.scenario)})
			if err != nil {
				t.Fatal(err)
			}
			report := reg.ProbeVersion(t.Context(), raw)
			if report.Status != tc.status || report.Normalized != tc.normalized ||
				report.ProbeOK != (tc.status != registry.CompatibilityProbeFailed) {
				t.Fatalf("unexpected CLI version report: %+v", report)
			}
		})
	}
}

func TestRegistryConfigAndOfflineInspection(t *testing.T) {
	reg := Registration()
	for _, raw := range []string{
		`{"api_key":"secret"}`,
		`{"proxy":{"https_proxy":"http://user:secret@proxy.invalid"}}`,
		`{"proxy":{"password":"secret"}}`,
		`{"preflight_timeout_ms":0}`,
		`{"preflight_timeout_ms":9223372036854775807}`,
		`{"instance_name":"../unsafe"}`,
		`{"auth_source":"https://user:secret@auth.invalid"}`,
	} {
		_, err := reg.ValidateConfig(json.RawMessage(raw))
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("unsafe configuration accepted or exposed a secret in error: %v", err)
		}
	}
	binary := fakeBinary(t, "success")
	const token = "fixture-secret-api-key"
	auth := registry.AuthSelector{EnvVar: "CSM_CODEX_INSTANCE_TEST_KEY"}
	t.Setenv(auth.EnvVar, token)
	raw, err := reg.ApplyFlagOverrides(reg.DefaultConfig(), map[string]any{
		"codex-bin": binary, "codex-http-proxy": "http://proxy.invalid", "codex-preflight": false,
		"codex-preflight-timeout": 350 * time.Millisecond, "codex-disable-project-docs": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	local := reg.InspectLocal(raw, auth)
	if !local.Binary.Available || local.Binary.ResolvedPath != binary || !local.AuthPrerequisites.EnvAPIKeySet ||
		local.AuthPrerequisites.LiveAuthVerified || strings.Contains(string(local.EffectiveConfig), token) {
		t.Fatalf("unexpected local inspection: %+v", local)
	}
	ex, err := reg.Build(raw, registry.BuildOptions{InstanceName: "test-instance", Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	cfg := ex.(*Executor).config
	if cfg.InstanceName != "test-instance" || cfg.Proxy.HTTPProxy != "http://proxy.invalid" ||
		cfg.AuthEnvVar != auth.EnvVar || cfg.PreflightTimeout != 350*time.Millisecond ||
		enabled(cfg.PreflightEnabled) || enabled(cfg.AllowProjectDocs) {
		t.Fatalf("configuration flags not applied: %+v", cfg)
	}
	report := reg.Check(t.Context(), registry.CheckRequest{Config: raw, Auth: auth, Workspace: t.TempDir()})
	if !report.OK || report.LiveAuthVerified || report.CLIVersion == nil || report.CLIVersion.Status != registry.CompatibilityVerified ||
		len(report.Checks) != 7 || !report.Checks[6].Skipped {
		t.Fatalf("unexpected offline readiness report: %+v", report)
	}
}

func TestStructuredTurnFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		message   string
		retryable bool
	}{
		{"upstream TLS handshake timeout", true},
		{"server returned 503 Service Unavailable", true},
		{"upstream stream disconnected", true},
		{"upstream returned 401 unauthorized: connection reset", false},
		{"missing API key", false},
		{"invalid proxy configuration", false},
		{"error sending request", false},
	} {
		got := classifyTurnTransportFailure(tc.message, executor.ObservedExecution{})
		if (got != nil) != tc.retryable || (got != nil && (!got.Retryable || got.Kind != executor.FailureEnvError)) {
			t.Errorf("classification of %q = %+v", tc.message, got)
		}
	}
}
