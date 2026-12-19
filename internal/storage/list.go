package storage

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type ListRunsOptions struct {
	Status workflow.Status
	Limit  int
}

type RunListResult struct {
	StateDir string        `json:"state_dir"`
	Total    int           `json:"total"`
	Runs     []RunListItem `json:"runs"`
}

type RunListItem struct {
	RunID                string                 `json:"run_id"`
	Status               workflow.Status        `json:"status"`
	ActiveLock           bool                   `json:"active_lock"`
	Compatible           bool                   `json:"compatible"`
	Readable             bool                   `json:"readable"`
	StorageSchemaVersion int                    `json:"storage_schema_version"`
	GraphVersion         string                 `json:"graph_version"`
	RoleModes            workflow.RoleModes     `json:"role_modes"`
	BuilderExecutor      string                 `json:"builder_executor"`
	BuilderInstance      string                 `json:"builder_instance"`
	PendingInterruptKind workflow.InterruptKind `json:"pending_interrupt_kind"`
	UpdatedAt            time.Time              `json:"updated_at"`
	StartedAt            time.Time              `json:"started_at"`
	FinishedAt           time.Time              `json:"finished_at"`
	Error                string                 `json:"error"`
	ErrorCode            string                 `json:"error_code,omitempty"`
}

// ListRuns reports available runs without changing their state. Individual
// snapshot failures are captured in the corresponding entry.
func (s *Store) ListRuns(opts ListRunsOptions) (RunListResult, error) {
	result := RunListResult{StateDir: s.root, Runs: []RunListItem{}}
	if opts.Limit < 0 {
		return result, errors.New("run list limit must be non-negative")
	}
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || workflow.ValidateRunID(entry.Name()) != nil {
			continue
		}
		item, found := s.listRun(entry.Name())
		if found && (opts.Status == "" || item.Status == opts.Status) {
			result.Runs = append(result.Runs, item)
		}
	}
	slices.SortFunc(result.Runs, func(a, b RunListItem) int {
		if byTime := b.UpdatedAt.Compare(a.UpdatedAt); byTime != 0 {
			return byTime
		}
		return cmp.Compare(a.RunID, b.RunID)
	})
	result.Total = len(result.Runs)
	if opts.Limit > 0 && opts.Limit < result.Total {
		result.Runs = result.Runs[:opts.Limit]
	}
	return result, nil
}

func (s *Store) listRun(runID string) (RunListItem, bool) {
	dir := filepath.Join(s.root, runID)
	run, data, metadataErr := readMetadataFile(dir)
	active, lockErr := probeRunLock(dir, runID)
	item := RunListItem{
		RunID: runID, ActiveLock: active, Status: run.Status, StorageSchemaVersion: run.StorageSchemaVersion,
		GraphVersion: run.GraphVersion, RoleModes: run.RoleModes, BuilderExecutor: run.ExecutorSelection.Builder,
		BuilderInstance: run.ExecutorSelection.BuilderInstance,
		UpdatedAt:       run.UpdatedAt, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
	}
	if errors.Is(metadataErr, os.ErrNotExist) && errors.Is(lockErr, os.ErrNotExist) {
		return item, false
	}
	if run.PendingInterrupt != nil {
		item.PendingInterruptKind = run.PendingInterrupt.Kind
	}
	if metadataErr != nil {
		item.Error = metadataErr.Error()
		return item, true
	}
	if validPlan(run.StorageSchemaVersion, run.GraphVersion) {
		if err := errors.Join(checkPrivateDir(dir), lockErr); err != nil {
			item.Error = err.Error()
			return item, true
		}
		// A concurrent save may replace run.json between reads. Resolve the
		// status, interrupt and failure from a single atomic publication.
		h, err := decodePlanHeader(data, runID)
		if err == nil {
			if len(h.Selections) == 1 {
				item.BuilderExecutor = h.Selections[0].Builder
				item.BuilderInstance = h.Selections[0].BuilderInstance
			}
			var v struct {
				Interrupt *struct{ Kind workflow.InterruptKind }
				Error     *workflow.ErrorInfo
			}
			if err = json.Unmarshal(h.State, &v); err == nil {
				if v.Interrupt != nil {
					item.PendingInterruptKind = v.Interrupt.Kind
				}
				if v.Error != nil {
					item.ErrorCode = v.Error.Code
				}
			}
		}
		if err != nil {
			item.Error = err.Error()
		} else {
			item.Compatible = true
			item.Readable = true
		}
		return item, true
	}
	// Retain readable metadata from older schemas without loading their trace
	// or validating them against the current snapshot format.
	if versionErr := validateMetadataVersion(run, s.graphVersion); versionErr != nil {
		item.Readable = true
		item.Error = versionErr.Error()
		return item, true
	}
	item.Compatible = true
	item.Error = statusReadError(dir, run, runID, lockErr)
	item.Readable = item.Error == ""
	return item, true
}

// HasActiveLockedRunForInstance reports a live lock referencing an instance.
// Instance removal holds the exclusive instance store lock while calling it.
func (s *Store) HasActiveLockedRunForInstance(instanceName string) (string, bool) {
	if !registry.ValidName(instanceName) {
		return "", false
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		runID := entry.Name()
		dir, err := s.existingRunPath(runID)
		if err != nil {
			continue
		}
		run, err := readMetadata(dir)
		if err != nil || run.RunID != runID || run.ExecutorSelection.BuilderInstance != instanceName && !run.usesTaskSelection("", instanceName) {
			continue
		}
		if active, _ := probeRunLock(dir, runID); active {
			return runID, true
		}
	}
	return "", false
}

func statusReadError(dir string, run RunMetadata, runID string, lockErr error) string {
	if err := checkPrivateDir(dir); err != nil {
		return err.Error()
	}
	if err := validateMetadata(run, runID); err != nil {
		return err.Error()
	}
	snapshot, err := loadTrace(dir, run)
	if err != nil {
		return err.Error()
	}
	if err := validateStatusSnapshot(dir, &snapshot); err != nil {
		return err.Error()
	}
	if lockErr != nil {
		return lockErr.Error()
	}
	return ""
}
