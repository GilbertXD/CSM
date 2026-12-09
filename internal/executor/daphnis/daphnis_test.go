package daphnis

import (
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
	t.Setenv("DEEPSEEK_API_KEY", "daphnis-contract-api-key")
	contracttest.Run(t, contracttest.SuiteConfig{
		New: func(t *testing.T, scenario contracttest.Scenario) executor.Executor {
			fixture := map[contracttest.Scenario]string{
				contracttest.MalformedOutput: "malformed",
				contracttest.ExecutionError:  "fail",
				contracttest.PausedLimit:     "paused_limit",
				contracttest.NoisyIdle:       "noisy",
				contracttest.Grandchild:      "grandchild",
				contracttest.CredentialEcho:  "echo",
				contracttest.InterruptedTurn: "interrupted",
			}[scenario]
			cfg := Config{PreflightEnabled: new(false)}
			if scenario == contracttest.MissingBinary {
				cfg.BinaryPath = filepath.Join(t.TempDir(), "missing-daphnis")
			} else {
				cfg.BinaryPath = fakeBinary(t, fixture)
			}
			return New(cfg)
		},
		Configure: func(t *testing.T, scenario contracttest.Scenario, req *executor.ExecuteRequest) contracttest.ScenarioHooks {
			if value := req.Policy.Env[contracttest.CredentialEnv]; value != "" {
				req.Policy.Env["DEEPSEEK_API_KEY"] = value
			}
			dirs := req.Dirs
			hooks := contracttest.ScenarioHooks{CheckDirectories: func(t *testing.T) {
				checkMode(t, filepath.Join(dirs.InstanceConfigDir, "config.toml"), 0o600)
				checkMode(t, filepath.Join(dirs.SessionDataDir, "sessions"), os.ModeDir|0o700)
				checkMode(t, filepath.Join(dirs.SessionDataDir, "sessions", "daphnis-test-session-1.json"), 0o600)
				checkMode(t, filepath.Join(dirs.StepArtifactDir, "last-message.txt"), 0o600)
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
		StepID:    "step-1",
		Workspace: makeDirectory(t, root, "workspace"),
		Prompt:    "write a fixture",
		Dirs: executor.ExecutionDirs{
			InstanceConfigDir: filepath.Join(root, "config"),
			SessionDataDir:    filepath.Join(root, "home"),
			StepArtifactDir:   filepath.Join(root, "step-1"),
		},
		Policy: executor.Policy{
			Timeout: 5 * time.Second,
			Env:     map[string]string{"DEEPSEEK_API_KEY": "test-daphnis-api-key"},
		},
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

func writeSkillFiles(t *testing.T, root string, files map[string]string) map[string]string {
	t.Helper()
	digests := make(map[string]string, len(files))
	for rel, content := range files {
		target := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, target, content)
		sum := sha256.Sum256([]byte(content))
		digests[rel] = fmt.Sprintf("%x", sum)
	}
	return digests
}

func TestIsolationAndSecrets(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("MIMO_API_KEY", "")
	t.Setenv("CSM_UNRELATED_SECRET", "host-secret")
	t.Setenv("HTTPS_PROXY", "http://host-proxy.invalid")
	t.Setenv("http_proxy", "http://host-proxy.invalid")
	home := t.TempDir()
	t.Setenv("HOME", home)
	personal := makeDirectory(t, home, ".daphnis")
	original := filepath.Join(personal, ".env")
	const secret = "dotenv-fixture-secret-7731"
	writeFixture(t, original, "LLM_PROVIDER=deepseek\nLLM_MODEL=deepseek-flash\nDEEPSEEK_BASE_URL=https://api.example.invalid\nDEEPSEEK_API_KEY="+secret+"\n")
	wantOriginal, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}

	ex := New(Config{BinaryPath: fakeBinary(t, "file_echo"), PreflightEnabled: new(false)})
	req := testRequest(t)
	req.Policy.Env = map[string]string{"CSM_POLICY_UNRELATED": "policy-ignored"}
	var events []executor.Event
	req.OnEvent = func(e executor.Event) { events = append(events, e) }

	res, err := ex.Execute(t.Context(), req)
	if err != nil || !res.OK || res.Observed.Usage.ReasoningOutputTokens != 3 || res.Observed.Usage.CachedInputTokens != 4 {
		t.Fatalf("isolated execution failed: %+v (%v)", res, err)
	}
	copiedEnv := filepath.Join(req.Dirs.SessionDataDir, ".env")
	checkMode(t, copiedEnv, 0o600)
	checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "sessions"), os.ModeDir|0o700)
	checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "skills"), os.ModeDir|0o700)
	if strings.Contains(res.Reported.Summary, secret) || !strings.Contains(res.Reported.Summary, "[REDACTED]") {
		t.Fatalf("reported summary leaked .env secret: %q", res.Reported.Summary)
	}
	if strings.Contains(res.Observed.StderrTail, secret) {
		t.Fatalf("stderr tail leaked .env secret: %q", res.Observed.StderrTail)
	}
	for _, ev := range events {
		if strings.Contains(ev.Message, secret) {
			t.Fatalf("stream event leaked .env secret: %+v", ev)
		}
	}
	gotOriginal, err := os.ReadFile(original)
	if err != nil || string(gotOriginal) != string(wantOriginal) {
		t.Fatalf("personal .env modified: %v", err)
	}

	// Host .daphnis and .agents overlap checks.
	overlapReq := testRequest(t)
	overlapReq.Dirs.SessionDataDir = personal
	if _, err := ex.Execute(t.Context(), overlapReq); err == nil {
		t.Fatal("accepted host .daphnis as session directory")
	}
	agentsReq := testRequest(t)
	agentsReq.Dirs.SessionDataDir = filepath.Join(home, ".agents")
	if _, err := ex.Execute(t.Context(), agentsReq); err == nil {
		t.Fatal("accepted host .agents as session directory")
	}
}

