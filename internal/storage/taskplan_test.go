package storage

import (
	"encoding/json"
	"errors"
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

func TestReadPlanOnlyRoutesHistoricalHeadersToFallback(t *testing.T) {
	for _, tc := range []struct {
		data   string
		legacy bool
	}{
		{`{"run_id":"demo","storage_schema_version":13,"graph_version":"csm-fixed"}`, true},
		{`null`, false}, {`[]`, false}, {`{`, false},
		{`{"run_id":"demo","storage_schema_version":18,"graph_version":"csm-static-v1","state_sha256":"damaged","plan_state":{}}`, false},
	} {
		_, err := decodePlanHeader([]byte(tc.data), "demo")
		if err == nil || errors.Is(err, ErrNotPlan) != tc.legacy {
			t.Errorf("%s: %v", tc.data, err)
		}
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

func TestListPlanRequiresValidLockAndState(t *testing.T) {
	store, err := New(t.TempDir(), StaticGraph)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun("check")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	header := PlanHeader{RunID: "check", Schema: StaticSchema, Status: workflow.StatusInterrupted}
	state := map[string]any{"interrupt": map[string]string{"kind": "plan_required"}}
	if err := store.SavePlan(header, state); err != nil {
		t.Fatal(err)
	}
	item, ok := store.listRun("check")
	if !ok || !item.Readable || !item.ActiveLock || item.PendingInterruptKind != "plan_required" {
		t.Fatal(item)
	}
	dir := filepath.Join(store.root, "check")
	file := filepath.Join(dir, metadataFile)
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var rec PlanHeader
	if err := json.Unmarshal(original, &rec); err != nil {
		t.Fatal(err)
	}
	rec.SHA = "tampered"
	altered, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(dir, metadataFile, altered); err != nil {
		t.Fatal(err)
	}
	if item, _ = store.listRun("check"); item.Readable || item.Error == "" {
		t.Fatal(item)
	}
	if err := writeAtomic(dir, metadataFile, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, lockFile)); err != nil {
		t.Fatal(err)
	}
	if item, _ = store.listRun("check"); item.Readable || item.Error == "" {
		t.Fatal(item)
	}
}
