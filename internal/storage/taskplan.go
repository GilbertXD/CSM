package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// A task plan is never a compatible checkpoint for the fixed graph.
// Schema 14 stores Plan v1 task graphs; schema 15 adds Plan v2 resource_refs;
// schema 16 adds candidate retention and revalidation state.
// Schema 17 introduced static graphs. Only 18 has recoverable publication intents.
const StaticSchema = 18

func IsStaticSchema(schema int) bool { return schema == 17 || schema == StaticSchema }

const StaticGraph = "csm-static-v1"
const PlanSchema = 14
const PlanSchemaV2 = 15
const PlanSchemaRevalidate = 16
const PlanGraph = "csm-task-plan-v1"

func validPlan(schema int, graph string) bool {
	return IsStaticSchema(schema) && graph == StaticGraph || isSupportedPlanSchema(schema) && graph == PlanGraph
}

func isSupportedPlanSchema(schema int) bool {
	return schema == PlanSchema || schema == PlanSchemaV2 || schema == PlanSchemaRevalidate
}

type PlanHeader struct {
	RunID      string                       `json:"run_id"`
	Schema     int                          `json:"storage_schema_version"`
	Graph      string                       `json:"graph_version"`
	Status     workflow.Status              `json:"status"`
	StartedAt  time.Time                    `json:"started_at"`
	UpdatedAt  time.Time                    `json:"updated_at"`
	FinishedAt *time.Time                   `json:"finished_at,omitempty"`
	Selections []workflow.ExecutorSelection `json:"task_selections"`
	State      json.RawMessage              `json:"plan_state"`
	SHA        string                       `json:"state_sha256"`
}

// RunPlanSchema returns zero for fixed or incompatible workflows. Missing
// and unreadable records are errors, never evidence of a legacy workflow.
func (s *Store) RunPlanSchema(id string) (int, error) {
	dir, err := s.existingRunPath(id)
	if err != nil {
		return 0, err
	}
	m, err := readMetadata(dir)
	if err != nil {
		return 0, err
	}
	if !validPlan(m.StorageSchemaVersion, m.GraphVersion) {
		return 0, nil
	}
	return m.StorageSchemaVersion, nil
}

func (s *Store) SavePlan(h PlanHeader, state any) error {
	dir, err := s.existingRunPath(h.RunID)
	if err != nil {
		return err
	}
	if h.Schema != StaticSchema {
		return errors.New("only static graphs are writable")
	}
	// The first terminal save owns the finish time. Cleanup can update the
	// header later without changing completion or backdating older records.
	h.Graph, h.UpdatedAt = StaticGraph, time.Now().UTC()
	if h.Status.IsTerminal() {
		h.FinishedAt = &h.UpdatedAt
	} else {
		h.FinishedAt = nil
	}
	if _, err := os.Lstat(filepath.Join(dir, metadataFile)); err == nil {
		previous, err := s.ReadPlan(h.RunID)
		if err != nil || previous.Schema != StaticSchema {
			return errors.New("cannot replace historical or damaged record")
		}
		if h.Status.IsTerminal() && previous.Status.IsTerminal() {
			h.FinishedAt = previous.FinishedAt
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	h.State, err = json.Marshal(state)
	if err != nil {
		return err
	}
	h.SHA = digest(h.State)
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return writeAtomic(dir, metadataFile, data)
}

func (s *Store) ReadPlan(id string) (PlanHeader, error) {
	var h PlanHeader
	dir, err := s.existingRunPath(id)
	if err != nil {
		return h, err
	}
	data, err := readRegularFile(filepath.Join(dir, metadataFile))
	if err != nil {
		return h, err
	}
	return decodePlanHeader(data, id)
}

func decodePlanHeader(data []byte, id string) (PlanHeader, error) {
	var h PlanHeader
	if err := json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if !validPlan(h.Schema, h.Graph) || h.RunID != id || h.SHA != digest(h.State) {
		return h, errors.New("invalid task graph version, identity or state SHA-256")
	}
	return h, nil
}

// Task reservations use the same private directory layout and intent as
// single-Builder runs. The parent plan owns the allocation cursor and lock.
func (s *Store) ReserveTaskStep(req workflow.RunRequest, seq int, mode workflow.ExecutionMode, action workflow.SessionAction, env string) (workflow.StepAllocation, error) {
	dir, err := s.existingRunPath(req.RunID)
	if err != nil {
		return StepAllocation{}, err
	}
	if action == workflow.SessionActionNew {
		env = fmt.Sprintf("env-%03d", seq)
	}
	if n, ok := workflow.ParseSessionEnvID(env); !ok || n > seq || seq < 1 {
		return StepAllocation{}, errors.New("invalid task session environment")
	}
	run := RunMetadata{RoleModes: req.RoleModes, RunID: req.RunID, Workspace: req.Workspace, ExecutorSelection: req.ExecutorSelection, BuilderResources: req.BuilderResources, NextStepSeq: seq}
	if err = verifyRunResources(dir, run); err != nil {
		return StepAllocation{}, err
	}
	return reserveStep(dir, run, mode, action, env)
}

func (s *Store) ReservePlanReport(id string, seq int) (string, string, error) {
	dir, err := s.existingRunPath(id)
	if err != nil {
		return "", "", err
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err = ensurePrivateDir(artifacts); err != nil {
		return "", "", err
	}
	name := fmt.Sprintf("verify-%03d", seq)
	path := filepath.Join(artifacts, name)
	if err = os.Mkdir(path, 0700); err != nil {
		return "", "", err
	}
	return name, path, syncDirectory(artifacts)
}

func (s *Store) SavePlanReport(id string, report workflow.VerificationReport) (workflow.VerificationReportRef, error) {
	dir, err := s.existingRunPath(id)
	if err == nil {
		err = report.Validate()
	}
	if err != nil {
		return workflow.VerificationReportRef{}, err
	}
	return writeReport(dir, report)
}

func (m RunMetadata) usesTaskSelection(executor, instance string) bool {
	for _, s := range m.TaskSelections {
		if executor != "" && s.Builder == executor || instance != "" && s.BuilderInstance == instance {
			return true
		}
	}
	return false
}

func (s *Store) PlanActive(id string) (bool, error) {
	dir, err := s.existingRunPath(id)
	if err != nil {
		return false, err
	}
	return probeRunLock(dir, id)
}

func PlanUsage(records []*workflow.TokenUsage) workflow.ExecutorTokenTotal {
	total := workflow.ExecutorTokenTotal{Scope: stepUsageScope, Note: stepUsageNote, ExcludesExternalRoles: true, TotalSteps: len(records)}
	for _, record := range records {
		if record == nil || !record.Known {
			total.UnknownSteps++
			continue
		}
		addStepUsage(&total, record.Breakdown())
	}
	switch {
	case total.TotalSteps == 0:
		total.Completeness = "none"
	case total.KnownSteps == 0:
		total.Completeness = "unknown"
	case total.UnknownSteps > 0:
		total.Completeness = "partial"
	default:
		total.Completeness = "complete"
	}
	return total
}

func (s *Store) CheckTaskResources(req workflow.RunRequest) error {
	dir, err := s.existingRunPath(req.RunID)
	if err != nil {
		return err
	}
	return verifyRunResources(dir, RunMetadata{RunID: req.RunID, RoleModes: req.RoleModes, Workspace: req.Workspace, ExecutorSelection: req.ExecutorSelection, BuilderResources: req.BuilderResources})
}