func TestSessionContinueFailureDoesNotFallback(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	for _, tc := range []struct {
		name, fixture string
		action        executor.SessionAction
	}{
		{"missing_session_id", "missing_session", executor.SessionActionContinue},
		{"mismatched_session_id", "mismatch", executor.SessionActionContinue},
		{"interrupted_session_cannot_continue", "interrupted_continue", executor.SessionActionContinue},
		{"nonexistent_session_file", "success", executor.SessionActionContinue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := New(Config{BinaryPath: fakeBinary(t, tc.fixture), PreflightEnabled: new(false)})
			req := testRequest(t)
			req.Session = executor.SessionRef{
				Executor:  Name,
				SessionID: "daphnis-test-session-1",
				Action:    tc.action,
			}
			res, err := ex.Execute(t.Context(), req)
			var failure *executor.ExecutionError
			if res.OK || !errors.As(err, &failure) {
				t.Fatalf("expected failure on broken continue, got %+v (%v)", res, err)
			}
			if res.Observed.Session.SessionID != "" && res.Observed.Session.SessionID != req.Session.SessionID && tc.fixture != "mismatch" {
				t.Fatalf("unexpected fallback session created: %+v", res.Observed.Session)
			}
		})
	}
}

func TestManagedSkillsIsolation(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	snapshot := makeDirectory(t, t.TempDir(), "snapshot")
	skillMD := "---\nname: alpha-skill\ndescription: Alpha skill.\n---\n\nSkill instructions.\n"
	digests := writeSkillFiles(t, snapshot, map[string]string{"alpha-skill/SKILL.md": skillMD})

	req := testRequest(t)
	req.Resources = executor.ManagedResources{
		SkillsDir:    snapshot,
		SkillDigests: digests,
		MCPEnabled:   true,
	}
	mcpFile := filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json")
	if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, mcpFile, `{"schema_version":1,"servers":{"local-srv":{"transport":"stdio","command":"echo","args":["ok"],"env_vars":["MCP_FIXTURE_TOKEN"]}}}`)
	req.Resources.MCPServerNames = []string{"local-srv"}
	t.Setenv("MCP_FIXTURE_TOKEN", "mcp-secret-99")

	ex := New(Config{BinaryPath: fakeBinary(t, "skills_and_mcp"), AllowManagedMCP: new(true), PreflightEnabled: new(false)})
	res, err := ex.Execute(t.Context(), req)
	if err != nil || !res.OK {
		t.Fatalf("managed skills + MCP failed: %+v (%v)", res, err)
	}
	if !strings.Contains(strings.Join(res.Observed.SecurityBoundary.Notes, "\n"), "Managed MCP is explicitly enabled via --mcp") {
		t.Fatalf("security boundary omitted explicit MCP warning: %+v", res.Observed.SecurityBoundary)
	}
	checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "skills", "alpha-skill", "SKILL.md"), 0o600)
	checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "skills.json"), 0o600)
	checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "mcp.json"), 0o600)

	// Next step with skills and MCP disabled must purge previous staged files.
	req2 := testRequest(t)
	req2.Dirs.SessionDataDir = req.Dirs.SessionDataDir
	req2.Resources = executor.ManagedResources{}
	ex2 := New(Config{BinaryPath: fakeBinary(t, "success"), PreflightEnabled: new(false)})
	res2, err := ex2.Execute(t.Context(), req2)
	if err != nil || !res2.OK {
		t.Fatalf("cleanup step failed: %+v (%v)", res2, err)
	}
	for _, stale := range []string{
		filepath.Join(req.Dirs.SessionDataDir, "skills", "alpha-skill"),
		filepath.Join(req.Dirs.SessionDataDir, "skills.json"),
		filepath.Join(req.Dirs.SessionDataDir, "mcp.json"),
	} {
		if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale managed file persisted: %s (%v)", stale, err)
		}
	}
}

