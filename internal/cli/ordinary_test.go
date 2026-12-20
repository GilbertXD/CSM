package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

func TestOrdinaryShorthandAndGraph(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	f.call(0, "run", "--dry-run", "--run-id", "dry", "--executor", "fake", "--task", "Read the provided text")
	if len(f.probe.calls) != 0 {
		t.Fatal("dry dispatch")
	}
	assertWorktreeFixtureAbsent(t, filepath.Join(os.Getenv("CSM_STATE_DIR"), "dry"))
	store, _ := storage.New(os.Getenv("CSM_STATE_DIR"), storage.StaticGraph)
	var text string
	for i, args := range [][]string{{"--executor", "fake", "--task", "Read the provided text"}, {"--plan", "testdata/ordinary.json"}} {
		v := f.call(0, append([]string{"run"}, args...)...)
		if len(f.probe.calls) != i+1 || v.Delivery != nil || len(v.Trees) != 0 || !v.Nodes["task"].Observed || f.probe.calls[i].Prompt != "Read the provided text" {
			t.Fatal("unexpected side effect or role", v)
		}
		b, err := store.LoadResult(v.ID, *v.Results["task"].Body)
		if err != nil || b.Text == "" || i == 1 && b.Text != text {
			t.Fatal(err, b)
		}
		text = b.Text
		f.call(0, "status", "--run-id", v.ID, "--result", "task", "--result-version", "1")
		f.call(1, "status", "--run-id", v.ID, "--result", "task", "--result-version", "2")
	}
}

func TestOrdinaryParallelAndFanIn(t *testing.T) {
	for _, sum := range []bool{false, true} {
		f := newPlanFixture(t)
		f.probe.write = nil
		f.probe.overlap = make(chan struct{})
		tasks := []any{map[string]string{"id": "a", "executor": "fake", "task": "private-A"}, map[string]string{"id": "b", "executor": "fake", "task": "private-B"}}
		if sum {
			tasks = append(tasks, map[string]any{"id": "c", "executor": "fake", "task": "combine", "depends_on": []string{"a", "b"}})
		}
		data, _ := json.Marshal(map[string]any{"version": 3, "max_parallel": 2, "tasks": tasks})
		v := f.call(0, "run", "--plan", writeResponseFile(t, string(data)))
		if len(f.probe.calls) != len(tasks) || len(v.Results) != len(tasks) || v.Delivery != nil || f.probe.peak != 2 || f.probe.calls[0].Workspace == f.probe.calls[1].Workspace {
			t.Fatal(v)
		}
		if sum {
			prompt := f.probe.calls[2].Prompt
			if strings.Count(prompt, "Fake Executor") != 2 || strings.Contains(prompt, "private-") {
				t.Fatal(prompt)
			}
		}
	}
}

func TestPlainInvalidGraph(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = func(string, int, executor.ExecuteRequest) error { t.Fatal("unexpected execution"); return nil }
	for _, data := range []string{`[]`, `[{"id":"a","task":"t","executor":"fake","depends_on":["a"]}]`, `[{"id":"a","workspace":"direct","executor":"fake","task":"a"},{"id":"b","task":"b","executor":"fake"}]`} {
		f.call(1, "run", "--workspace", f.repo, "--plan", writeResponseFile(t, `{"version":3,"tasks":`+data+`}`))
	}
}

type cancelProbe struct{ executor.Executor }

func (p cancelProbe) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	if req.Prompt == "stop" {
		return fake.New(fake.Config{Scenario: "cancel_with_grandchild"}).Execute(ctx, req)
	}
	return p.Executor.Execute(ctx, req)
}

