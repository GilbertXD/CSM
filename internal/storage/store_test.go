package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/executor/teststub"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
)

const (
	testGraphVersion = "csm-m01.4-v1"
	testRunID        = "Run_1"
)

func TestCreateRunAndLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "new", "runs")
	store, err := New(root, testGraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateRun("../escape"); err == nil {
		t.Fatal("CreateRun accepted a traversal ID")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid ID changed state directory: %v", err)
	}
	lock, err := store.CreateRun(testRunID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })

	if _, err := store.CreateRun(testRunID); !errors.Is(err, ErrRunExists) {
		t.Fatalf("duplicate CreateRun error = %v", err)
	}
	if _, err := store.LockRun("missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LockRun for missing run error = %v", err)
	}
	if _, err := store.LockRun(testRunID); err == nil {
		t.Fatal("second LockRun acquired a held lock")
	} else {
		var locked *ErrRunLocked
		if !errors.As(err, &locked) || locked.RunID != testRunID {
			t.Fatalf("LockRun error = %v, want ErrRunLocked for %q", err, testRunID)
		}
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.LockRun(testRunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

// The child opens the lock independently of the parent, as a new CLI process
// would. With no child environment, this entry point belongs to the parent.
func TestRunLockAcrossProcesses(t *testing.T) {
	if root := os.Getenv("CSM_TEST_LOCK_ROOT"); root != "" {
		store, err := New(root, testGraphVersion)
		if err != nil {
			t.Fatal(err)
		}
		lock, err := store.LockRun(testRunID)
		if os.Getenv("CSM_TEST_LOCK_HELD") == "yes" {
			var locked *ErrRunLocked
			if !errors.As(err, &locked) {
				t.Fatalf("child LockRun error = %v, want ErrRunLocked", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}

	store, lock := createTestRun(t)
	child := func(held string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunLockAcrossProcesses$")
		cmd.Env = append(os.Environ(), "CSM_TEST_LOCK_ROOT="+store.root, "CSM_TEST_LOCK_HELD="+held)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child lock check with lock held = %s: %v\n%s", held, err, output)
		}
	}
	child("yes")
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	child("no")
}

func TestRunSnapshotLifecycle(t *testing.T) {
	store, lock := createTestRun(t)
	paused, trace := pausedRun()
	initial := paused
	initial.Status = workflow.StatusRunning
	initial.PendingInterrupt = nil
	initial.StateSnapshot.Status = workflow.StatusRunning
	if err := store.Commit(initial, workflow.ExecutionTrace{StartedAt: trace.StartedAt}); err != nil {
		t.Fatal(err)
	}
	status, err := store.LoadStatus(testRunID)
	if err != nil || status.Metadata.Status != workflow.StatusRunning || !status.ActiveLock || len(status.Trace.Events) != 0 {
		t.Fatalf("initial status = %+v, err = %v", status, err)
	}
	if _, err := store.ValidateForResume(testRunID, testGraphVersion); err == nil {
		t.Fatal("running snapshot was resumable")
	}
	before := runFiles(t, store)
	if err := store.Commit(paused, trace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("committing a pause without a checkpoint: %v", err)
	}
	if !reflect.DeepEqual(runFiles(t, store), before) {
		t.Fatal("missing checkpoint commit changed the running snapshot")
	}

	blobs := store.BlobStore()
	checkpoint := []byte{0, 1, 2, 255}
	if err := blobs.Set(t.Context(), testRunID, checkpoint); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(paused, trace); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.ValidateForResume(testRunID, testGraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.Metadata
	if got.StorageSchemaVersion != StorageSchemaVersion || got.GraphVersion != testGraphVersion ||
		got.RunID != testRunID || got.TraceEventCount != 3 || got.TraceLastSequence != 3 ||
		got.CheckpointSHA256 != digest(checkpoint) || got.Status != workflow.StatusInterrupted ||
		got.CompletedSteps != 1 || got.MockCursors != paused.MockCursors || got.UpdatedAt.IsZero() ||
		!reflect.DeepEqual(got.StateSnapshot, paused.StateSnapshot) || !reflect.DeepEqual(got.MockConfig, paused.MockConfig) ||
		!reflect.DeepEqual(got.PendingInterrupt, paused.PendingInterrupt) || !reflect.DeepEqual(loaded.Trace, trace) {
		t.Fatalf("loaded snapshot = %+v", loaded)
	}
	published := runFiles(t, store)
	if err := store.MarkRunning(testRunID); err != nil {
		t.Fatal(err)
	}
	status, err = store.LoadStatus(testRunID)
	if err != nil || status.Metadata.Status != workflow.StatusRunning || !status.ActiveLock ||
		status.Metadata.PendingInterrupt == nil || status.Metadata.UpdatedAt.Before(got.UpdatedAt) {
		t.Fatalf("running status = %+v, err = %v", status, err)
	}
	want := got
	want.Status = workflow.StatusRunning
	want.UpdatedAt = status.Metadata.UpdatedAt
	boundary := status.Metadata.PreResumeBoundary
	if !boundary.Active || boundary.PriorPauseStatus != got.Status || boundary.BoundaryStepSeq != got.NextStepSeq || boundary.BoundarySessionEnvSeq != got.NextSessionEnvSeq ||
		boundary.BoundaryVerifySeq != got.NextVerifySeq || boundary.PauseSHA256 == "" || !boundary.StartedAt.Equal(want.UpdatedAt) {
		t.Fatalf("invalid resume boundary: %+v", boundary)
	}
	want.PreResumeBoundary = boundary
	if !reflect.DeepEqual(status.Metadata, want) || !reflect.DeepEqual(status.Trace, trace) {
		t.Fatalf("MarkRunning unexpectedly changed snapshot metadata or trace: %+v", status)
	}
	afterMark := runFiles(t, store)
	if !bytes.Equal(published[traceFile], afterMark[traceFile]) || !bytes.Equal(published[checkpointFile], afterMark[checkpointFile]) {
		t.Fatal("MarkRunning changed published trace or checkpoint")
	}
	// The resumed graph can publish its next checkpoint before committing
	// the trace and metadata for the next pause.
	if err := blobs.Set(t.Context(), testRunID, []byte("next checkpoint")); err != nil {
		t.Fatal(err)
	}
	afterCheckpoint := runFiles(t, store)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	// A new store sees the same running metadata after the execution lock
	// disappears, as it would after the operating system releases it on exit.
	reopened, err := New(store.root, testGraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	status, err = reopened.LoadStatus(testRunID)
	if err != nil || status.ActiveLock || status.Metadata.Status != workflow.StatusRunning {
		t.Fatalf("abandoned running status = %+v, err = %v", status, err)
	}
	resumeLock, err := reopened.LockRun(testRunID)
	if err != nil {
		t.Fatal(err)
	}
	defer resumeLock.Close()
	if _, err := reopened.ValidateForResume(testRunID, testGraphVersion); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("crashed run resume error = %v", err)
	}
	if err := reopened.MarkRunning(testRunID); err == nil {
		t.Fatal("MarkRunning accepted an already-running snapshot")
	}
	if files := runFiles(t, reopened); !reflect.DeepEqual(files, afterCheckpoint) {
		t.Fatal("validation of abandoned run changed files")
	}
}

func TestBlobStore(t *testing.T) {
	store, _ := createTestRun(t)
	blobs := store.BlobStore()
	ctx := t.Context()
	for _, id := range []string{testRunID, "missing"} {
		if data, found, err := blobs.Get(ctx, id); data != nil || found || err != nil {
			t.Fatalf("absent checkpoint %s = %v, %t, %v", id, data, found, err)
		}
	}
	if err := blobs.Set(ctx, testRunID, nil); err == nil {
		t.Fatal("accepted empty checkpoint")
	}
	for _, original := range [][]byte{[]byte("first"), {0, 255, 3}} {
		if err := blobs.Set(ctx, testRunID, original); err != nil {
			t.Fatal(err)
		}
		if data, found, err := blobs.Get(ctx, testRunID); !bytes.Equal(data, original) || !found || err != nil {
			t.Fatalf("checkpoint = %v, %t, %v, want %v", data, found, err, original)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := blobs.Set(canceled, testRunID, []byte("new")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Set after cancellation = %v", err)
	}
	if _, _, err := blobs.Get(canceled, testRunID); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get after cancellation = %v", err)
	}
	if data, _, err := blobs.Get(ctx, testRunID); err != nil || !bytes.Equal(data, []byte{0, 255, 3}) {
		t.Fatalf("canceled write changed checkpoint: %v, %v", data, err)
	}
	for _, id := range []string{"../escape", "missing"} {
		if err := blobs.Set(ctx, id, []byte("new")); err == nil {
			t.Fatalf("Set accepted ID %q", id)
		}
	}
}

func TestSnapshotRejectsCorruption(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*testing.T, *Store)
		want string
	}{
		{"checkpoint bytes", replaceFile(checkpointFile, []byte("tampered")), "checkpoint.bin SHA-256"},
		{"empty checkpoint", replaceFile(checkpointFile, nil), "checkpoint.bin is empty"},
		{"missing checkpoint", removeFile(checkpointFile), "read checkpoint.bin"},
		{"trace bytes", replaceFile(traceFile, []byte("tampered")), "trace.jsonl SHA-256"},
		{"missing trace", removeFile(traceFile), "read trace.jsonl"},
		{"invalid metadata", replaceFile(metadataFile, []byte("{")), "parse run.json"},
		{"schema version", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion++ }), "storage schema version"},
		{"previous schema", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion = 11 }), "storage schema version 11 (expected 12 or 13)"},
		{"previous graph", changeMetadata(func(run *RunMetadata) { run.GraphVersion = "csm-m01.3-v1" }), "graph version"},
		{"P2 storage schema", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion = 1 }), "storage schema version 1 (expected 12 or 13)"},
		{"invalid auth selector", changeMetadata(func(run *RunMetadata) {
			run.RoleModes.Builder = workflow.RoleModeExecutor
			run.ExecutorSelection.Builder = "stub"
			run.BuilderConfig = json.RawMessage(`{}`)
			run.BuilderTransport = &executor.ProxyConfig{}
			run.BuilderAuth.EnvVar = "AUTH=synthetic-credential"
		}), "authentication environment variable"},
		{"graph version", changeMetadata(func(run *RunMetadata) { run.GraphVersion = "other" }), "graph version"},
		{"P3 storage schema", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion = 2 }), "storage schema version 2 (expected 12 or 13)"},
		{"P4 storage schema", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion = 3 }), "storage schema version 3 (expected 12 or 13)"},
		{"P5 storage schema", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion = 4 }), "storage schema version 4 (expected 12 or 13)"},
		{"P6.5 storage schema", changeMetadata(func(run *RunMetadata) { run.StorageSchemaVersion = 5 }), "storage schema version 5 (expected 12 or 13)"},
		{"P5 graph version", changeMetadata(func(run *RunMetadata) { run.GraphVersion = "csm-p5-v1" }), `graph version "csm-p5-v1" (expected "csm-m01.4-v1")`},
		{"P4 graph version", changeMetadata(func(run *RunMetadata) { run.GraphVersion = "csm-p4-v1" }), `graph version "csm-p4-v1" (expected "csm-m01.4-v1")`},
		{"P3 graph version", changeMetadata(func(run *RunMetadata) { run.GraphVersion = "csm-p3-v1" }), `graph version "csm-p3-v1" (expected "csm-m01.4-v1")`},
		{"P2 graph version", changeMetadata(func(run *RunMetadata) { run.GraphVersion = "csm-p2-v1" }), `graph version "csm-p2-v1" (expected "csm-m01.4-v1")`},
		{"run ID mismatch", changeMetadata(func(run *RunMetadata) { run.RunID = "other" }), "run ID"},
		{"missing checkpoint hash", changeMetadata(func(run *RunMetadata) { run.CheckpointSHA256 = "" }), "checkpoint SHA-256"},
		{"trace event count", changeMetadata(func(run *RunMetadata) { run.TraceEventCount++ }), "event count or last sequence"},
		{"trace last sequence", changeMetadata(func(run *RunMetadata) { run.TraceLastSequence-- }), "event count or last sequence"},
		{"completed steps", changeMetadata(func(run *RunMetadata) { run.CompletedSteps-- }), "completed step count"},
		{"missing interrupt", changeMetadata(func(run *RunMetadata) { run.PendingInterrupt = nil }), "pending interrupt ID"},
		{"wrong interrupt", changeMetadata(func(run *RunMetadata) { run.PendingInterrupt.InterruptID = "other" }), "last trace event"},
		{"error on pause", changeMetadata(func(run *RunMetadata) { run.Error = &workflow.ErrorInfo{Message: "failed"} }), "workflow error"},
		{"invalid trace JSON", changeTrace(func(data []byte) []byte { return append(data, []byte("{\n")...) }), "parse trace.jsonl"},
		{"blank trace line", changeTrace(func(data []byte) []byte { return append(data, '\n') }), "parse trace.jsonl"},
		{"noncontiguous sequence", changeTrace(func(data []byte) []byte {
			return bytes.Replace(data, []byte(`"sequence":2`), []byte(`"sequence":3`), 1)
		}), "line 2 has sequence 3"},
		{"wrong final event", changeTrace(func(data []byte) []byte {
			return bytes.Replace(data, []byte(`"type":"interrupted"`), []byte(`"type":"run_finished"`), 1)
		}), "last trace event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := createTestRun(t)
			savePaused(t, store)
			tc.edit(t, store)
			before := runFiles(t, store)
			if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("LoadStatus error = %v, want %q", err, tc.want)
			}
			if _, err := store.ValidateForResume(testRunID, testGraphVersion); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateForResume error = %v, want %q", err, tc.want)
			}
			if after := runFiles(t, store); !reflect.DeepEqual(before, after) {
				t.Error("failed validation mutated snapshot")
			}
		})
	}
}