func TestRejectUnsafeManagedSkillsAndMCP(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *executor.ExecuteRequest)
		want  string
	}{
		{
			name: "digest_mismatch",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				root := makeDirectory(t, t.TempDir(), "snap")
				req.Resources = executor.ManagedResources{
					SkillsDir:    root,
					SkillDigests: writeSkillFiles(t, root, map[string]string{"alpha-skill/SKILL.md": "ok"}),
				}
				writeFixture(t, filepath.Join(root, "alpha-skill/SKILL.md"), "tampered")
			},
			want: "SHA-256 digest mismatch",
		},
		{
			name: "symlink_skills_dir",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				root := makeDirectory(t, t.TempDir(), "snap")
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(root, link); err != nil {
					t.Fatal(err)
				}
				req.Resources = executor.ManagedResources{
					SkillsDir:    link,
					SkillDigests: writeSkillFiles(t, root, map[string]string{"alpha-skill/SKILL.md": "ok"}),
				}
			},
			want: "without symlinks",
		},
		{
			name: "incompatible_skill_name",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				root := makeDirectory(t, t.TempDir(), "snap")
				req.Resources = executor.ManagedResources{
					SkillsDir:    root,
					SkillDigests: writeSkillFiles(t, root, map[string]string{"Bad_Skill/SKILL.md": "ok"}),
				}
			},
			want: "incompatible with Daphnis",
		},
		{
			name: "missing_mcp_json",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"srv"}}
			},
			want: "mcp.json",
		},
		{
			name: "incompatible_mcp_name",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"bad_name":{"transport":"stdio","command":"echo"}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"bad_name"}}
			},
			want: "incompatible with Daphnis",
		},
		{
			name: "reserved_mcp_env_var",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"local-srv":{"transport":"stdio","command":"echo","env_vars":["LD_PRELOAD"]}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"local-srv"}}
			},
			want: "disallowed or duplicate env var",
		},
		{
			name: "provider_key_in_mcp_env_var",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"local-srv":{"transport":"stdio","command":"echo","env_vars":["OPENAI_API_KEY"]}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"local-srv"}}
			},
			want: "disallowed or duplicate env var",
		},
		{
			name: "mcp_command_embedded_credential",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"local-srv":{"transport":"stdio","command":"echo","args":["--token=secret"]}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"local-srv"}}
			},
			want: "exclude credentials",
		},
		{
			name: "undeclared_mcp_server_when_names_empty",
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"hidden-srv":{"transport":"stdio","command":"echo"}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true}
			},
			want: "do not match pinned MCPServerNames",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t)
			tc.setup(t, &req)
			res, err := New(Config{BinaryPath: fakeBinary(t, "success"), AllowManagedMCP: new(true), PreflightEnabled: new(false)}).Execute(t.Context(), req)
			if err == nil || res.FailureKind != executor.FailureEnvError || res.Observed.ExitCode != -1 ||
				res.Observed.Artifacts.StdoutLog != "" || !strings.Contains(res.FailureMessage, tc.want) {
				t.Fatalf("unsafe resource accepted or misreported: %+v (%v)", res, err)
			}
		})
	}
}

