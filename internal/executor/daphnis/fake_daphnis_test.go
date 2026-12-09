package daphnis

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fakeBinary(t *testing.T, scenario string) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fake-daphnis")
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	versionLine, versionExit := "daphnis 0.2.0", 0
	switch scenario {
	case "version_unknown":
		versionLine = "daphnis 0.3.0"
	case "version_prerelease":
		versionLine = "daphnis 0.3.0-rc.1"
	case "version_unparseable":
		versionLine = "daphnis development"
	case "version_fails":
		versionExit = 1
	}
	script := fmt.Sprintf(`if [ "$#" -eq 1 ] && [ "$1" = "--version" ]; then
    printf '%%s\n' %s
    exit %d
fi
`, quote(versionLine), versionExit)
	if scenario == "noisy" {
		// Emit noise throughout the idle window without waiting for the
		// race-instrumented helper to start.
		script += `while :; do
    printf '%s\n' 'noisy stderr diagnostic' 'retrying request' >&2
    printf '%s\n' '{"type":"model.response_error","session_id":"noisy-session","turn_id":"turn-1","data":{"error":"transient error"}}'
    /bin/sleep 0.012
done
`
	} else {
		script += "export GORACE=atexit_sleep_ms=0\n"
		script += "exec " + quote(binary) + " -test.run=^TestFakeDaphnisProcess$ -- " + quote(scenario) + " \"$@\"\n"
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

type fakeSessionState struct {
	Prompt      string `json:"prompt"`
	RecoveryKey string `json:"recovery_key,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
}

func TestFakeDaphnisProcess(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		return
	}
	scenario := os.Args[separator+1]
	if scenario == "child" {
		lock, err := os.OpenFile("grandchild.lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("grandchild.ready", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}

	args := os.Args[separator+2:]
	opts := checkFakeArgs(t, args, scenario)
	home := os.Getenv("DAPHNIS_HOME")
	for _, name := range []string{"CSM_UNRELATED_SECRET", "CSM_POLICY_UNRELATED", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GITHUB_TOKEN"} {
		if _, ok := os.LookupEnv(name); ok {
			t.Fatalf("unexpected inherited environment key %s", name)
		}
	}
	if scenario == "file_echo" {
		for _, name := range []string{"MIMO_API_KEY", "TAVILY_API_KEY"} {
			if _, ok := os.LookupEnv(name); ok {
				t.Fatalf("unexpected provider or web secret in child env: %s", name)
			}
		}
	}
	if os.Getenv("HOME") != home || home == "" {
		t.Fatal("child HOME must use the isolated DAPHNIS_HOME")
	}
	if cfgPath := os.Getenv("DAPHNIS_CONFIG"); cfgPath == "" {
		t.Fatal("child DAPHNIS_CONFIG must be set")
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"} {
		expected := ""
		if scenario == "proxy" {
			expected = map[string]string{"HTTPS_PROXY": "http://proxy.invalid:8080", "NO_PROXY": "internal.invalid"}[name]
		}
		if os.Getenv(name) != expected || os.Getenv(strings.ToLower(name)) != expected {
			t.Fatalf("unexpected proxy environment key %s: got %q/%q, want %q", name, os.Getenv(name), os.Getenv(strings.ToLower(name)), expected)
		}
	}

	promptBytes, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(promptBytes)
	if opts.recover && prompt != "" {
		fmt.Fprintln(os.Stderr, "A recovery action cannot accept a new prompt.")
		os.Exit(2)
	}

	emit := func(kind, sid, tid string, data map[string]any) {
		if data == nil {
			data = map[string]any{}
		}
		env := map[string]any{
			"type":       kind,
			"ts":         time.Now().UTC().Format(time.RFC3339Nano),
			"session_id": sid,
			"turn_id":    tid,
			"data":       data,
		}
		if err := json.NewEncoder(os.Stdout).Encode(env); err != nil {
			t.Fatal(err)
		}
	}

	if scenario == "grandchild" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFakeDaphnisProcess$", "--", "child")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	secret := os.Getenv("DEEPSEEK_API_KEY")
	if secret == "" {
		secret = os.Getenv("CSM_CONTRACT_TEST_TOKEN")
	}
	if scenario == "file_echo" {
		parsed, err := readDotEnv(filepath.Join(home, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		secret = parsed["DEEPSEEK_API_KEY"]
	}
	if scenario == "fail" {
		fmt.Fprintln(os.Stderr, "credential: "+secret)
		emit("cli.result", "", "", map[string]any{
			"protocol_version": "1",
			"daphnis_version":  "0.2.0",
			"status":           "FAILED",
			"exit_code":        1,
			"output_text":      "",
			"error":            "scripted error " + secret,
		})
		os.Exit(1)
	}

	sid := "daphnis-test-session-1"
	if opts.session != "" {
		sid = opts.session
	}
	sessionFile := filepath.Join(home, "sessions", sid+".json")
	summary := "Daphnis fixture completed"

	if opts.recover {
		raw, err := os.ReadFile(sessionFile)
		if err != nil {
			emit("cli.result", sid, "turn-rec", map[string]any{
				"protocol_version": "1", "status": "FAILED", "exit_code": 2,
				"error": "Session not found",
			})
			os.Exit(2)
		}
		var state fakeSessionState
		if json.Unmarshal(raw, &state) != nil {
			t.Fatal("invalid fake session file")
		}
		if !state.Interrupted || opts.recoveryKey == "" || opts.recoveryKey != state.RecoveryKey {
			emit("cli.result", sid, "turn-rec", map[string]any{
				"protocol_version": "1", "status": "FAILED", "exit_code": 2,
				"error": "Session recovery does not match the requested action or key.",
			})
			os.Exit(2)
		}
		state.Interrupted = false
		state.RecoveryKey = ""
		updated, _ := json.Marshal(state)
		if err := os.WriteFile(sessionFile, updated, 0o600); err != nil {
			t.Fatal(err)
		}
		summary += fmt.Sprintf(" %x", sha256.Sum256([]byte(state.Prompt)))
	} else if opts.session != "" {
		raw, err := os.ReadFile(sessionFile)
		if err != nil {
			emit("cli.result", sid, "turn-cont", map[string]any{
				"protocol_version": "1", "status": "FAILED", "exit_code": 2,
				"error": "Session does not exist",
			})
			os.Exit(2)
		}
		var state fakeSessionState
		if json.Unmarshal(raw, &state) != nil {
			t.Fatal("invalid fake session file")
		}
		if state.Interrupted || scenario == "interrupted_continue" {
			emit("cli.result", sid, "turn-cont", map[string]any{
				"protocol_version": "1", "status": "FAILED", "exit_code": 2,
				"error": "The previous turn was interrupted. Use --continue or --terminate.",
			})
			os.Exit(2)
		}
		summary += fmt.Sprintf(" %x", sha256.Sum256([]byte(state.Prompt)))
	} else {
		state := fakeSessionState{Prompt: prompt}
		if scenario == "interrupted" {
			state.Interrupted = true
			state.RecoveryKey = sid + ":0:attempt1"
		}
		data, _ := json.Marshal(state)
		if err := os.WriteFile(sessionFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if scenario == "mismatch" && opts.session != "" {
		sid = "wrong-daphnis-session"
	}
	if scenario != "missing_session" || opts.session == "" {
		emit("cli.started", sid, "", map[string]any{"provider": "deepseek", "model_id": "deepseek-flash"})
	} else {
		sid = ""
	}
	emit("turn.started", sid, "turn-1", nil)
	emit("model.started", sid, "turn-1", map[string]any{"request_number": 1})
	emit("tool.started", sid, "turn-1", map[string]any{"name": "write_file"})
	emit("model.delta", sid, "turn-1", map[string]any{
		"request_number": 1,
		"chunk": map[string]any{
			"choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"content": "delta " + secret}},
			},
		},
	})
	emit("model.usage", sid, "turn-1", map[string]any{
		"request_number": 1,
		"usage": map[string]any{
			"completion_tokens_details": map[string]any{"reasoning_tokens": 3},
		},
	})
	fmt.Fprintln(os.Stderr, "diagnostic "+secret)

	if scenario == "skills_and_mcp" {
		if _, err := os.Stat(filepath.Join(home, "skills", "alpha-skill", "SKILL.md")); err != nil {
			t.Fatalf("expected isolated skill file: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, "skills.json")); err != nil {
			t.Fatalf("expected isolated skills.json: %v", err)
		}
		mcpBytes, err := os.ReadFile(filepath.Join(home, "mcp.json"))
		if err != nil {
			t.Fatalf("expected isolated mcp.json: %v", err)
		}
		if !strings.Contains(string(mcpBytes), `"state": "on_demand"`) || os.Getenv("MCP_FIXTURE_TOKEN") != "mcp-secret-99" {
			t.Fatalf("unexpected MCP setup: %s env=%q", mcpBytes, os.Getenv("MCP_FIXTURE_TOKEN"))
		}
	}

	if scenario == "echo" || scenario == "file_echo" {
		summary += " " + secret
	}
	if scenario == "malformed" {
		_, _ = fmt.Fprintln(os.Stdout, `{"type":"cli.result","session_id":"`+sid+`","data":"not-an-object"}`)
		os.Exit(0)
	}

	if scenario == "paused_limit" {
		emit("turn.finished", sid, "turn-1", map[string]any{"status": "PAUSED_LIMIT"})
		emit("cli.result", sid, "turn-1", map[string]any{
			"protocol_version": "1",
			"status":           "PAUSED_LIMIT",
			"exit_code":        3,
			"output_text":      "",
			"notice":           "Reached max_primary_requests limit.",
			"usage": map[string]any{
				"prompt_tokens": 12, "completion_tokens": 4, "total_tokens": 16,
				"requests": 1, "reported_requests": 1, "cached_prompt_tokens": 2,
			},
		})
		os.Exit(3)
	}

	if scenario == "interrupted" && !opts.recover {
		emit("turn.finished", sid, "turn-1", map[string]any{"status": "PAUSED_LIMIT"})
		emit("cli.result", sid, "turn-1", map[string]any{
			"protocol_version": "1",
			"status":           "PAUSED_LIMIT",
			"exit_code":        3,
			"output_text":      "",
			"notice":           "Interrupted turn paused; use --continue.",
			"recovery": map[string]any{
				"kind": "INTERRUPTED_TURN", "message_index": 0, "key": sid + ":0:attempt1",
			},
			"usage": map[string]any{
				"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15,
				"requests": 1, "reported_requests": 1,
			},
		})
		os.Exit(3)
	}

	if err := os.WriteFile(opts.output, []byte(summary), 0o600); err != nil {
		t.Fatal(err)
	}
	emit("turn.finished", sid, "turn-1", map[string]any{"status": "COMPLETED"})
	emit("cli.result", sid, "turn-1", map[string]any{
		"protocol_version": "1",
		"daphnis_version":  "0.2.0",
		"status":           "COMPLETED",
		"exit_code":        0,
		"output_text":      summary,
		"usage": map[string]any{
			"prompt_tokens": 15, "completion_tokens": 7, "total_tokens": 22,
			"requests": 1, "reported_requests": 1, "cached_prompt_tokens": 4,
		},
	})
	os.Exit(0)
}

type fakeParsedArgs struct {
	workspace   string
	session     string
	recover     bool
	recoveryKey string
	output      string
}

func checkFakeArgs(t *testing.T, args []string, scenario string) fakeParsedArgs {
	t.Helper()
	var parsed fakeParsedArgs
	if len(args) == 0 || args[0] != "run" {
		t.Fatalf("expected daphnis run, got %q", args)
	}
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--workspace":
			i++
			parsed.workspace = args[i]
		case "--session":
			i++
			parsed.session = args[i]
		case "--continue", "--retry":
			parsed.recover = true
		case "--recovery-key":
			i++
			parsed.recoveryKey = args[i]
		case "-o":
			i++
			parsed.output = args[i]
		}
	}
	if !slices.Contains(args, "--approval-mode") || !slices.Contains(args, "full") {
		t.Fatalf("missing --approval-mode full in %q", args)
	}
	if !slices.Contains(args, "--output") || !slices.Contains(args, "jsonl") {
		t.Fatalf("missing --output jsonl in %q", args)
	}
	if scenario == "web_enabled" {
		if !slices.Contains(args, "--web") {
			t.Fatalf("expected --web in %q", args)
		}
	} else if !slices.Contains(args, "--no-web") {
		t.Fatalf("expected --no-web in %q", args)
	}
	if scenario == "skills_and_mcp" {
		if !slices.Contains(args, "--mcp") {
			t.Fatalf("expected --mcp in %q", args)
		}
	} else if !slices.Contains(args, "--no-mcp") {
		t.Fatalf("expected --no-mcp in %q", args)
	}
	if parsed.output == "" {
		t.Fatalf("missing -o output path in %q", args)
	}
	if !sameDirectory(filepath.Dir(parsed.output), filepath.Dir(os.Getenv("TMPDIR"))) {
		t.Fatalf("output path %q must be inside step artifact dir", parsed.output)
	}
	if !parsed.recover && args[len(args)-1] != "-" {
		t.Fatalf("non-recovery run must end with stdin prompt '-', got %q", args)
	}
	if parsed.recover && args[len(args)-1] == "-" {
		t.Fatalf("recovery run must not pass '-' prompt arg, got %q", args)
	}
	return parsed
}

func sameDirectory(a, b string) bool {
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}