func TestTraceSupportsLongEvents(t *testing.T) {
	store, _ := createTestRun(t)
	run, trace := pausedRun()
	trace.Events[0].Summary = strings.Repeat("feedback ", 10_000)
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("checkpoint")); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ValidateForResume(testRunID, testGraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(trace, snapshot.Trace) {
		t.Fatal("trace with a long event did not round-trip")
	}
}

func TestLegacyGraphRejectedEvenWhenRequested(t *testing.T) {
	for _, version := range []string{"csm-p2-v1", "csm-p3-v1", "csm-p4-v1", "csm-p7b-v1", "csm-p7c-v1", "csm-m01-v1", "csm-m01.2-v1"} {
		t.Run(version, func(t *testing.T) {
			store, _ := createTestRun(t)
			savePaused(t, store)
			changeMetadata(func(run *RunMetadata) { run.GraphVersion = version })(t, store)
			legacy, err := New(store.root, version)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := legacy.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), "legacy graph version") {
				t.Fatalf("LoadStatus accepted legacy graph %q: %v", version, err)
			}
			if _, err := legacy.ValidateForResume(testRunID, version); err == nil || !strings.Contains(err.Error(), "legacy graph version") {
				t.Fatalf("ValidateForResume accepted legacy graph %q: %v", version, err)
			}
		})
	}
}

func TestLegacyStorageSchemasRemainVisible(t *testing.T) {
	for index, graph := range []string{"csm-p2-v1", "csm-p3-v1", "csm-p4-v1", "csm-p5-v1", "csm-p5-v1", "csm-p7a-v1", "csm-p7b-v1", "csm-p7c-v1", "csm-m01-v1", "csm-m01.2-v1"} {
		version := index + 1
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			store, _ := createTestRun(t)
			savePaused(t, store)
			changeMetadata(func(run *RunMetadata) {
				run.StorageSchemaVersion = version
				run.GraphVersion = graph
			})(t, store)
			before := runFiles(t, store)
			list, err := store.ListRuns(ListRunsOptions{})
			if err != nil || len(list.Runs) != 1 {
				t.Fatalf("legacy run listing = %+v, %v", list, err)
			}
			item := list.Runs[0]
			want := fmt.Sprintf("incompatible storage schema version %d (expected 12 or 13)", version)
			if item.RunID != testRunID || item.Compatible || !item.Readable || item.StorageSchemaVersion != version ||
				item.GraphVersion != graph || !strings.Contains(item.Error, want) {
				t.Fatalf("legacy list entry = %+v", item)
			}
			if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("LoadStatus error = %v, want %q", err, want)
			}
			if _, err := store.ValidateForResume(testRunID, testGraphVersion); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("ValidateForResume error = %v, want %q", err, want)
			}
			if _, _, err := store.AssessRecovery(t.Context(), testRunID); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("AssessRecovery error = %v, want %q", err, want)
			}
			if _, err := store.RecoverToPause(testRunID, "test recovery", ""); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("RecoverToPause error = %v, want %q", err, want)
			}
			if _, err := store.RecoverAbort(testRunID, "test recovery", nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("RecoverAbort error = %v, want %q", err, want)
			}
			if after := runFiles(t, store); !reflect.DeepEqual(before, after) {
				t.Error("listing and rejected operations changed the legacy run")
			}
		})
	}
}