func TestSecurityPolicyAndManagedMCPOptIn(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	binary := fakeBinary(t, "success")

	for _, tc := range []struct {
		name  string
		cfg   Config
		setup func(*testing.T, *executor.ExecuteRequest)
		want  string
	}{
		{
			name: "require_native_sandbox",
			cfg:  Config{BinaryPath: binary, PreflightEnabled: new(false)},
			setup: func(_ *testing.T, req *executor.ExecuteRequest) {
				req.Policy.RequireNativeSandbox = true
			},
			want: "native sandbox",
		},
		{
			name: "require_network_isolation",
			cfg:  Config{BinaryPath: binary, PreflightEnabled: new(false)},
			setup: func(_ *testing.T, req *executor.ExecuteRequest) {
				req.Policy.RequireNetworkIsolation = true
			},
			want: "network isolation",
		},
		{
			name: "non_none_sandbox_mode",
			cfg:  Config{BinaryPath: binary, PreflightEnabled: new(false)},
			setup: func(_ *testing.T, req *executor.ExecuteRequest) {
				req.Policy.SandboxMode = "workspace-write"
			},
			want: "sandbox mode none",
		},
		{
			name: "non_full_approval_mode",
			cfg:  Config{BinaryPath: binary, PreflightEnabled: new(false)},
			setup: func(_ *testing.T, req *executor.ExecuteRequest) {
				req.Policy.ApprovalMode = "never"
			},
			want: "approval mode full",
		},
		{
			name: "managed_mcp_disabled_by_default",
			cfg:  Config{BinaryPath: binary, PreflightEnabled: new(false)},
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"local-srv":{"transport":"stdio","command":"echo"}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"local-srv"}}
			},
			want: "allow_managed_mcp=true",
		},
		{
			name: "http_mcp_requires_network_access",
			cfg:  Config{BinaryPath: binary, AllowManagedMCP: new(true), PreflightEnabled: new(false)},
			setup: func(t *testing.T, req *executor.ExecuteRequest) {
				if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"),
					`{"schema_version":1,"servers":{"remote-srv":{"transport":"http","url":"https://mcp.example.invalid/mcp"}}}`)
				req.Resources = executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"remote-srv"}}
			},
			want: "requires policy network_access=true",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest(t)
			tc.setup(t, &req)
			res, err := New(tc.cfg).Execute(t.Context(), req)
			var failure *executor.ExecutionError
			if res.OK || !errors.As(err, &failure) || failure.Kind != executor.FailurePolicyUnsupported ||
				res.Outcome != executor.OutcomePolicyUnsupported || res.Observed.ExitCode != -1 ||
				res.Observed.Artifacts.StdoutLog != "" || !strings.Contains(res.FailureMessage, tc.want) {
				t.Fatalf("expected FailurePolicyUnsupported containing %q, got %+v (%v)", tc.want, res, err)
			}
		})
	}

	// Verify readiness check also fails closed when MCP is enabled without allow_managed_mcp.
	reg := Registration()
	raw, err := json.Marshal(configDocument{BinaryPath: new(binary)})
	if err != nil {
		t.Fatal(err)
	}
	report := reg.Check(t.Context(), registry.CheckRequest{
		Config:    raw,
		Workspace: t.TempDir(),
		Preflight: new(false),
		Resources: executor.ManagedResources{MCPEnabled: true, MCPServerNames: []string{"local-srv"}},
	})
	if report.OK {
		t.Fatalf("expected readiness check to reject MCP without allow_managed_mcp: %+v", report)
	}
}

