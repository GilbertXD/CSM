package codex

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
	path := filepath.Join(t.TempDir(), "fake-codex")
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	versionLine, versionExit := "codex-cli 0.171.0", 0
	switch scenario {
	case "version_unknown":
		versionLine = "codex 0.172.0"
	case "version_prerelease":
		versionLine = "codex-cli 0.174.0-alpha.17"
	case "version_unparseable":
		versionLine = "codex-cli development"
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
    printf '%s\n' 'Falling back from WebSockets; failed to refresh available models' 'Reconnecting...' >&2
    printf '%s\n' '{"type":"error","message":"Reconnecting... 1/5 (stream disconnected)"}'
    /bin/sleep 0.012
done
`
	} else {
		script += "export GORACE=atexit_sleep_ms=0\n"
		script += "exec " + quote(binary) + " -test.run=^TestFakeCodexProcess$ -- " + quote(scenario) + " \"$@\"\n"
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFakeCodexProcess(t *testing.T) {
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
	output, thread, resume := checkFakeArgs(t, args, scenario)
	home := os.Getenv("CODEX_HOME")
	for _, name := range []string{"CSM_UNRELATED_SECRET", "CSM_POLICY_UNRELATED", "CODEX_SANDBOX", "OPENAI_ORG_ID"} {
		if _, ok := os.LookupEnv(name); ok {
			t.Fatalf("unexpected inherited environment key %s", name)
		}
	}
	if os.Getenv("HOME") != home || home == "" {
		t.Fatal("child HOME must use the isolated CODEX_HOME")
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"} {
		expected := ""
		if scenario == "proxy" {
			expected = map[string]string{"HTTPS_PROXY": "http://proxy.invalid:8080", "NO_PROXY": "internal.invalid"}[name]
		}
		if os.Getenv(name) != expected || os.Getenv(strings.ToLower(name)) != expected {
			t.Fatalf("unexpected proxy environment key %s", name)
		}
	}
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(kind string, fields map[string]any) {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["type"] = kind
		if err := json.NewEncoder(os.Stdout).Encode(fields); err != nil {
			t.Fatal(err)
		}
	}
	if scenario == "grandchild" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFakeCodexProcess$", "--", "child")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	if scenario == "transport" {
		for range 5 {
			emit("error", map[string]any{"message": "upstream transport error: connection reset"})
		}
		time.Sleep(time.Minute)
	}
	if scenario == "stderr_transport" {
		for range 5 {
			fmt.Fprintln(os.Stderr, "upstream transport error: connection reset")
		}
		time.Sleep(time.Minute)
	}

	secret := os.Getenv("OPENAI_API_KEY")
	if scenario == "file_echo" {
		data, err := os.ReadFile(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		var auth struct {
			Tokens map[string]string `json:"tokens"`
		}
		if json.Unmarshal(data, &auth) != nil {
			t.Fatal("invalid private credential fixture")
		}
		secret = auth.Tokens["access_token"]
	}
	if scenario == "fail" {
		fmt.Fprintln(os.Stderr, "credential: "+secret)
		os.Exit(42)
	}

	if !resume {
		thread = "test-codex-thread"
	}
	session := filepath.Join(home, thread+".prompt")
	summary := "Codex fixture completed"
	if resume {
		initial, err := os.ReadFile(session)
		if err != nil {
			fmt.Fprintln(os.Stderr, "previous session unavailable")
			os.Exit(48)
		}
		summary += fmt.Sprintf(" %x", sha256.Sum256(initial))
	} else if err := os.WriteFile(session, prompt, 0o600); err != nil {
		t.Fatal(err)
	}
	if scenario == "mismatch" && resume {
		thread = "wrong-thread"
	}
	if scenario != "missing_thread" || !resume {
		emit("thread.started", map[string]any{"thread_id": thread})
	}
	emit("turn.started", nil)
	emit("item.started", map[string]any{"item": map[string]string{"type": "command_execution", "command": "fixture"}})
	emit("item.completed", map[string]any{"item": map[string]string{"type": "agent_message", "text": "message " + secret}})
	fmt.Fprintln(os.Stderr, "diagnostic "+secret)
	if scenario == "turn_failed" {
		emit("turn.failed", map[string]any{"error": map[string]string{"message": "fixture failure " + secret}})
		os.Exit(0)
	}
	if scenario == "echo" || scenario == "file_echo" {
		summary += " " + secret
	}
	if scenario == "late_output" {
		emitUsage(emit)
		time.Sleep(35 * time.Millisecond)
	}
	switch {
	case scenario == "malformed":
		err = os.WriteFile(output, []byte(`{"status":"completed"}`), 0o600)
	case scenario == "missing_output" && resume:
	default:
		data, _ := json.Marshal(map[string]any{
			"status": "completed", "summary": summary, "files_changed": []string{}, "commands_run": []string{}, "risks_or_notes": []string{},
		})
		err = os.WriteFile(output, data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	if scenario != "late_output" {
		emitUsage(emit)
	}
	if scenario == "late_output" || scenario == "linger" {
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

func emitUsage(emit func(string, map[string]any)) {
	emit("turn.completed", map[string]any{"usage": map[string]int{
		"input_tokens": 10, "cached_input_tokens": 4, "output_tokens": 2, "total_tokens": 12,
	}})
}

func checkFakeArgs(t *testing.T, args []string, scenario string) (output, thread string, resume bool) {
	t.Helper()
	ordered := func(section []string, expected ...string) {
		t.Helper()
		for _, token := range expected {
			at := slices.Index(section, token)
			if at < 0 {
				t.Fatalf("missing or out of order argument %q in %q", token, args)
			}
			section = section[at+1:]
		}
	}
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	workspaceArg := args[4]
	if !sameDirectory(workspace, workspaceArg) {
		t.Fatalf("workspace flag %q differs from cwd %q", workspaceArg, workspace)
	}
	prefix, suffix := args, args
	if i := slices.Index(args, "resume"); i >= 0 {
		resume, prefix, suffix = true, args[:i], args[i+1:]
		thread = args[len(args)-2]
	}
	ordered(prefix, "exec", "-s", "workspace-write", "-C", workspaceArg, "--add-dir", os.Getenv("TMPDIR"),
		"--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--disable", "api_key_model_discovery",
		"--disable", "plugins", "--disable", "apps", "--disable", "hooks", "--disable", "skill_search")
	ordered(suffix, "-c", `sandbox_mode="workspace-write"`, "-c", "sandbox_workspace_write.network_access=false",
		"-c", `approval_policy="never"`, "-c", "notify=[]", "-c", "features.memories=false", "-c", "features.chronicle=false",
		"-c", "check_for_update_on_startup=false", "--json", "--output-schema", "-o", "-")
	for _, flag := range []string{"--dangerously-bypass-approvals-and-sandbox", "--full-auto", "danger-full-access", "--last"} {
		if slices.Contains(args, flag) {
			t.Fatalf("unexpected bypass flag %q", flag)
		}
	}
	if slices.Contains(suffix, "project_doc_max_bytes=0") != (scenario == "no_docs") {
		t.Fatal("project docs policy differs from test scenario")
	}
	if scenario == "no_docs" {
		ordered(suffix, "-m", "fixture-model", "-c", `model_reasoning_effort="high"`)
	}
	output = args[slices.Index(args, "-o")+1]
	schema := args[slices.Index(args, "--output-schema")+1]
	if !sameDirectory(filepath.Dir(output), filepath.Dir(schema)) ||
		!sameDirectory(filepath.Dir(output), filepath.Dir(os.Getenv("TMPDIR"))) {
		t.Fatal("schema, output, and temporary directory must be per-step artifacts")
	}
	checkMode(t, schema, 0o600)
	return output, thread, resume
}

func sameDirectory(a, b string) bool {
	left, leftErr := os.Stat(a)
	right, rightErr := os.Stat(b)
	return leftErr == nil && rightErr == nil && os.SameFile(left, right)
}