func TestCodeCheckpointPublicationPreservesWorkflowState(t *testing.T) {
	store, _ := createTestRun(t)
	initial, trace, manifest := newWorktreeSnapshot(t, store)
	if err := store.Commit(initial, trace); err != nil {
		t.Fatal(err)
	}
	paused, err := store.ValidateForResume(testRunID, testGraphVersion)
	if err != nil || paused.Metadata.StorageSchemaVersion != 13 || paused.CodeCheckpoints == nil ||
		paused.CodeCheckpoints.LastActiveCheckpoint() != nil {
		t.Fatalf("base code checkpoint snapshot = %+v, %v", paused, err)
	}
	if err := store.MarkRunning(testRunID); err != nil {
		t.Fatal(err)
	}
	running, err := store.LoadStatus(testRunID)
	if err != nil {
		t.Fatal(err)
	}
	before := runFiles(t, store)
	head := strings.Repeat("b", 40)
	manifest.ActiveHead = head
	manifest.Checkpoints = []workflow.CodeCheckpoint{{
		ID: "cp-001", Status: workflow.CodeCheckpointActive, Kind: workflow.CodeCheckpointPostBuild,
		ParentSHA: manifest.BaseCommit, CommitSHA: head, PlanVersion: 1, GitRef: workflow.CodeCheckpointRef(testRunID, "cp-001"),
	}}
	sum, err := store.CommitCodeCheckpoints(testRunID, manifest)
	if err != nil {
		t.Fatal(err)
	}
	mode, err := os.Stat(filepath.Join(store.root, testRunID, codeCheckpointsFile))
	if err != nil || mode.Mode().Perm() != 0o600 {
		t.Fatalf("code manifest permissions = %v, %v", mode, err)
	}
	if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), "checkpoints.json SHA-256") {
		t.Fatalf("status during partial publication error = %v", err)
	}
	if err := store.UpdateCodeCheckpointCommit(testRunID, sum, "cp-002", head); err == nil {
		t.Fatal("published a mismatched last checkpoint ID")
	}
	if err := store.UpdateCodeCheckpointCommit(testRunID, sum, "cp-001", head); err != nil {
		t.Fatal(err)
	}
	after, err := store.LoadStatus(testRunID)
	if err != nil {
		t.Fatal(err)
	}
	want := running.Metadata
	want.CodeCheckpointsSHA256, want.LastCodeCheckpointID, want.ExpectedWorktreeHEAD = sum, "cp-001", head
	want.UpdatedAt = after.Metadata.UpdatedAt
	if !reflect.DeepEqual(after.Metadata, want) || !reflect.DeepEqual(after.Trace, trace) ||
		!reflect.DeepEqual(after.CodeCheckpoints, &manifest) {
		t.Fatalf("checkpoint publication changed workflow state: %+v", after)
	}
	updated := runFiles(t, store)
	if !bytes.Equal(before[checkpointFile], updated[checkpointFile]) || !bytes.Equal(before[traceFile], updated[traceFile]) {
		t.Fatal("code checkpoint publication modified the workflow checkpoint or trace")
	}
	if err := store.Commit(initial, trace); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.ValidateForResume(testRunID, testGraphVersion)
	if err != nil || resumed.Metadata.LastCodeCheckpointID != "cp-001" ||
		resumed.Metadata.ExpectedWorktreeHEAD != head || resumed.Metadata.CodeCheckpointsSHA256 != sum {
		t.Fatalf("workflow commit lost the latest code checkpoint: %+v, %v", resumed, err)
	}
	if err := store.MarkRunning(testRunID); err != nil {
		t.Fatal(err)
	}
	manifest.ActiveHead = manifest.BaseCommit
	manifest.Checkpoints[0].Status = workflow.CodeCheckpointRolledBack
	manifest.Rollbacks = []workflow.CodeRollback{{
		TargetID: "base", FromHead: head, ToHead: manifest.BaseCommit,
		PlanVersion: 1, RolledBackIDs: []string{"cp-001"},
	}}
	sum, err = store.CommitCodeCheckpoints(testRunID, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateCodeCheckpointCommit(testRunID, sum, "", manifest.BaseCommit); err != nil {
		t.Fatal(err)
	}
	rolledBack, err := store.LoadStatus(testRunID)
	if err != nil || rolledBack.Metadata.LastCodeCheckpointID != "" ||
		rolledBack.Metadata.ExpectedWorktreeHEAD != manifest.BaseCommit ||
		!reflect.DeepEqual(rolledBack.CodeCheckpoints, &manifest) || !reflect.DeepEqual(rolledBack.Trace, trace) {
		t.Fatalf("rolling back code lost code or workflow history: %+v, %v", rolledBack, err)
	}
}

func TestCodeCheckpointSnapshotRejectsCorruption(t *testing.T) {
	badJSON := []byte("{")
	for _, tc := range []struct {
		name string
		edit func(*testing.T, *Store)
		want string
	}{
		{"missing manifest", removeFile(codeCheckpointsFile), "read checkpoints.json"},
		{"digest mismatch", replaceFile(codeCheckpointsFile, badJSON), "checkpoints.json SHA-256 mismatch"},
		{"unreadable manifest", func(t *testing.T, store *Store) {
			replaceFile(codeCheckpointsFile, badJSON)(t, store)
			changeMetadata(func(run *RunMetadata) { run.CodeCheckpointsSHA256 = digest(badJSON) })(t, store)
		}, "parse checkpoints.json"},
		{"active head drift", changeMetadata(func(run *RunMetadata) {
			run.ExpectedWorktreeHEAD = strings.Repeat("b", 40)
		}), "active head disagrees"},
		{"last checkpoint drift", changeMetadata(func(run *RunMetadata) {
			run.LastCodeCheckpointID = "cp-001"
		}), "active checkpoint disagrees"},
		{"base mismatch", func(t *testing.T, store *Store) {
			head := strings.Repeat("b", 40)
			sum, err := store.CommitCodeCheckpoints(testRunID, workflow.CodeCheckpointManifest{
				RunID: testRunID, BaseCommit: head, ActiveHead: head,
			})
			if err != nil {
				t.Fatal(err)
			}
			changeMetadata(func(run *RunMetadata) { run.CodeCheckpointsSHA256 = sum })(t, store)
		}, "base commit disagrees"},
		{"workspace digest tampering", changeMetadata(func(run *RunMetadata) {
			run.WorkspaceSpec.BaseBranch = "other"
		}), "builder snapshot SHA-256 mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := createTestRun(t)
			run, trace, _ := newWorktreeSnapshot(t, store)
			if err := store.Commit(run, trace); err != nil {
				t.Fatal(err)
			}
			tc.edit(t, store)
			before := runFiles(t, store)
			for _, check := range []func() error{
				func() error { _, err := store.LoadStatus(testRunID); return err },
				func() error { _, err := store.ValidateForResume(testRunID, testGraphVersion); return err },
				func() error { return store.MarkRunning(testRunID) },
			} {
				if err := check(); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("worktree snapshot check = %v, want %q", err, tc.want)
				}
			}
			if !reflect.DeepEqual(runFiles(t, store), before) {
				t.Fatal("failed worktree snapshot validation changed durable state")
			}
		})
	}
}

func newWorktreeSnapshot(t *testing.T, store *Store) (RunMetadata, workflow.ExecutionTrace, workflow.CodeCheckpointManifest) {
	t.Helper()
	runDir, err := filepath.EvalSymlinks(filepath.Join(store.root, testRunID))
	if err != nil {
		t.Fatal(err)
	}
	run, trace := pausedRun()
	run.RoleModes.Builder = workflow.RoleModeExecutor
	run.ExecutorSelection.Builder = "stub"
	run.BuilderConfig = json.RawMessage(`{}`)
	run.Workspace = filepath.Join(runDir, "worktree")
	base := strings.Repeat("a", 40)
	run.WorkspaceSpec = workflow.WorkspaceSnapshot{
		Mode: workflow.WorkspaceModeWorktree, RepoRoot: store.root, BaseBranch: "main", BaseCommit: base,
		WorktreePath: run.Workspace, WorktreeGitDir: filepath.Join(store.root, ".git", "worktrees", "worktree"),
		Branch: "csm/" + testRunID,
	}
	manifest := workflow.CodeCheckpointManifest{RunID: testRunID, BaseCommit: base, ActiveHead: base}
	run.CodeCheckpointsSHA256, err = store.CommitCodeCheckpoints(testRunID, manifest)
	if err != nil {
		t.Fatal(err)
	}
	run.ExpectedWorktreeHEAD = base
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("checkpoint")); err != nil {
		t.Fatal(err)
	}
	return run, trace, manifest
}

