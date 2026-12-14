package storage

import (
	"testing"
	"time"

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
		{"plan-v1", PlanSchema},
		{"plan-v2", PlanSchemaV2},
		{"plan-reval", PlanSchemaRevalidate},
	} {
		lock, err := store.CreateRun(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		h := PlanHeader{RunID: tc.id, Schema: tc.schema, StartedAt: time.Now().UTC(), Status: workflow.StatusCompleted}
		if err := store.SavePlan(h, map[string]any{"run_id": tc.id, "status": "completed"}); err != nil {
			lock.Close()
			t.Fatal(err)
		}
		lock.Close()
		if !store.IsPlan(tc.id) {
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
	if len(runs.Runs) != 3 {
		t.Fatalf("expected 3 runs, got %d", len(runs.Runs))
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