func TestCancelOneAttempt(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	f.probe.Executor = cancelProbe{f.probe.Executor}
	path := writeResponseFile(t, `{"version":3,"max_parallel":2,"tasks":[{"id":"a","task":"stop","executor":"fake"},{"id":"b","executor":"fake","task":"keep"},{"id":"c","executor":"fake","task":"blocked","depends_on":["a"]}]}`)
	done := make(chan planView, 1)
	go func() { done <- f.call(130, "run", "--timeout", "20s", "--run-id", "cancel", "--plan", path) }()
	for limit := time.Now().Add(12 * time.Second); time.Now().Before(limit); {
		time.Sleep(50 * time.Millisecond)
		f.probe.mu.Lock()
		calls := slices.Clone(f.probe.calls)
		f.probe.mu.Unlock()
		if len(calls) < 2 {
			continue
		}
		for _, req := range calls {
			lock := filepath.Join(req.Dirs.StepArtifactDir, "grandchild.lock")
			file, err := os.Open(lock)
			if err != nil {
				continue
			}
			defer file.Close()
			v := f.call(0, "status", "--run-id", "cancel")
			for _, a := range v.Attempts {
				if a.Task == "a" {
					args := []string{"cancel", "--run-id", "cancel", "--graph", "1", "--attempt", strconv.Itoa(a.ID), "--target"}
					var brief runResponse
					var output, diag bytes.Buffer
					if code := Run(t.Context(), []string{"status", "--brief", "--run-id", "cancel"}, &output, &diag); code != 0 {
						t.Fatalf("status: %s %.500s", &diag, output.String())
					}
					if err := json.Unmarshal(output.Bytes(), &brief); err != nil || brief.GraphID != 1 || brief.ActiveAttempts["a"] != a.ID {
						t.Fatalf("missing active attempt: %v %v", brief.ActiveAttempts, err)
					}
					output.Reset()
					if code := Run(t.Context(), []string{"runs", "recover", "--run-id", "cancel"}, &output, &diag); code != 0 {
						t.Fatalf("recovery inspection: %s %.500s", &diag, output.String())
					}
					var assessment storage.RecoveryAssessment
					if err := json.Unmarshal(output.Bytes(), &assessment); err != nil || !assessment.ActiveLock || assessment.CanRecoverToPause ||
						assessment.CanAbort || !slices.Contains(assessment.BlockingReasons, "active_lock") {
						t.Fatalf("missing active owner: %+v %v", assessment, err)
					}
					bad := f.call(1, append(args, "b")...)
					if bad.Error == nil || bad.Error.Code != "invalid_cancel" {
						t.Fatalf("wrong target: %+v", bad.Error)
					}
					f.call(0, append(args, "a")...)
					again := f.call(1, append(args, "a")...)
					if again.Error == nil || !slices.Contains([]string{"invalid_cancel", "cancel_already_requested"}, again.Error.Code) || strings.Contains(again.Error.Message, "cancel-") {
						t.Fatalf("duplicate cancellation: %+v", again.Error)
					}
					select {
					case end := <-done:
						if end.Results["b"].Version != 1 || end.Nodes["a"].State != "canceled" || len(end.Attempts) != 2 || len(f.probe.calls) != 2 {
							t.Fatal(end)
						}
						output.Reset()
						var final runResponse
						if code := Run(t.Context(), []string{"status", "--run-id", "cancel", "--brief"}, &output, &diag); code != 0 ||
							json.Unmarshal(output.Bytes(), &final) != nil || final.Interrupt != nil || len(final.ActiveAttempts) != 0 ||
							!strings.Contains(final.Next, "cannot resume") || !strings.Contains(final.Next, "csm status --run-id cancel --graph 1 --result NODE") {
							t.Fatalf("missing terminal cancellation guidance: %s %.800s", &diag, output.String())
						}
						if err := hostfs.Lock(file, hostfs.Exclusive|hostfs.Nonblock); err != nil {
							t.Fatal("surviving child", err)
						}
					case <-time.After(10 * time.Second):
						t.Fatal("cancel timed out")
					}
					return
				}
			}
		}
	}
	t.Fatal("missing grandchild")
}