func TestMarkWorktreeCleanedTerminalAllowlist(t *testing.T) {
	for _, tc := range []struct {
		status  workflow.Status
		wantErr string
	}{
		{workflow.StatusRunning, "terminal run status"},
		{workflow.StatusInterrupted, "terminal run status"},
		{workflow.StatusPausedLimit, "terminal run status"},
		{workflow.StatusPending, "unsupported persisted run status"},
		{workflow.Status("unknown"), "unsupported persisted run status"},
	} {
		t.Run("reject_"+string(tc.status), func(t *testing.T) {
			store, _ := createTestRun(t)
			run, trace, _ := newWorktreeSnapshot(t, store)
			run.Status = tc.status
			if tc.status == workflow.StatusPausedLimit {
				run.StateSnapshot.Status = tc.status
				run.PendingInterrupt.Kind = workflow.InterruptBuilderPausedLimit
				run.PendingInterrupt.PausedLimit = &workflow.PausedLimitInfo{WorktreeRolledBack: true}
				trace.Events[len(trace.Events)-1].Status = tc.status
			} else if tc.status != workflow.StatusInterrupted {
				run.PendingInterrupt = nil
			}
			if err := store.Commit(run, trace); err != nil {
				t.Fatal(err)
			}
			before := runFiles(t, store)
			if err := store.MarkWorktreeCleaned(testRunID); err == nil {
				t.Fatalf("MarkWorktreeCleaned accepted non-terminal status %q", tc.status)
			}
			if !reflect.DeepEqual(runFiles(t, store), before) {
				t.Fatalf("rejected MarkWorktreeCleaned modified run files for %q", tc.status)
			}
			changeMetadata(func(meta *RunMetadata) { meta.WorktreeCleanedAt = time.Now().UTC() })(t, store)
			if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadStatus accepted WorktreeCleanedAt on non-terminal status %q: %v (want %q)", tc.status, err, tc.wantErr)
			}
		})
	}
	for _, status := range []workflow.Status{
		workflow.StatusCompleted, workflow.StatusAborted, workflow.StatusFailed,
		workflow.StatusTimedOut, workflow.StatusCanceled, workflow.StatusMaxStepsExceeded,
		workflow.StatusEnvRetryBudgetExhausted, workflow.StatusProtocolRetryBudgetExhausted,
		workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted,
	} {
		t.Run("allow_"+string(status), func(t *testing.T) {
			store, _ := createTestRun(t)
			run, trace, _ := newWorktreeSnapshot(t, store)
			run.Status = status
			run.PendingInterrupt = nil
			if err := store.Commit(run, trace); err != nil {
				t.Fatal(err)
			}
			if err := store.MarkWorktreeCleaned(testRunID); err != nil {
				t.Fatalf("MarkWorktreeCleaned rejected terminal status %q: %v", status, err)
			}
			loaded, err := store.LoadStatus(testRunID)
			if err != nil || loaded.Metadata.WorktreeCleanedAt.IsZero() {
				t.Fatalf("LoadStatus after cleanup for %q = %+v, %v", status, loaded, err)
			}
		})
	}
}

func TestTerminalRunSnapshots(t *testing.T) {
	for _, status := range []workflow.Status{
		workflow.StatusCompleted, workflow.StatusAborted, workflow.StatusFailed,
		workflow.StatusTimedOut, workflow.StatusCanceled, workflow.StatusMaxStepsExceeded,
		workflow.StatusEnvRetryBudgetExhausted, workflow.StatusProtocolRetryBudgetExhausted,
		workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted,
	} {
		t.Run(string(status), func(t *testing.T) {
			store, _ := createTestRun(t)
			run, trace := pausedRun()
			run.Status = status
			run.StateSnapshot.Status = status
			run.PendingInterrupt = nil
			trace.FinishedAt = trace.StartedAt.Add(time.Second)
			trace.DurationMs = 1000
			trace.Events[2] = workflow.TraceEvent{
				Sequence: 3, Type: workflow.TraceRunFinished, Timestamp: trace.FinishedAt, Status: status, DurationMs: 1000,
			}
			if err := store.Commit(run, trace); err != nil {
				t.Fatal(err)
			}
			snapshot, err := store.LoadStatus(testRunID)
			if err != nil || snapshot.Metadata.Status != status || !reflect.DeepEqual(snapshot.Trace, trace) {
				t.Fatalf("terminal status = %+v, err = %v", snapshot, err)
			}
			if _, err := store.ValidateForResume(testRunID, testGraphVersion); err == nil || !strings.Contains(err.Error(), string(status)) {
				t.Fatalf("terminal resume error = %v", err)
			}
		})
	}
}

