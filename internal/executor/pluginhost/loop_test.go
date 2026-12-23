package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func piLoopEvent(id int, tool, args, text string, failed bool) string {
	return fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":"id%d","toolName":%q,"args":%s}
{"type":"tool_execution_end","toolCallId":"id%d","toolName":%q,"result":{"content":[{"type":"text","text":%q}]},"isError":%t,"durationMs":%d}
`, id, tool, args, id, tool, text, failed, id)
}

func commandResult(id int, command, output string) string {
	return fmt.Sprintf(`{"type":"item.completed","item":{"type":"command_execution","id":"id%d","command":%q,"aggregated_output":%q,"exit_code":1,"status":"failed"}}
`, id, command, output)
}

// The child would outlive the request unless the loop detector cancels it.
// Check the failure is distinct from user cancellation and is not retryable.
func TestNativeLoopCanceledExecution(t *testing.T) {
	req := fixtureRequest(t)
	meta := hostFixtureMetadata()
	meta.Name = "pi"
	ready := cepp.InspectLocalResult{AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true), EffectiveConfig: meta.DefaultConfig}
	var events strings.Builder
	for i := 1; i < 3; i++ {
		events.WriteString(piLoopEvent(i, "bash", `{"command":"go test"}`, "private test failure", true))
	}
	log := shellQuote(filepath.Join(req.Dirs.StepArtifactDir, "stdout.log"))
	first := piLoopEvent(0, "bash", `{"command":"go test"}`, "private test failure", true)
	before := "printf %s " + shellQuote(first) + " > " + log + "\nsleep 1\nprintf %s " + shellQuote(events.String()) + " >> " + log + "\nsleep 15\n"
	reply := cepp.ExecuteRunResult{OK: new(false), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeFailed, FailureKind: cepp.FailureExecutionError, Message: "too late"}, Reported: &cepp.ExecutionReport{}}
	reg, _ := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodInspectLocal, ready, "")+hostFixtureReply(t, cepp.MethodExecuteRun, reply, before))
	result, err := buildExecutor(t, reg, meta.DefaultConfig).Execute(t.Context(), req)
	if err == nil || result.FailureKind != executor.FailureToolLoop || result.Retryable || result.Observed.Canceled || result.Observed.TimedOut || strings.Contains(err.Error(), "private test failure") {
		t.Fatalf("expected a sanitized loop stop, got %s, err %v", result.FailureKind, err)
	}
}

func TestNativeLoopStopsInFlight(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, meter := watchNative(t.Context(), root, t.TempDir(), "step", "pi")
	defer meter.Close()
	var events strings.Builder
	events.WriteString(`{"type":"message_end","message":{"role":"assistant","usage":{"input":4,"cacheRead":1,"cacheWrite":0,"output":3}}}` + "\n")
	var firstLen int
	for round := range 3 {
		if round == 1 {
			firstLen = events.Len()
		}
		events.WriteString(piLoopEvent(round*3, "read", `{"path":"A"}`, "redacted A", false))
		events.WriteString(piLoopEvent(round*3+1, "read", `{"path":"B"}`, "redacted B", false))
		args := `{"command":"go test","timeout":30}`
		if round == 1 {
			args = `{"timeout":30, "command":"go test"}`
		}
		events.WriteString(piLoopEvent(round*3+2, "bash", args, "redacted test failure", true))
	}
	if err := root.WriteFile("stdout.log", []byte(events.String()[:firstLen]), 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := root.Stat("usage.live.json"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no first poll")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Publishing native usage proves the first poll finished reading the
	// initial failure. CEPP should then win without hiding new tool events.
	meter.Accept(`{"sequence":1,"model_turns":2,"input_tokens":42,"cached_input_tokens":20,"output_tokens":7}`)
	f, err := root.OpenFile("stdout.log", os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(events.String()[firstLen:])
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		if context.Cause(ctx) != errToolLoop {
			t.Fatal(context.Cause(ctx))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not stop a repeating tool sequence")
	}
	s, ok := usage.Observe(root, "step", "pi")
	if !ok || s.Sequence != 1 || s.Input != 42 || s.Output != 7 {
		t.Fatal("missing CEPP count", s)
	}
}

func TestNativeLoopSingleBatchCannotProveStagnation(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, meter := watchNative(t.Context(), root, t.TempDir(), "step", "codex")
	var events strings.Builder
	for i := range 3 {
		events.WriteString(commandResult(i, "go test", "redacted test failure"))
	}
	events.WriteString(`{"type":"turn.completed","usage":{"input_tokens":3,"cached_input_tokens":1,"output_tokens":2}}` + "\n")
	if err := root.WriteFile("stdout.log", []byte(events.String()), 0600); err != nil {
		meter.Close()
		t.Fatal(err)
	}
	meter.Close()
	if context.Cause(ctx) != context.Canceled {
		t.Fatal(context.Cause(ctx))
	}
	raw, err := root.ReadFile("usage.live.json")
	if err != nil || strings.Contains(string(raw), "redacted") {
		t.Fatal("snapshot missing or contained output")
	}
	s, ok := usage.Observe(root, "step", "codex")
	if !ok || s.Input != 3 || s.Output != 2 {
		t.Fatal("missing native count", s)
	}
}

func TestToolGuardRequiresEvidence(t *testing.T) {
	fail := func(id int) string { return piLoopEvent(id, "bash", `{"command":"go test"}`, "FAIL", true) }
	for _, tc := range []struct {
		name, executor string
		events         func(int) string
	}{
		{"only reads", "pi", func(i int) string { return piLoopEvent(i, "read", `{"path":"A"}`, "read", false) }},
		{"read failures", "pi", func(i int) string { return piLoopEvent(i, "read", `{"path":"A"}`, "missing", true) }},
		{"missing command", "pi", func(i int) string { return piLoopEvent(i, "bash", `{"timeout":30}`, "FAIL", true) }},
		{"missing diagnostic", "pi", func(i int) string { return piLoopEvent(i, "bash", `{"command":"go test"}`, " ", true) }},
		{"ambiguous command", "pi", func(i int) string { return piLoopEvent(i, "bash", `{"command":"a","command":"b"}`, "FAIL", true) }},
		{"thinking", "pi", func(i int) string {
			return `{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"test"}}`
		}},
		{"compiling", "pi", func(i int) string { return piLoopEvent(i, "bash", `{"command":"go build"}`, "ok", false) }},
		{"duplicate ids", "pi", func(i int) string { return fail(1) }},
		{"intervening edits", "pi", func(i int) string { return fail(i*2) + piLoopEvent(i*2+1, "edit", `{"path":"A"}`, "ok", false) }},
		{"different arguments", "codex", func(i int) string { return commandResult(i, fmt.Sprintf("check %d", i), "FAIL") }},
		{"different results", "codex", func(i int) string { return commandResult(i, "check", fmt.Sprintf("FAIL %d", i)) }},
		{"no failure output", "codex", func(i int) string { return commandResult(i, "grep needle file", "") }},
		{"unknown executor", "other", fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := toolGuard{workspace: t.TempDir()}
			for i := range 5 {
				for line := range strings.Lines(tc.events(i)) {
					if g.consume(tc.executor, []byte(line), int64(i)) {
						t.Fatal("unexpected stop", i)
					}
				}
			}
		})
	}
}

func TestLoopWorkspaceMutationAndGaps(t *testing.T) {
	dir := t.TempDir()
	g := toolGuard{workspace: dir}
	for i := range 7 {
		switch i {
		case 2:
			if err := os.WriteFile(filepath.Join(dir, "source.go"), []byte("package source"), 0600); err != nil {
				t.Fatal(err)
			}
		case 4:
			g.consume("codex", nil, int64(i))
		}
		stopped := g.consume("codex", []byte(commandResult(i, "go test", "same failure")), int64(i))
		if stopped != (i == 6) {
			t.Fatal("stop at wrong iteration", i, stopped)
		}
	}
}

func TestClaudeLoop(t *testing.T) {
	for _, name := range []string{"Read", "Bash"} {
		g := toolGuard{workspace: t.TempDir()}
		for i := range 3 {
			start := fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":%q,"id":"id%d","input":{"command":"npm test"}}]}}`, name, i)
			end := fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"id%d","content":"failed","is_error":true}]}}`, i)
			if g.consume("claude", []byte(start), int64(i)) || g.consume("claude", []byte(end), int64(i)) != (name == "Bash" && i == 2) {
				t.Fatal(name, i)
			}
		}
	}
}

func TestNativeParentCancellation(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	parent, cancel := context.WithCancelCause(t.Context())
	ctx, meter := watchNative(parent, root, t.TempDir(), "step", "codex")
	cause := errors.New("user stop")
	cancel(cause)
	meter.Close()
	if context.Cause(ctx) != cause {
		t.Fatal(context.Cause(ctx))
	}
}

func TestLoopWorkspaceRestoredMtime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.go")
	must(t, os.WriteFile(path, []byte("package before"), 0600))
	before, err := os.Stat(path)
	must(t, err)
	g := toolGuard{workspace: dir}
	for i := range 3 {
		if i == 2 {
			replacement := filepath.Join(dir, "new.go")
			must(t, os.WriteFile(replacement, []byte("package edited"), 0600))
			must(t, os.Chtimes(replacement, before.ModTime(), before.ModTime()))
			must(t, os.Rename(replacement, path))
		}
		if g.consume("codex", []byte(commandResult(i, "go test", "same failure")), int64(i)) {
			t.Fatal("different file with same size and mtime counted as unchanged")
		}
	}
}
