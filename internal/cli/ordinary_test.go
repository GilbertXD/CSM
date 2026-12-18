package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/storage"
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
					f.call(1, append(args, "b")...)
					f.call(0, append(args, "a")...)
					f.call(1, append(args, "a")...)
					select {
					case end := <-done:
						if end.Results["b"].Version != 1 || end.Nodes["a"].State != "canceled" || len(end.Attempts) != 2 || len(f.probe.calls) != 2 {
							t.Fatal(end)
						}
						if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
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