func TestDotEnvFilteringAndWorkspaceIsolation(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("MIMO_API_KEY", "host-mimo-should-not-leak")
	t.Setenv("OPENAI_API_KEY", "host-openai-should-not-leak")
	t.Setenv("TAVILY_API_KEY", "host-tavily-should-not-leak")

	home := t.TempDir()
	t.Setenv("HOME", home)
	personal := makeDirectory(t, home, ".daphnis")
	sourceEnv := filepath.Join(personal, ".env")
	writeFixture(t, sourceEnv, strings.Join([]string{
		"LLM_PROVIDER=deepseek",
		"LLM_MODEL=deepseek-flash",
		"DEEPSEEK_BASE_URL=https://api.example.invalid",
		"DEEPSEEK_API_KEY=deepseek-allowed-secret-5511",
		"MIMO_API_KEY=mimo-disallowed-secret-6622",
		"MIMO_BASE_URL=https://mimo.example.invalid",
		"TAVILY_API_KEY=tavily-disallowed-secret-7733",
		"OPENAI_API_KEY=openai-unrelated-secret-8844",
		"ANTHROPIC_API_KEY=anthropic-unrelated-secret-9955",
		"GITHUB_TOKEN=github-unrelated-secret-1100",
		"HTTP_PROXY=http://user:pass@personal-proxy.invalid:8080",
	}, "\n")+"\n")

	req := testRequest(t)
	req.Policy.Env = map[string]string{
		"MIMO_API_KEY":   "policy-mimo-disallowed",
		"TAVILY_API_KEY": "policy-tavily-disallowed",
		"OPENAI_API_KEY": "policy-openai-disallowed",
	}
	ex := New(Config{BinaryPath: fakeBinary(t, "file_echo"), Provider: "deepseek", PreflightEnabled: new(false)})
	res, err := ex.Execute(t.Context(), req)
	if err != nil || !res.OK {
		t.Fatalf("filtered .env execution failed: %+v (%v)", res, err)
	}

	copiedBytes, err := os.ReadFile(filepath.Join(req.Dirs.SessionDataDir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	copied := string(copiedBytes)
	if !strings.Contains(copied, "DEEPSEEK_API_KEY=deepseek-allowed-secret-5511") {
		t.Fatalf("copied .env missing active provider key: %q", copied)
	}
	for _, forbidden := range []string{
		"MIMO_API_KEY", "mimo-disallowed-secret-6622", "MIMO_BASE_URL",
		"TAVILY_API_KEY", "tavily-disallowed-secret-7733",
		"OPENAI_API_KEY", "openai-unrelated-secret-8844",
		"ANTHROPIC_API_KEY", "anthropic-unrelated-secret-9955",
		"GITHUB_TOKEN", "github-unrelated-secret-1100",
		"HTTP_PROXY", "personal-proxy.invalid",
	} {
		if strings.Contains(copied, forbidden) {
			t.Fatalf("copied .env leaked unrelated entry %q: %q", forbidden, copied)
		}
	}

	// Explicit AuthEnvVar must not silently fall back to host ~/.daphnis/.env when unset.
	missingEnvEx := New(Config{
		BinaryPath:       fakeBinary(t, "success"),
		Provider:         "deepseek",
		AuthEnvVar:       "CSM_DAPHNIS_EXPLICIT_MISSING_KEY",
		PreflightEnabled: new(false),
	})
	missingReq := testRequest(t)
	missingReq.Policy.Env = nil
	if res, err := missingEnvEx.Execute(t.Context(), missingReq); err == nil || res.OK {
		t.Fatalf("explicit AuthEnvVar fell back to host .env: %+v (%v)", res, err)
	}

	// Workspace overlapping with SessionDataDir must be rejected before launch.
	overlapReq := testRequest(t)
	overlapReq.Dirs.SessionDataDir = filepath.Join(overlapReq.Workspace, ".daphnis-session")
	if res, err := ex.Execute(t.Context(), overlapReq); err == nil || res.OK || !strings.Contains(res.FailureMessage, "overlap with the workspace") {
		t.Fatalf("accepted SessionDataDir inside workspace: %+v (%v)", res, err)
	}
}

func TestPreflightAndProxy(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"api.example.invalid"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, certTemplate, certTemplate, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	dialer := func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			tlsConn := tls.Server(server, &tls.Config{
				Certificates: []tls.Certificate{{Certificate: [][]byte{certDER}, PrivateKey: key}},
			})
			_ = tlsConn.Handshake()
		}()
		return client, nil
	}

	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("DEEPSEEK_BASE_URL", "https://api.example.invalid")
	ex := New(Config{
		BinaryPath:       fakeBinary(t, "success"),
		Provider:         "deepseek",
		PreflightDialer:  dialer,
		preflightRootCAs: pool,
	})
	if err := ex.Preflight(t.Context(), executor.PreflightRequest{Workspace: t.TempDir()}); err != nil {
		t.Fatalf("TLS preflight failed: %v", err)
	}
}