func TestContainmentAndNoSymlinkReads(t *testing.T) {
	store, _ := createTestRun(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(store.root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../escape", `parent\child`, "alias"} {
		if _, err := store.LoadStatus(id); err == nil {
			t.Errorf("LoadStatus accepted %q", id)
		}
		if _, err := store.ValidateForResume(id, testGraphVersion); err == nil {
			t.Errorf("ValidateForResume accepted %q", id)
		}
		if _, err := store.LockRun(id); err == nil {
			t.Errorf("LockRun accepted %q", id)
		}
	}
	if _, err := store.CreateRun("alias"); !errors.Is(err, ErrRunExists) {
		t.Fatalf("CreateRun with an existing symlink error = %v", err)
	}
	foreign := filepath.Join(outside, checkpointFile)
	if err := os.WriteFile(foreign, []byte("foreign checkpoint"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, filepath.Join(store.root, testRunID, checkpointFile)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.BlobStore().Get(t.Context(), testRunID); err == nil {
		t.Fatal("BlobStore.Get followed a checkpoint symlink")
	}
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("local checkpoint")); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(foreign); err != nil || string(data) != "foreign checkpoint" {
		t.Fatalf("atomic local write modified foreign checkpoint: %q, %v", data, err)
	}
}

func createTestRun(t *testing.T) (*Store, *RunLock) {
	t.Helper()
	store, err := New(t.TempDir(), testGraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun(testRunID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	return store, lock
}

func pausedRun() (RunMetadata, workflow.ExecutionTrace) {
	const interruptID = "interrupt-1"
	started := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	run := RunMetadata{
		RunID: testRunID, TaskID: "task-1", Requirement: "implement storage", Status: workflow.StatusInterrupted,
		Limits: workflow.DefaultRunLimits(), RoleModes: workflow.RoleModes{Planner: workflow.RoleModeExternal}.WithDefaults(),
		ExecutorMode: "hybrid", Simulated: true, Disclaimer: workflow.SimulatedRunDisclaimer,
		MockConfig:  mockagent.Config{Verifier: mockagent.AgentConfig{Calls: []mockagent.CallConfig{{Outcome: "fail"}}}},
		MockCursors: mockagent.Cursors{Builder: 1},
		PendingInterrupt: &workflow.PendingInterrupt{
			InterruptID: interruptID, Kind: workflow.InterruptPlanRequired, Node: "planner", PlanVersion: 2,
			AllowedActions: []string{"plan", "abort"},
			PlannerInput:   &workflow.PlannerInput{PlanVersion: 2, PreviousPlan: &workflow.Plan{Version: 1}},
		},
		StateSnapshot: workflow.State{
			TaskID: "task-1", Requirement: "implement storage", Status: workflow.StatusInterrupted,
			Quotas: workflow.Quotas{ReplanCount: 1},
		},
	}
	trace := workflow.ExecutionTrace{
		StartedAt: started, NodeSequence: []string{"builder"}, StepsExecuted: 1, CompletedSteps: 1,
		Events: []workflow.TraceEvent{
			{Sequence: 1, Timestamp: started, Type: workflow.TraceNodeStarted, Node: "builder"},
			{Sequence: 2, Timestamp: started.Add(time.Millisecond), Type: workflow.TraceNodeFinished, Node: "builder"},
			{Sequence: 3, Timestamp: started.Add(2 * time.Millisecond), Type: workflow.TraceInterrupted, InterruptID: interruptID},
		},
	}
	return run, trace
}

func savePaused(t *testing.T, store *Store) {
	t.Helper()
	run, trace := pausedRun()
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("checkpoint")); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
}

func runFiles(t *testing.T, store *Store) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	for _, name := range []string{checkpointFile, codeCheckpointsFile, traceFile, metadataFile, lockFile} {
		data, err := os.ReadFile(filepath.Join(store.root, testRunID, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		files[name] = data
	}
	return files
}

func replaceFile(name string, data []byte) func(*testing.T, *Store) {
	return func(t *testing.T, store *Store) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(store.root, testRunID, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func removeFile(name string) func(*testing.T, *Store) {
	return func(t *testing.T, store *Store) {
		t.Helper()
		if err := os.Remove(filepath.Join(store.root, testRunID, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func changeMetadata(edit func(*RunMetadata)) func(*testing.T, *Store) {
	return func(t *testing.T, store *Store) {
		t.Helper()
		var run RunMetadata
		if err := json.Unmarshal(runFiles(t, store)[metadataFile], &run); err != nil {
			t.Fatal(err)
		}
		edit(&run)
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		replaceFile(metadataFile, data)(t, store)
	}
}

func changeTrace(edit func([]byte) []byte) func(*testing.T, *Store) {
	return func(t *testing.T, store *Store) {
		t.Helper()
		data := edit(runFiles(t, store)[traceFile])
		replaceFile(traceFile, data)(t, store)
		changeMetadata(func(run *RunMetadata) { run.TraceSHA256 = digest(data) })(t, store)
	}
}

func TestAllocateStepPersistsIntentAndCursor(t *testing.T) {
	store, _ := createTestRun(t)
	run := RunMetadata{
		RunID: testRunID, Status: workflow.StatusRunning,
		RoleModes:         workflow.RoleModes{Builder: workflow.RoleModeExecutor}.WithDefaults(),
		ExecutorSelection: workflow.ExecutorSelection{Builder: "fake"}, Workspace: t.TempDir(),
		BuilderPolicy: workflow.BuilderPolicy{IdleTimeoutMs: 100, ApprovalMode: "never"}, BuilderConfig: json.RawMessage(`{"scenario":"happy_path"}`),
	}
	trace := workflow.ExecutionTrace{StartedAt: time.Now()}
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
	first, err := store.AllocateStep(testRunID, "fake", workflow.ExecutionModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	firstIntent := readStepIntent(t, first, run, workflow.ExecutionModeBuild, workflow.SessionActionNew)
	second, err := store.AllocateStepForSession(testRunID, "fake", workflow.ExecutionModeReviewRework, workflow.SessionActionContinue, first.SessionEnvID)
	if err != nil {
		t.Fatal(err)
	}
	readStepIntent(t, second, run, workflow.ExecutionModeReviewRework, workflow.SessionActionContinue)
	if first.StepSeq != 1 || second.StepSeq != 2 || first.StepID != "step-001-fake" || second.StepID != "step-002-fake" ||
		filepath.Dir(first.StepArtifactDir) != filepath.Join(store.root, testRunID, "artifacts") ||
		first.StepArtifactDir == second.StepArtifactDir || first.SessionDataDir != second.SessionDataDir ||
		first.InstanceConfigDir != second.InstanceConfigDir || first.InstanceConfigDir == first.SessionDataDir {
		t.Fatalf("unexpected allocations: %+v %+v", first, second)
	}
	if got, err := os.ReadFile(filepath.Join(first.StepArtifactDir, "intent.json")); err != nil || !bytes.Equal(got, firstIntent) {
		t.Fatalf("first step changed after a second allocation: %v", err)
	}
	before, err := store.LoadStatus(testRunID)
	if err != nil || before.Metadata.NextStepSeq != 3 || before.Metadata.LastStepID != second.StepID || !before.ActiveLock {
		t.Fatalf("reservation was not published: %+v, %v", before, err)
	}

	collision := filepath.Join(filepath.Dir(second.StepArtifactDir), "step-003-fake")
	if err := os.Mkdir(collision, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(collision, "intent.json")
	if err := os.WriteFile(sentinel, []byte("prior attempt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AllocateStep(testRunID, "fake", workflow.ExecutionModeReplan); !errors.Is(err, os.ErrExist) {
		t.Fatalf("allocation reused an existing directory: %v", err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "prior attempt" {
		t.Fatalf("conflicting step was overwritten: %q, %v", got, err)
	}
	for _, name := range []string{"../escape", "other"} {
		if _, err := store.AllocateStep(testRunID, name, workflow.ExecutionModeBuild); err == nil {
			t.Fatalf("allocated a step for invalid executor %q", name)
		}
	}

	run.Status = workflow.StatusCompleted
	run.StateSnapshot.BuilderSession = &workflow.SessionRef{Executor: "fake", SessionID: "session-1", EnvID: first.SessionEnvID, Action: workflow.SessionActionContinue}
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
	after, err := store.LoadStatus(testRunID)
	if err != nil || after.Metadata.NextStepSeq != 3 || after.Metadata.LastStepID != second.StepID ||
		!reflect.DeepEqual(after.Metadata.BuilderSession, run.StateSnapshot.BuilderSession) ||
		after.Metadata.ExecutorSelection != run.ExecutorSelection || after.Metadata.Workspace != run.Workspace ||
		after.Metadata.BuilderPolicy != run.BuilderPolicy || !bytes.Equal(bytes.TrimSpace(after.Metadata.BuilderConfig), bytes.TrimSpace(before.Metadata.BuilderConfig)) {
		t.Fatalf("commit lost executor metadata: %+v, %v", after, err)
	}
	runDir := filepath.Join(store.root, testRunID)
	for _, file := range []string{metadataFile, traceFile, lockFile} {
		assertMode(t, filepath.Join(runDir, file), 0o600)
	}
	assertMode(t, runDir, 0o700)
}

func readStepIntent(t *testing.T, step StepAllocation, run RunMetadata, mode workflow.ExecutionMode, action workflow.SessionAction) []byte {
	t.Helper()
	for _, path := range []string{step.InstanceConfigDir, step.SessionDataDir, step.StepArtifactDir, filepath.Join(step.StepArtifactDir, "tmp")} {
		assertMode(t, path, 0o700)
	}
	path := filepath.Join(step.StepArtifactDir, "intent.json")
	assertMode(t, path, 0o600)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var intent stepIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 9 || intent.SessionEnvID != step.SessionEnvID || intent.RunID != run.RunID || intent.StepID != step.StepID || intent.StepSeq != step.StepSeq ||
		intent.Executor != run.ExecutorSelection.Builder || intent.Workspace != run.Workspace ||
		intent.ExecutionMode != mode || intent.SessionAction != action || intent.CreatedAt.IsZero() {
		t.Fatalf("wrong intent: %s", data)
	}
	return data
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s permissions = %o, want %o", path, info.Mode().Perm(), want)
	}
}

func TestRecordAndSummarizeRunUsage(t *testing.T) {
	store, _ := createTestRun(t)
	meta := RunMetadata{
		RunID: testRunID, Status: workflow.StatusRunning, Workspace: t.TempDir(),
		RoleModes:         workflow.RoleModes{Builder: workflow.RoleModeExecutor}.WithDefaults(),
		ExecutorSelection: workflow.ExecutorSelection{Builder: "fake"}, BuilderConfig: json.RawMessage(`{}`),
	}
	if err := store.Commit(meta, workflow.ExecutionTrace{StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	summary := func() workflow.RunTokenUsageSummary { return store.SummarizeRunUsage(testRunID, meta) }
	if got := summary(); got.LastStep != nil || got.Steps == nil || got.RunTotal.Completeness != "none" {
		t.Fatalf("run without allocations: %+v", got)
	}
	allocate := func(mode workflow.ExecutionMode) StepAllocation {
		t.Helper()
		step, err := store.AllocateStep(testRunID, "fake", mode)
		if err != nil {
			t.Fatal(err)
		}
		return step
	}
	first := allocate(workflow.ExecutionModeBuild)
	if got := summary(); got.LastStep == nil || got.LastStep.Known || got.RunTotal.Completeness != "unknown" {
		t.Fatalf("run without usage observations: %+v", got)
	}
	usage := workflow.TokenUsage{
		InputTokens: 20, CachedInputTokens: 5, OutputTokens: 8, ReasoningOutputTokens: 4, TotalTokens: 28, Known: true,
	}
	for range 2 {
		if err := store.RecordStepUsage(testRunID, first.StepID, "fake", workflow.ExecutionModeBuild, true, usage); err != nil {
			t.Fatal(err)
		}
	}
	assertMode(t, filepath.Join(first.StepArtifactDir, "usage.json"), 0o600)
	if got := summary(); got.RunTotal.Completeness != "complete" || got.RunTotal.KnownSteps != 1 || got.RunTotal.TotalTokens != 28 {
		t.Fatalf("recorded and retried same step: %+v", got)
	}

	copyDir := filepath.Join(filepath.Dir(first.StepArtifactDir), "step-000-copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"intent.json", "usage.json"} {
		data, err := os.ReadFile(filepath.Join(first.StepArtifactDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if name == "usage.json" {
			data = bytes.Replace(data, []byte(`"total_tokens":28`), []byte(`"total_tokens":999`), 1)
		}
		if err := os.WriteFile(filepath.Join(copyDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	second := allocate(workflow.ExecutionModeVerifyRework)
	third := allocate(workflow.ExecutionModeReviewRework)
	meta.StateSnapshot.BuildResult = &workflow.BuilderOutput{Observed: &workflow.ObservedSummary{
		StepID: second.StepID,
		Usage:  workflow.TokenUsage{InputTokens: 7, CachedInputTokens: 2, OutputTokens: 5, TotalTokens: 12},
	}}
	if err := store.RecordStepUsage(testRunID, third.StepID, "fake", workflow.ExecutionModeReviewRework, false, workflow.TokenUsage{}); err != nil {
		t.Fatal(err)
	}

	got := summary()
	want := workflow.TokenUsageBreakdown{
		InputTokens: 27, CachedInputTokens: 7, UncachedInputTokens: 20, UncachedInputKnown: true,
		OutputTokens: 13, ReasoningOutputTokens: 4, TotalTokens: 40,
	}
	if got.RunTotal.TokenUsageBreakdown != want || got.RunTotal.Scope != "executor_only" ||
		!got.RunTotal.ExcludesExternalRoles || !strings.Contains(got.RunTotal.Note, "agy") ||
		got.RunTotal.Completeness != "partial" || got.RunTotal.KnownSteps != 2 || got.RunTotal.UnknownSteps != 1 ||
		got.RunTotal.TotalSteps != 3 || len(got.Steps) != 3 || got.LastStep == nil || got.LastStep.StepID != third.StepID {
		t.Fatalf("run usage from unique steps: %+v", got)
	}
	if got.Steps[0].StepID != first.StepID || !got.Steps[0].OK || got.Steps[0].Usage.TotalTokens != 28 ||
		got.Steps[1].StepID != second.StepID || !got.Steps[1].Known || !got.Steps[1].OK || got.Steps[1].Usage.UncachedInputTokens != 5 ||
		got.Steps[2].Known || got.Steps[2].OK || got.Steps[2].Usage.UncachedInputKnown {
		t.Fatalf("per-step usage and fallback: %+v", got.Steps)
	}

	if err := os.Remove(filepath.Join(third.StepArtifactDir, "usage.json")); err != nil {
		t.Fatal(err)
	}
	meta.Error = &workflow.ErrorInfo{Diagnostics: &workflow.FailureDiagnostics{
		StepID: third.StepID, Usage: workflow.TokenUsage{InputTokens: 4, CachedInputTokens: 5, OutputTokens: 1, TotalTokens: 5},
	}}
	got = summary()
	if !got.LastStep.Known || got.LastStep.OK || got.LastStep.Usage.UncachedInputKnown || got.LastStep.Usage.UncachedInputTokens != 0 ||
		got.RunTotal.Completeness != "complete" || got.RunTotal.KnownSteps != 3 || got.RunTotal.UncachedInputKnown ||
		got.RunTotal.TotalTokens != 45 {
		t.Fatalf("legacy failed step with inconsistent cached usage: %+v", got)
	}
	if err := store.RecordStepUsage(testRunID, "../"+first.StepID, "fake", workflow.ExecutionModeBuild, true, usage); err == nil {
		t.Fatal("usage writer accepted an unsafe step ID")
	}
	if err := store.RecordStepUsage(testRunID, first.StepID, "fake", workflow.ExecutionModeReplan, true, usage); err == nil {
		t.Fatal("usage writer accepted an execution mode that disagrees with the allocation")
	}
}

func TestListRunsMissingStateDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	store, err := New(root, testGraphVersion)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.ListRuns(ListRunsOptions{})
	if err != nil || got.StateDir != root || got.Total != 0 || got.Runs == nil || len(got.Runs) != 0 {
		t.Fatalf("list missing state root: %+v, %v", got, err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listing changed the missing root: %v", err)
	}
}

func TestInstanceRunSnapshotAndActiveLock(t *testing.T) {
	store, lock := createTestRun(t)
	instanceName := strings.Repeat("i", 80)
	for _, name := range []string{"", "../escape", ".system"} {
		if _, err := store.PrepareInstanceSnapshotDir(testRunID, name); err == nil {
			t.Fatalf("prepared an unsafe instance directory for %q", name)
		}
	}
	configDir, err := store.PrepareInstanceSnapshotDir(testRunID, instanceName)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(store.root, testRunID, "executors", instanceName, "config")
	if configDir != want {
		t.Fatalf("config directory = %q, want %q", configDir, want)
	}
	for _, dir := range []string{configDir, filepath.Dir(configDir), filepath.Dir(filepath.Dir(configDir))} {
		assertMode(t, dir, 0o700)
	}

	skillsDir := filepath.Join(configDir, "skills")
	relativeSkill := "fixture/SKILL.md"
	file := filepath.Join(skillsDir, relativeSkill)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	skill := []byte("---\nname: fixture\ndescription: A fixture skill.\n---\n\nRun the fixture.\n")
	if err := os.WriteFile(file, skill, 0o600); err != nil {
		t.Fatal(err)
	}
	run, trace := pausedRun()
	run.RoleModes.Builder = workflow.RoleModeExecutor
	run.Workspace = t.TempDir()
	executorName := strings.Repeat("x", 80)
	run.ExecutorSelection = workflow.ExecutorSelection{Builder: executorName, BuilderInstance: instanceName}
	run.BuilderPolicy = workflow.BuilderPolicy{Model: "offline", SandboxMode: "workspace-write"}
	run.BuilderConfig = json.RawMessage(`{"setting":"original"}`)
	run.BuilderCLIVersion = workflow.CLIVersionSnapshot{
		BinaryPath: filepath.Join(t.TempDir(), "executor"), BinarySHA256: strings.Repeat("a", 64),
		Raw: "executor 1.1.0", Normalized: "1.1.0", Status: registry.CompatibilityUnknown,
		VerifiedVersions: []string{"1.0.0"}, UnverifiedAllowed: true,
	}
	run.BuilderPlugin = workflow.PluginSnapshot{
		Name: executorName, PluginVersion: "1.0.0", ProtocolVersion: "cepp/v2", BinaryPath: filepath.Join(t.TempDir(), "plugin"),
		ManifestSHA256: strings.Repeat("c", 64), BinarySHA256: strings.Repeat("d", 64),
	}
	run.BuilderAuth = workflow.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "STORE_TEST_AUTH"}
	manifest, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"instance":       instanceName,
		"files":          map[string]any{"skills/" + relativeSkill: map[string]any{"sha256": digest(skill), "layers": []string{"instance"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "assembly.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	run.BuilderResources = workflow.ResourceSnapshot{
		AssemblyDigest: digest(manifest), SkillsDir: skillsDir, SkillDigests: map[string]string{relativeSkill: digest(skill)},
	}
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("checkpoint")); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ValidateForResume(testRunID, testGraphVersion)
	if err != nil || snapshot.Metadata.ExecutorSelection != run.ExecutorSelection ||
		snapshot.Metadata.BuilderAuth != run.BuilderAuth || snapshot.Metadata.BuilderSnapshotSHA256 == "" ||
		!reflect.DeepEqual(snapshot.Metadata.BuilderCLIVersion, run.BuilderCLIVersion) ||
		snapshot.Metadata.BuilderPlugin != run.BuilderPlugin ||
		!reflect.DeepEqual(snapshot.Metadata.BuilderResources, run.BuilderResources) {
		t.Fatalf("snapshot did not round-trip: %+v, %v", snapshot.Metadata, err)
	}
	if id, ok := store.HasActiveLockedRunForInstance(instanceName); !ok || id != testRunID {
		t.Fatalf("locked instance lookup = %q, %t", id, ok)
	}
	if _, ok := store.HasActiveLockedRunForInstance(executorName); ok {
		t.Fatal("executor type matched an instance lock")
	}
	if id, ok, err := store.HasActiveLockedRunForExecutor(executorName); err != nil || !ok || id != testRunID {
		t.Fatalf("locked executor lookup = %q, %t, %v", id, ok, err)
	}
	list, err := store.ListRuns(ListRunsOptions{})
	if err != nil || list.Total != 1 || !list.Runs[0].ActiveLock || !list.Runs[0].Readable ||
		list.Runs[0].BuilderExecutor != executorName || list.Runs[0].BuilderInstance != instanceName {
		t.Fatalf("instance selection missing from listing: %+v, %v", list, err)
	}

	before := runFiles(t, store)
	modified := run
	modified.BuilderConfig = json.RawMessage(`{"setting":"changed"}`)
	if err := store.Commit(modified, trace); err == nil || !strings.Contains(err.Error(), "snapshot cannot be changed") {
		t.Fatalf("committed config was mutable: %v", err)
	}
	if !reflect.DeepEqual(before, runFiles(t, store)) {
		t.Fatal("failed commit modified the persisted run")
	}

	changeMetadata(func(meta *RunMetadata) { meta.BuilderAuth.EnvVar = "DIFFERENT_AUTH" })(t, store)
	if _, err := store.ValidateForResume(testRunID, testGraphVersion); err == nil || !strings.Contains(err.Error(), "builder snapshot SHA-256") {
		t.Fatalf("edited builder configuration accepted: %v", err)
	}
	replaceFile(metadataFile, before[metadataFile])(t, store)

	for _, edit := range []func(*RunMetadata){
		func(meta *RunMetadata) { meta.BuilderCLIVersion.BinarySHA256 = strings.Repeat("b", 64) },
		func(meta *RunMetadata) {
			meta.BuilderCLIVersion, meta.BuilderPlugin = workflow.CLIVersionSnapshot{}, workflow.PluginSnapshot{}
		},
		func(meta *RunMetadata) { meta.BuilderPlugin.ManifestSHA256 = strings.Repeat("e", 64) },
		func(meta *RunMetadata) { meta.BuilderPlugin.BinarySHA256 = strings.Repeat("f", 64) },
		func(meta *RunMetadata) { meta.BuilderPlugin = workflow.PluginSnapshot{} },
	} {
		changeMetadata(edit)(t, store)
		if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), "builder snapshot SHA-256") {
			t.Fatalf("status accepted a modified CLI pin: %v", err)
		}
		if _, err := store.ValidateForResume(testRunID, testGraphVersion); err == nil || !strings.Contains(err.Error(), "builder snapshot SHA-256") {
			t.Fatalf("resume accepted a modified CLI pin: %v", err)
		}
		replaceFile(metadataFile, before[metadataFile])(t, store)
	}

	if err := os.WriteFile(file, []byte(string(skill)+"edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, inspect := range []func() (RunSnapshot, error){
		func() (RunSnapshot, error) { return store.LoadStatus(testRunID) },
		func() (RunSnapshot, error) { return store.ValidateForResume(testRunID, testGraphVersion) },
	} {
		if _, err := inspect(); err == nil || !strings.Contains(err.Error(), "skills snapshot SHA-256") {
			t.Fatalf("edited skill snapshot accepted: %v", err)
		}
	}
	if err := os.WriteFile(file, skill, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkRunning(testRunID); err != nil {
		t.Fatal(err)
	}
	step, err := store.AllocateStep(testRunID, executorName, workflow.ExecutionModeBuild)
	if err != nil || step.InstanceConfigDir != configDir || step.SessionEnvID != "env-001" ||
		step.SessionDataDir != filepath.Join(filepath.Dir(configDir), "sessions", "env-001") {
		t.Fatalf("step did not use snapshotted instance directory: %+v, %v", step, err)
	}
	if err := store.RecordStepUsage(testRunID, step.StepID, executorName, workflow.ExecutionModeBuild, true, workflow.TokenUsage{Known: true}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if id, ok := store.HasActiveLockedRunForInstance(instanceName); ok || id != "" {
		t.Fatalf("unlocked historical run blocked instance removal: %q, %t", id, ok)
	}
}

func TestPrepareInstanceSnapshotDirRejectsSymlinkAncestors(t *testing.T) {
	store, _ := createTestRun(t)
	outside := t.TempDir()
	executorDir := filepath.Join(store.root, testRunID, "executors")
	if err := os.Symlink(outside, executorDir); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareInstanceSnapshotDir(testRunID, "dev"); err == nil {
		t.Fatal("instance config was prepared through a symlink")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("snapshot preparation changed the external directory: %v, %v", entries, err)
	}
}

func TestVerificationReportAndConfigIntegrity(t *testing.T) {
	store, _ := createTestRun(t)
	paused, trace := pausedRun()
	paused.RoleModes.Verifier = workflow.RoleModeCommand
	paused.Workspace = t.TempDir()
	paused.VerifierConfig = workflow.VerifierConfig{
		Commands:         []workflow.VerifyCommandSpec{{ID: "locked", Kind: "custom", Argv: []string{"true"}, Source: "cli"}},
		DefaultTimeoutMs: 10000, VerifyRepairSessionAction: workflow.SessionActionNew,
	}
	initial := paused
	initial.Status, initial.PendingInterrupt = workflow.StatusRunning, nil
	if err := store.Commit(initial, workflow.ExecutionTrace{StartedAt: trace.StartedAt}); err != nil {
		t.Fatal(err)
	}
	id, dir, err := store.AllocateVerificationDir(testRunID)
	if err != nil || id != "verify-001" {
		t.Fatalf("allocate %q: %v", id, err)
	}
	commands, sha, err := verifier.MergeCommands(paused.VerifierConfig.Commands, nil)
	if err != nil {
		t.Fatal(err)
	}
	report, err := (verifier.Runner{}).Run(t.Context(), verifier.Request{
		VerifyID: id, Workspace: paused.Workspace, ArtifactDir: dir, PlanVersion: 1, Commands: commands, CommandSetSHA256: sha,
	})
	if err != nil || !report.Passed {
		t.Fatalf("fixture verification %+v: %v", report, err)
	}
	ref, err := store.CommitVerificationReport(testRunID, report)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitVerificationReport(testRunID, report); err == nil {
		t.Fatal("verification report was overwritten")
	}
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("checkpoint")); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(paused, trace); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.LoadStatus(testRunID)
	if err != nil || snapshot.Metadata.StorageSchemaVersion != 13 || snapshot.Metadata.NextVerifySeq != 2 ||
		snapshot.Metadata.LastVerification == nil || *snapshot.Metadata.LastVerification != ref {
		t.Fatalf("verification state %+v: %v", snapshot.Metadata, err)
	}
	reports, err := store.ListVerificationReports(testRunID)
	if err != nil || len(reports) != 1 || !reflect.DeepEqual(report, reports[0]) {
		t.Fatalf("verification reports %+v: %v", reports, err)
	}
	meta := filepath.Join(store.root, testRunID, metadataFile)
	originalMeta := readVerificationFixture(t, meta)
	changeMetadata(func(run *RunMetadata) { run.VerifierConfig.Commands[0].AllowSkip = true })(t, store)
	if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), "snapshot SHA-256") {
		t.Fatalf("mock Builder command config tampering not detected: %v", err)
	}
	if err := os.WriteFile(meta, originalMeta, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, verificationReportFile)
	original := readVerificationFixture(t, path)
	if err := os.WriteFile(path, append(original, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	assertVerificationStorageFails(t, store)
	fake := report.Clone()
	fake.Results[0].ExitCode = 1
	edited, err := json.Marshal(fake)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, edited, 0600); err != nil {
		t.Fatal(err)
	}
	changeMetadata(func(run *RunMetadata) {
		run.LastVerification.ReportSHA256 = digest(edited)
		run.VerificationHistory[0] = *run.LastVerification
	})(t, store)
	assertVerificationStorageFails(t, store)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertVerificationStorageFails(t, store)
}

func assertVerificationStorageFails(t *testing.T, store *Store) {
	t.Helper()
	_, statusErr := store.LoadStatus(testRunID)
	_, resumeErr := store.ValidateForResume(testRunID, testGraphVersion)
	_, reportsErr := store.ListVerificationReports(testRunID)
	runningErr := store.MarkRunning(testRunID)
	for i, err := range []error{statusErr, resumeErr, reportsErr, runningErr} {
		var integrity *VerificationIntegrityError
		if !errors.As(err, &integrity) {
			t.Errorf("operation %d did not fail closed on report integrity: %v", i, err)
		}
	}
}

func readVerificationFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFailedAttemptPersistenceAndHashGuard(t *testing.T) {
	store, _ := createTestRun(t)
	run, trace := pausedRun()
	run.Status, run.StateSnapshot.Status, run.PendingInterrupt = workflow.StatusRunning, workflow.StatusRunning, nil
	run.RoleModes.Builder = workflow.RoleModeExecutor
	run.ExecutorSelection.Builder = "stub"
	run.Workspace = t.TempDir()
	run.BuilderConfig = json.RawMessage(`{}`)
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
	step, err := store.AllocateStep(testRunID, "stub", workflow.ExecutionModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	record := workflow.FailedAttemptRecord{
		StepID: step.StepID, ExecutionMode: workflow.ExecutionModeBuild,
		PatchStatus: "complete", FailureCode: "protocol_error", FailureCategory: workflow.FaultProtocol,
		CreatedAt: time.Now().UTC(), WorktreeDirty: true,
	}
	data := []byte("patch evidence")
	if err := store.SaveFailedAttemptPatch(testRunID, &record, data); err != nil {
		t.Fatal(err)
	}
	tampered := record
	tampered.PatchSHA256 = digest([]byte("different"))
	if err := store.RecordFailedAttempt(testRunID, tampered); err == nil {
		t.Fatal("committed failed attempt with mismatched patch hash")
	}
	if err := store.RecordFailedAttempt(testRunID, record); err != nil {
		t.Fatal(err)
	}
	record.WorktreeRolledBack = true
	if err := store.RecordFailedAttempt(testRunID, record); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(run, trace); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadStatus(testRunID)
	if err != nil || !reflect.DeepEqual(got.Metadata.FailedAttempts, []workflow.FailedAttemptRecord{record}) {
		t.Fatalf("failed attempt state = %+v, %v", got.Metadata.FailedAttempts, err)
	}
	for _, path := range []string{record.PatchPath, filepath.Join(step.StepArtifactDir, "failed-attempt.json")} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("invalid failed attempt artifact at %s: %v, %v", path, info, err)
		}
	}
}

func TestCrashRecoveryRejectsMissingBoundariesAndPreservesCorruptCheckpoint(t *testing.T) {
	store, _ := createTestRun(t)
	savePaused(t, store)
	if err := store.MarkRunning(testRunID); err != nil {
		t.Fatal(err)
	}
	replaceFile(checkpointFile, []byte("damaged checkpoint"))(t, store)
	before := runFiles(t, store)
	_, a, err := store.AssessRecovery(t.Context(), testRunID)
	if err != nil || a.CanRecoverToPause || !a.CanAbort || a.CheckpointIntact ||
		!slices.Contains(a.BlockingReasons, "worktree_required") ||
		!slices.Contains(a.BlockingReasons, "checkpoint_integrity_failed") {
		t.Fatalf("invalid recovery assessment: %+v, %v", a, err)
	}
	if _, err := store.RecoverToPause(testRunID, "unsafe", ""); err == nil {
		t.Fatal("restored an invalid pause")
	}
	if !reflect.DeepEqual(before, runFiles(t, store)) {
		t.Fatal("diagnosis or unsafe recovery modified committed files")
	}
	run, err := store.RecoverAbort(testRunID, "crash test", nil)
	if err != nil || run.Status != workflow.StatusAborted || !run.CrashAborted || run.PendingInterrupt != nil ||
		run.PreResumeBoundary.Active || !bytes.Equal(runFiles(t, store)[checkpointFile], before[checkpointFile]) {
		t.Fatalf("crash abort changed checkpoint evidence: %+v, %v", run, err)
	}
	if _, err := store.LoadStatus(testRunID); err == nil || !strings.Contains(err.Error(), "checkpoint.bin SHA-256") {
		t.Fatalf("ordinary status integrity check accepted the damaged checkpoint: %v", err)
	}
}

func TestSessionEnvironmentAllocationReuseAndCleanup(t *testing.T) {
	store, _ := createTestRun(t)
	run := RunMetadata{RunID: testRunID, Status: workflow.StatusRunning, Workspace: t.TempDir(),
		RoleModes: workflow.RoleModes{Builder: workflow.RoleModeExecutor}, ExecutorSelection: workflow.ExecutorSelection{Builder: "fake"},
		BuilderConfig: json.RawMessage(`{}`)}
	if err := store.Commit(run, workflow.ExecutionTrace{}); err != nil {
		t.Fatal(err)
	}
	a, err := store.AllocateStep(testRunID, "fake", workflow.ExecutionModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(a.SessionDataDir, "native-state")
	if err := os.WriteFile(state, []byte("isolated state"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := store.AllocateStep(testRunID, "fake", workflow.ExecutionModeReviewRework)
	if err != nil {
		t.Fatal(err)
	}
	scope := filepath.Join(store.root, testRunID, "executors", "fake", "sessions")
	if a.SessionEnvID != "env-001" || a.SessionDataDir != filepath.Join(scope, "env-001") ||
		b.SessionEnvID != "env-002" || b.SessionDataDir != filepath.Join(scope, "env-002") {
		t.Fatalf("wrong session allocation: %+v, %+v", a, b)
	}
	if entries, err := os.ReadDir(b.SessionDataDir); err != nil || len(entries) != 0 {
		t.Fatalf("new session inherited runtime data: %+v, %v", entries, err)
	}
	for _, action := range []workflow.SessionAction{workflow.SessionActionContinue, workflow.SessionActionRecoverTurn} {
		step, err := store.AllocateStepForSession(testRunID, "fake", workflow.ExecutionModeReviewRework, action, a.SessionEnvID)
		if err != nil || step.SessionDataDir != a.SessionDataDir || step.StepArtifactDir == a.StepArtifactDir {
			t.Fatalf("%s failed to reuse resolved session: %+v, %v", action, step, err)
		}
		readStepIntent(t, step, run, workflow.ExecutionModeReviewRework, action)
	}
	for _, id := range []string{"", "../env-001", "env-1", "env-003"} {
		if _, err := store.AllocateStepForSession(testRunID, "fake", workflow.ExecutionModeReviewRework, workflow.SessionActionContinue, id); err == nil {
			t.Fatalf("continued with invalid session ID %q", id)
		}
	}
	if err := os.Remove(b.SessionDataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AllocateStepForSession(testRunID, "fake", workflow.ExecutionModeReviewRework, workflow.SessionActionContinue, b.SessionEnvID); err == nil {
		t.Fatal("continued with missing session data")
	}
	if err := os.Symlink(a.SessionDataDir, b.SessionDataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AllocateStepForSession(testRunID, "fake", workflow.ExecutionModeReviewRework, workflow.SessionActionContinue, b.SessionEnvID); err == nil {
		t.Fatal("continued through a session directory symlink")
	}
	lock, err := executor.CreateStepProcessLock(filepath.Join(a.StepArtifactDir, "exec.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := store.RequireNoResidualProcesses(testRunID); err == nil {
		t.Fatal("cleanup ignored the held execution lock")
	}
	status, err := store.LoadStatus(testRunID)
	if err != nil || status.Metadata.NextSessionEnvSeq != 3 || status.Metadata.NextStepSeq != 5 {
		t.Fatalf("failed continuation changed an allocation cursor: %+v, %v", status.Metadata, err)
	}
}

func TestRunOnlySnapshotAndSessionRecoveryBoundary(t *testing.T) {
	store, _ := createTestRun(t)
	reg := teststub.Registration()
	meta, trace := pausedRun()
	meta.RoleModes.Builder = workflow.RoleModeExecutor
	meta.ExecutorSelection.Builder = reg.Name
	meta.BuilderConfig = reg.DefaultConfig()
	meta.Workspace = t.TempDir()
	dir, err := store.PrepareInstanceSnapshotDir(testRunID, reg.Name)
	if err != nil {
		t.Fatal(err)
	}
	resource, err := instance.AssembleRun(dir, nil, instance.RunAssemblyInput{Instructions: "run-only prompt"}, reg,
		registry.AuthSelector{Mode: registry.AuthNone})
	if err != nil {
		t.Fatal(err)
	}
	meta.BuilderResources = workflow.ResourceSnapshot(resource)
	if err := store.BlobStore().Set(t.Context(), testRunID, []byte("fixture checkpoint")); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(meta, trace); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ValidateForResume(testRunID, testGraphVersion); err != nil {
		t.Fatalf("Run-only snapshot could not be resumed: %v", err)
	}
	if err := store.MarkRunning(testRunID); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(filepath.Dir(dir), "sessions")
	if err := os.MkdirAll(filepath.Join(sessions, "env-001"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, assessment, err := store.AssessRecovery(t.Context(), testRunID)
	if err != nil || assessment.Boundary.BoundarySessionEnvSeq != 1 || assessment.CanRecoverToPause ||
		!slices.Contains(assessment.BlockingReasons, "post_boundary_session_environment:env-001") {
		t.Fatalf("orphan session allocation escaped recovery checks: %+v, %v", assessment, err)
	}
	if err := os.Remove(filepath.Join(sessions, "env-001")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AllocateStep(testRunID, reg.Name, workflow.ExecutionModeBuild); err != nil {
		t.Fatal(err)
	}
	_, assessment, err = store.AssessRecovery(t.Context(), testRunID)
	if err != nil || assessment.NextSessionEnvSeq != 2 || assessment.CanRecoverToPause ||
		!slices.Contains(assessment.BlockingReasons, "session_environment_cursor_changed") {
		t.Fatalf("recovery lost the session sequence boundary: %+v, %v", assessment, err)
	}
}