func TestRecoveredNodePanic(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = func(string, int, executor.ExecuteRequest) error { panic("private adapter state") }
	a := f.call(1, "run", "--executor", "fake", "--task", "read")
	if len(f.probe.calls) != 1 || len(a.Attempts) != 1 || a.Attempts[0].Error != "executor_panic" || a.Attempts[0].Finished.IsZero() || len(a.Results) != 0 || a.Delivery != nil || a.Nodes["task"].State != "failed" {
		t.Fatal(a.Attempts)
	}
	if strings.Contains(string(readExecutorFile(t, filepath.Join(os.Getenv("CSM_STATE_DIR"), a.ID, "run.json"))), "private adapter state") {
		t.Fatal("panic value leaked")
	}
}

func TestBriefRunShowsPauseAndPreservesFullStatus(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	t.Setenv("CSM_PLUGINS_DIR", t.TempDir())
	useEmptyCLIConfig(t)
	call := func(code int, args ...string) map[string]json.RawMessage {
		t.Helper()
		var out, diag bytes.Buffer
		if got := Run(t.Context(), args, &out, &diag); got != code || diag.Len() > 0 {
			t.Fatalf("%v exited %d, want %d: %s %.700s", args, got, code, &diag, out.String())
		}
		data := map[string]json.RawMessage{}
		if err := json.Unmarshal(out.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		if bytes.Index(out.Bytes(), []byte(`"interrupt":`)) > 256 {
			t.Fatal("interrupt is buried in the response")
		}
		return data
	}
	run := call(10, "run", "--run-id", "short", "--executor", "fake", "--task", "private requirement", "--hold", "--brief")
	status := call(0, "status", "--run-id", "short")
	inspect := call(0, "runs", "inspect", "--run-id", "short", "--brief")
	for _, key := range []string{"run_id", "interrupt", "status", "active_lock", "limitations", "storage_schema_version", "executor_usage"} {
		if run[key] == nil || !bytes.Equal(run[key], status[key]) || !bytes.Equal(run[key], inspect[key]) {
			t.Fatalf("inconsistent %s: %s, %s, %s", key, run[key], status[key], inspect[key])
		}
	}
	if !bytes.Equal(run["graph_id"], status["revision"]) || !bytes.Contains(run["next"], []byte("--graph 1")) || run["ok"] != nil || string(run["executor_usage_scope"]) != `"run"` {
		t.Fatal("brief mode must identify the graph, next action and cumulative usage")
	}
	for _, key := range []string{"attempts", "plan", "bindings", "versions", "results", "usage_summary"} {
		if run[key] != nil || inspect[key] != nil || status[key] == nil {
			t.Errorf("misplaced detail: %s", key)
		}
	}
	if bytes.Contains(run["limitations"], []byte("Git-bound")) {
		t.Fatal("ordinary task without Git advertised a verifier report")
	}
	if string(run["simulated_executors"]) != `["fake"]` || string(run["node_states"]) != `{"completed":1}` {
		t.Fatal("missing simulation or progress summary")
	}
	var pause orchestration.PlanPause
	if err := json.Unmarshal(run["interrupt"], &pause); err != nil || pause.Kind != "graph_complete" || pause.ID == "" {
		t.Fatalf("pause: %+v %v", pause, err)
	}
	var hint string
	if err := json.Unmarshal(run["next"], &hint); err != nil {
		t.Fatal(err)
	}
	next, finish, ok := strings.Cut(hint, " or ")
	base := "csm resume --run-id short --interrupt-id " + pause.ID + " --brief --graph 1 --decision "
	if !ok || next != base+"next --plan-file FILE" || finish != base+"finish" {
		t.Fatalf("incomplete graph choices: %q", hint)
	}
	done := call(0, strings.Fields(finish)[1:]...)
	if string(done["status"]) != `"completed"` || string(done["interrupt"]) != "null" {
		t.Fatal("finish returned stale status")
	}
	if err := json.Unmarshal(done["next"], &hint); err != nil || hint != "csm status --run-id short --graph 1 --result task" {
		t.Fatalf("missing result command: %q, %v", hint, err)
	}
	result := call(0, strings.Fields(hint)[1:]...)
	if string(result["node_id"]) != `"task"` || len(result["text"]) == 0 {
		t.Fatalf("result command returned %s", result["node_id"])
	}
	assessment := call(0, "runs", "recover", "--run-id", "short")
	if string(assessment["blocking_reasons"]) != `["no_abandoned_work"]` || string(assessment["active_lock"]) != "false" ||
		string(assessment["checked_worktrees"]) != "0" || assessment["pre_resume_boundary"] != nil || assessment["trace_intact"] != nil {
		t.Fatalf("unexpected recovery report: %s", assessment)
	}
}

func TestResumeHintUsesCurrentRunAndQuotesRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dev's files")
	t.Setenv("CSM_PLUGINS_DIR", t.TempDir())
	useEmptyCLIConfig(t)
	var out, diag bytes.Buffer
	code := Run(t.Context(), []string{"run", "--run-id", "pending", "--state-dir", dir, "--plan", "external", "--task", "Plan a test", "--brief"}, &out, &diag)
	var response runResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil || code != 10 || response.Interrupt == nil {
		t.Fatalf("pause failed: %d %v %.240s %.100s", code, err, out.String(), diag.String())
	}
	if !strings.Contains(response.Next, "--state-dir '") || !strings.Contains(response.Next, `dev'\''s files'`) ||
		!strings.Contains(response.Next, "--interrupt-id "+response.Interrupt.ID+" ") || !strings.HasSuffix(response.Next, "--plan-file FILE") {
		t.Fatalf("invalid resume hint: %q", response.Next)
	}
}

