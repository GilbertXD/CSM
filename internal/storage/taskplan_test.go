package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestPlanSchemaVersionsAndIsolation(t *testing.T) {
	store, err := New(t.TempDir(), PlanGraph)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id     string
		schema int
	}{
		{"static", StaticSchema}, {"historical-static", 17},
		{"plan-v1", PlanSchema},
		{"plan-v2", PlanSchemaV2},
		{"plan-reval", PlanSchemaRevalidate},
	} {
		lock, err := store.CreateRun(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		h := PlanHeader{RunID: tc.id, Schema: tc.schema, StartedAt: time.Now().UTC(), Status: workflow.StatusCompleted}
		err = store.SavePlan(h, map[string]any{"run_id": tc.id, "status": "completed"})
		if h.Schema != StaticSchema {
			if err == nil {
				t.Fatal("legacy write accepted")
			}
			h.State = json.RawMessage("{}")
			h.SHA = digest(h.State)
			h.Graph = PlanGraph
			if IsStaticSchema(h.Schema) {
				h.Graph = StaticGraph
			}
			b, _ := json.Marshal(h)
			err = writeAtomic(filepath.Join(store.root, h.RunID), metadataFile, b)
		}
		if err != nil {
			lock.Close()
			t.Fatal(err)
		}
		if h.Schema != StaticSchema && store.SavePlan(PlanHeader{RunID: h.RunID, Schema: StaticSchema}, struct{}{}) == nil {
			t.Fatal("overwrote historical run using new header")
		}
		lock.Close()
		if schema, err := store.RunPlanSchema(tc.id); err != nil || schema != tc.schema {
			t.Fatalf("%s (schema %d) not recognized as plan", tc.id, tc.schema)
		}
		got, err := store.ReadPlan(tc.id)
		if err != nil || got.Schema != tc.schema {
			t.Fatalf("%s: got schema %d, err %v", tc.id, got.Schema, err)
		}
	}
	runs, err := store.ListRuns(ListRunsOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs.Runs) != 5 {
		t.Fatalf("expected 5 runs, got %d", len(runs.Runs))
	}
	for _, r := range runs.Runs {
		if !r.Compatible || !r.Readable {
			t.Fatalf("expected compatible & readable run: %+v", r)
		}
	}
	if isSupportedPlanSchema(PlanSchemaRevalidate + 1) {
		t.Fatal("unsupported future plan schema must be rejected")
	}
}

func TestVersionedResultIsolation(t *testing.T) {
	s, _ := New(t.TempDir(), StaticGraph)
	lock, err := s.CreateRun("id")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	a, err := s.SaveResult("id", 1, "api", 1, executor.AgentOutput{Text: "one"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.SaveResult("id", 1, "api", 2, executor.AgentOutput{Structured: json.RawMessage(`{"n":2}`)})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.SaveResult("id", 2, "api", 1, executor.AgentOutput{Text: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := s.LoadResult("id", a); err != nil || out.Text != "one" {
		t.Fatal(err, out)
	}
	c.SHA = a.SHA
	if _, err = s.LoadResult("id", c); err == nil {
		t.Fatal("wrong graph")
	}
	dir, _ := s.RunDir("id")
	path := filepath.Join(dir, "results", b.SHA)
	if err = os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LoadResult("id", b); err == nil {
		t.Fatal("drift")
	}
}

func TestPlanFinishTimeSurvivesCleanup(t *testing.T) {
	store, err := New(t.TempDir(), StaticGraph)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun("finish")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	save := func(status workflow.Status) PlanHeader {
		t.Helper()
		header := PlanHeader{RunID: "finish", Schema: StaticSchema, Status: status}
		if err := store.SavePlan(header, map[string]any{"status": status}); err != nil {
			t.Fatal(err)
		}
		saved, err := store.ReadPlan(header.RunID)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	for _, st := range []workflow.Status{workflow.StatusRunning, workflow.StatusInterrupted, workflow.StatusPausedLimit} {
		if h := save(st); h.FinishedAt != nil {
			t.Fatalf("premature finish for %s", st)
		}
	}
	h := save(workflow.StatusCompleted)
	after := save(workflow.StatusCompleted)
	if h.FinishedAt == nil || !h.UpdatedAt.Equal(*h.FinishedAt) || after.FinishedAt == nil || !after.FinishedAt.Equal(*h.FinishedAt) {
		t.Fatal("cleanup changed the finish time")
	}
}