func TestDaphnisRegistrationContract(t *testing.T) {
	const (
		proxyUser     = "fixture-proxy-user"
		proxyPassword = "fixture-proxy-password"
		proxyURL      = "http://" + proxyUser + ":" + proxyPassword + "@proxy.invalid"
		unknownValue  = "fixture-unknown-config-value"
	)
	auth := registry.AuthSelector{EnvVar: "CSM_DAPHNIS_REGISTRATION_TEST_KEY"}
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
		ValidConfig:  json.RawMessage(`{"instance_name":"registration-fixture","provider":"deepseek","model":"deepseek-flash","thinking":"high","preflight_timeout_ms":500}`),
		InvalidConfigs: []contracttest.InvalidConfigCase{
			{
				Name: "proxy_credentials", Raw: json.RawMessage(`{"proxy":{"https_proxy":"` + proxyURL + `"}}`),
				ForbiddenSubstrings: []string{proxyUser, proxyPassword},
			},
			{Name: "invalid_provider", Raw: json.RawMessage(`{"provider":"unknown"}`)},
			{Name: "invalid_thinking", Raw: json.RawMessage(`{"thinking":"extreme"}`)},
			{Name: "invalid_base_url", Raw: json.RawMessage(`{"base_url":"https://user:secret@api.invalid"}`), ForbiddenSubstrings: []string{"secret"}},
			{Name: "zero_timeout", Raw: json.RawMessage(`{"preflight_timeout_ms":0}`)},
			{Name: "negative_timeout", Raw: json.RawMessage(`{"preflight_timeout_ms":-1}`)},
			{Name: "invalid_instance_name", Raw: json.RawMessage(`{"instance_name":"../unsafe"}`)},
			{
				Name: "unknown_field", Raw: json.RawMessage(`{"api_key":"` + unknownValue + `"}`),
				ForbiddenSubstrings: []string{unknownValue},
			},
		},
		ValidFlagOverrides: map[string]any{
			"daphnis-provider":          "deepseek",
			"daphnis-model":             "deepseek-flash",
			"daphnis-thinking":          "high",
			"daphnis-allow-managed-mcp": false,
			"daphnis-http-proxy":        "http://proxy.invalid",
			"daphnis-preflight":         false,
			"daphnis-preflight-timeout": 350 * time.Millisecond,
		},
		InvalidFlagOverrides: []contracttest.InvalidFlagCase{
			{Name: "negative_timeout", Values: map[string]any{"daphnis-preflight-timeout": -time.Second}},
			{Name: "invalid_provider", Values: map[string]any{"daphnis-provider": "bad"}},
			{
				Name: "proxy_credentials", Values: map[string]any{"daphnis-https-proxy": proxyURL},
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

func TestDaphnisCLIVersionProbe(t *testing.T) {
	reg := Registration()
	support := reg.VersionSupport
	if len(support.VerifiedVersions) != 1 || support.VerifiedVersions[0] != "0.2.0" ||
		support.MinVersion != "" || len(support.IncompatibleVersions) != 0 {
		t.Fatalf("unexpected CLI version support: %+v", support)
	}
	for _, tc := range []struct {
		scenario   string
		normalized string
		status     registry.CompatibilityStatus
	}{
		{"success", "0.2.0", registry.CompatibilityVerified},
		{"version_unknown", "0.3.0", registry.CompatibilityUnknown},
		{"version_prerelease", "0.3.0-rc.1", registry.CompatibilityUnknown},
		{"version_unparseable", "", registry.CompatibilityProbeFailed},
		{"version_fails", "", registry.CompatibilityProbeFailed},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			raw, err := reg.ApplyFlagOverrides(reg.DefaultConfig(), map[string]any{"daphnis-bin": fakeBinary(t, tc.scenario)})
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
	binary := fakeBinary(t, "success")
	const token = "fixture-secret-api-key"
	auth := registry.AuthSelector{EnvVar: "CSM_DAPHNIS_INSTANCE_TEST_KEY"}
	t.Setenv(auth.EnvVar, token)
	raw, err := reg.ApplyFlagOverrides(reg.DefaultConfig(), map[string]any{
		"daphnis-bin":               binary,
		"daphnis-provider":          "deepseek",
		"daphnis-model":             "deepseek-flash",
		"daphnis-thinking":          "high",
		"daphnis-http-proxy":        "http://proxy.invalid",
		"daphnis-preflight":         false,
		"daphnis-preflight-timeout": 350 * time.Millisecond,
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
	if cfg.InstanceName != "test-instance" || cfg.Provider != "deepseek" || cfg.Model != "deepseek-flash" ||
		cfg.Thinking != "high" || cfg.Proxy.HTTPProxy != "http://proxy.invalid" ||
		cfg.AuthEnvVar != auth.EnvVar || cfg.PreflightTimeout != 350*time.Millisecond || enabled(cfg.PreflightEnabled) {
		t.Fatalf("configuration flags not applied: %+v", cfg)
	}
	report := reg.Check(t.Context(), registry.CheckRequest{Config: raw, Auth: auth, Workspace: t.TempDir()})
	if !report.OK || report.LiveAuthVerified || report.CLIVersion == nil || report.CLIVersion.Status != registry.CompatibilityVerified ||
		len(report.Checks) != 7 || !report.Checks[6].Skipped {
		t.Fatalf("unexpected offline readiness report: %+v", report)
	}
}

func TestStructuredTransportFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		message   string
		exit      int
		retryable bool
	}{
		{"upstream TLS handshake timeout", 1, true},
		{"upstream returned 502 Bad Gateway", 1, true},
		{"upstream returned 429 Too Many Requests", 1, true},
		{"HTTP 401 unauthorized after a connection reset", 1, false},
		{"HTTP 403 forbidden after a connection reset", 1, false},
		{"missing credentials", 1, false},
		{"TLS certificate verification failed", 1, false},
		{"error sending request", 1, false},
		{"connection reset", 4, false},
	} {
		result := &cliResultData{Status: "FAILED", ExitCode: tc.exit, Error: tc.message}
		got := classifyTransportFailure(result, executor.ObservedExecution{ExitCode: tc.exit})
		if (got != nil) != tc.retryable || (got != nil && (!got.Retryable || got.Kind != executor.FailureEnvError)) {
			t.Errorf("classification of %q (exit %d) = %+v", tc.message, tc.exit, got)
		}
	}
}