func TestResultHintIdentifiesCustomTaskAndStateRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dev's files")
	t.Setenv("CSM_PLUGINS_DIR", t.TempDir())
	useEmptyCLIConfig(t)
	var out, diag bytes.Buffer
	code := Run(t.Context(), []string{"run", "--run-id", "custom", "--state-dir", dir, "--executor", "fake",
		"--task", "private task text", "--task-id", "answer", "--brief"}, &out, &diag)
	var response runResponse
	if err := json.Unmarshal(out.Bytes(), &response); err != nil || code != 0 {
		t.Fatalf("run failed: %d %v %.240s %.100s", code, err, out.String(), diag.String())
	}
	want := "csm status --run-id custom --state-dir '" + strings.ReplaceAll(dir, "'", "'\\''") + "' --graph 1 --result answer"
	if response.Next != want {
		t.Fatalf("result hint = %q, want %q", response.Next, want)
	}
}

func TestRunArgumentDiagnostics(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	for _, tc := range []struct {
		args       []string
		code, part string
	}{
		{[]string{"status", "typo"}, "invalid_arguments", "positional"},
		{[]string{"status"}, "invalid_arguments", "--run-id"},
		{[]string{"resume", "--run-id", "bad/path"}, "invalid_arguments", "run ID"},
		{[]string{"resume", "--run-id", "missing", "--interrupt-id", "stale", "--resume-build"}, "run_not_found", "runs list"},
		{[]string{"runs", "recover", "--run-id", "absent"}, "run_not_found", "--state-dir"},
		{[]string{"status", "--run-id", "unknown", "--brief", "--result", "task"}, "invalid_arguments", "--result"},
		{[]string{"run", "--dry-run", "--brief"}, "invalid_arguments", "--dry-run"},
	} {
		var out, diag bytes.Buffer
		got := Run(t.Context(), tc.args, &out, &diag)
		var failure struct {
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal(out.Bytes(), &failure); err != nil || got != 1 || failure.Error.Code != tc.code || !strings.Contains(failure.Error.Message, tc.part) || strings.Contains(failure.Error.Message, "<nil>") {
			t.Errorf("%v exited %d: %s %s", tc.args, got, &out, &diag)
		}
	}
}
