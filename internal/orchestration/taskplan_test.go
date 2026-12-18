package orchestration

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestEinoPublications(t *testing.T) {
	p := workflow.DefaultTaskPlan()
	p.Version, p.MaxParallel = 3, 2
	p.Tasks = []workflow.PlanTask{
		{ID: "a", Task: "first", Executor: "fake"},
		{ID: "b", Task: "second", Executor: "fake"},
		{ID: "fan", Task: "collect", Executor: "fake", Depends: []string{"a", "b"}},
	}
	dag, err := p.Compile(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []bool{false, true} {
		var starts, observed, fan atomic.Int32
		ready := make(chan struct{})
		err := RunTaskGraph(t.Context(), p, dag, func(ctx context.Context, id string, in Inputs) Publication {
			if id == "fan" {
				fan.Add(1)
				if len(in) != 2 || in["a"].Version != 2 || in["b"].Commit != "second" {
					t.Errorf("bad handoff %v", in)
				}
			} else {
				if starts.Add(1) == 2 {
					close(ready)
				}
				select {
				case <-ready:
				case <-time.After(3 * time.Second):
					t.Error("independent nodes did not overlap")
				}
				if failure && id == "a" {
					return Publication{State: "failed"}
				}
			}
			return Publication{State: "completed", Version: 2, Commit: dag.Tasks[id].Task}
		}, func(string) { observed.Add(1) })
		if err != nil || starts.Load() != 2 || observed.Load() != 3 || failure && fan.Load() != 0 || !failure && fan.Load() != 1 {
			t.Fatalf("%v: starts %d fan %d observed %d", err, starts.Load(), fan.Load(), observed.Load())
		}
	}
}

func TestRetiredGenerationCannotPublish(t *testing.T) {
	current := &TaskStatus{State: "completed"}
	r := &Run{Record: PlanState{Nodes: map[string]*TaskStatus{"a": current}, Results: map[string]TaskResult{"a": {Version: 2, Commit: "new"}}}}
	q := planScheduler{Run: r, ctx: t.Context(), generation: 2}
	if out := q.run(t.Context(), "a", 1, Inputs{}); out != (Publication{}) || r.Record.Results["a"].Version != 2 || r.Record.Nodes["a"] != current {
		t.Fatal("retired traversal published", out)
	}
}
