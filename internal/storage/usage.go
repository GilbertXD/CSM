package storage

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

const (
	stepUsageFile  = "usage.json"
	stepUsageScope = "executor_only"
	stepUsageNote  = "Covers CSM-invoked executors only; excludes external Planner/Reviewer (e.g. agy) model usage."
)

// RecordStepUsage publishes the observation for an existing allocated step.
// The caller holds the run lock, as it does during step allocation.
func (s *Store) RecordStepUsage(runID, stepID, executorName string, mode workflow.ExecutionMode, ok bool, usage workflow.TokenUsage) error {
	if !validStepID(stepID) {
		return errors.New("invalid step ID")
	}
	runDir, err := s.existingRunPath(runID)
	if err != nil {
		return err
	}
	artifactRoot := filepath.Join(runDir, "artifacts")
	if err := checkPrivateDir(artifactRoot); err != nil {
		return err
	}
	dir := filepath.Join(artifactRoot, stepID)
	intent, err := loadStepIntent(dir, runID)
	if err != nil {
		return err
	}
	if intent.StepID != stepID || intent.Executor != executorName || intent.ExecutionMode != mode {
		return errors.New("step usage does not match its allocation")
	}
	record := workflow.StepTokenUsage{
		StepID: stepID, Executor: executorName, ExecutionMode: mode,
		OK: ok, Known: usage.Known, RecordedAt: time.Now().UTC(), Usage: usage.Breakdown(),
		Detail: usage.Detail.Clone(),
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, stepUsageFile, append(data, '\n')); err != nil {
		return fmt.Errorf("persist step usage: %w", err)
	}
	return nil
}

// SummarizeRunUsage derives usage from the durable step allocations. Missing
// records represent unknown usage unless a matching workflow observation exists.
func (s *Store) SummarizeRunUsage(runID string, meta RunMetadata) workflow.RunTokenUsageSummary {
	summary := workflow.RunTokenUsageSummary{
		Steps: []workflow.StepTokenUsage{},
		RunTotal: workflow.ExecutorTokenTotal{
			Scope: stepUsageScope, ExcludesExternalRoles: true, Note: stepUsageNote, Completeness: "none",
		},
	}
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return summary
	}
	intents := allocatedStepIntents(filepath.Join(dir, "artifacts"), runID)
	for _, step := range intents {
		entry := step.usage(meta)
		summary.Steps = append(summary.Steps, entry)
		if entry.Known {
			addStepUsage(&summary.RunTotal, entry.Usage)
		} else {
			summary.RunTotal.UnknownSteps++
		}
	}
	total := &summary.RunTotal
	total.TotalSteps = len(summary.Steps)
	if total.TotalSteps > 0 {
		summary.LastStep = &summary.Steps[len(summary.Steps)-1]
		switch {
		case total.KnownSteps == 0:
			total.Completeness = "unknown"
		case total.UnknownSteps == 0:
			total.Completeness = "complete"
		default:
			total.Completeness = "partial"
		}
	}
	return summary
}

type allocatedStep struct {
	stepIntent
	dir string
}

func allocatedStepIntents(root, runID string) []allocatedStep {
	if checkPrivateDir(root) != nil {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	byID := make(map[string]allocatedStep)
	for _, entry := range entries {
		if !entry.IsDir() || !validStepID(entry.Name()) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		intent, err := loadStepIntent(dir, runID)
		if err != nil {
			continue
		}
		// Prefer the allocator's original directory if a copied intent exists.
		if _, seen := byID[intent.StepID]; !seen || entry.Name() == intent.StepID {
			byID[intent.StepID] = allocatedStep{stepIntent: intent, dir: dir}
		}
	}
	out := make([]allocatedStep, 0, len(byID))
	for _, step := range byID {
		out = append(out, step)
	}
	slices.SortFunc(out, func(a, b allocatedStep) int {
		if bySeq := cmp.Compare(a.StepSeq, b.StepSeq); bySeq != 0 {
			return bySeq
		}
		return cmp.Compare(a.StepID, b.StepID)
	})
	return out
}

func validStepID(id string) bool {
	return strings.HasPrefix(id, "step-") && len(id) > len("step-") && filepath.Base(id) == id
}

func loadStepIntent(dir, runID string) (stepIntent, error) {
	if err := checkPrivateDir(dir); err != nil {
		return stepIntent{}, err
	}
	data, err := readRegularFile(filepath.Join(dir, "intent.json"))
	if err != nil {
		return stepIntent{}, fmt.Errorf("read step intent: %w", err)
	}
	var intent stepIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return stepIntent{}, fmt.Errorf("parse step intent: %w", err)
	}
	if intent.RunID != runID || !validStepID(intent.StepID) || intent.StepSeq < 1 ||
		!registry.ValidName(intent.Executor) || !validExecutionMode(intent.ExecutionMode) {
		return stepIntent{}, errors.New("invalid step intent")
	}
	return intent, nil
}

func (s allocatedStep) usage(meta RunMetadata) workflow.StepTokenUsage {
	if data, err := readRegularFile(filepath.Join(s.dir, stepUsageFile)); err == nil {
		var record workflow.StepTokenUsage
		if json.Unmarshal(data, &record) == nil && record.StepID == s.StepID &&
			record.Executor == s.Executor && record.ExecutionMode == s.ExecutionMode {
			return record
		}
	}
	usage, ok := s.legacyUsage(meta)
	// Older v3 observations only stored counts and omitted an all-zero usage.
	usage.Known = usage.Known || usage.InputTokens != 0 || usage.CachedInputTokens != 0 ||
		usage.OutputTokens != 0 || usage.TotalTokens != 0
	return workflow.StepTokenUsage{
		StepID: s.StepID, Executor: s.Executor, ExecutionMode: s.ExecutionMode,
		OK: ok, Known: usage.Known, Usage: usage.Breakdown(),
		Detail: usage.Detail.Clone(),
	}
}

func (s allocatedStep) legacyUsage(meta RunMetadata) (workflow.TokenUsage, bool) {
	if meta.Error != nil && meta.Error.Diagnostics != nil && meta.Error.Diagnostics.StepID == s.StepID {
		return meta.Error.Diagnostics.Usage, false
	}
	if build := meta.StateSnapshot.BuildResult; build != nil && build.Observed != nil && build.Observed.StepID == s.StepID {
		return build.Observed.Usage, true
	}
	return workflow.TokenUsage{}, false
}

func addStepUsage(total *workflow.ExecutorTokenTotal, usage workflow.TokenUsageBreakdown) {
	total.UncachedInputKnown = usage.UncachedInputKnown && (total.KnownSteps == 0 || total.UncachedInputKnown)
	total.KnownSteps++
	total.InputTokens += usage.InputTokens
	total.CachedInputTokens += usage.CachedInputTokens
	total.UncachedInputTokens += usage.UncachedInputTokens
	total.OutputTokens += usage.OutputTokens
	total.ReasoningOutputTokens += usage.ReasoningOutputTokens
	total.TotalTokens += usage.TotalTokens
}

// InspectAttempt binds the allocator's intent and optional runtime observation.
// A successful usage record alone never authorizes publication or replay.
func (s *Store) InspectAttempt(req workflow.RunRequest, seq int, step string, action workflow.SessionAction) (string, string, error) {
	dir, err := s.existingRunPath(req.RunID)
	if err != nil {
		return "", "", err
	}
	paths := StepPaths(dir, req.ExecutorSelection, seq, "")
	if step != paths.StepID {
		return "", "", errors.New("step identity mismatch")
	}
	for _, p := range []string{filepath.Dir(paths.StepArtifactDir), paths.StepArtifactDir} {
		if err = checkPrivateDir(p); err != nil {
			return "", "", err
		}
	}
	intent, err := loadStepIntent(paths.StepArtifactDir, req.RunID)
	if err != nil || intent.StepID != step || intent.StepSeq != seq || intent.SessionAction != action || intent.Workspace != req.Workspace || intent.Executor != req.ExecutorSelection.Builder {
		return "", "", errors.New("missing or inconsistent execution intent")
	}
	raw, _ := json.Marshal(intent)
	data, err := readRegularFile(filepath.Join(paths.StepArtifactDir, stepUsageFile))
	if errors.Is(err, os.ErrNotExist) {
		return "unknown", digest(raw), nil
	}
	var u workflow.StepTokenUsage
	if err != nil || json.Unmarshal(data, &u) != nil || u.StepID != step || u.Executor != intent.Executor || u.ExecutionMode != intent.ExecutionMode {
		return "", "", errors.New("invalid runtime receipt")
	}
	tag := "failure"
	if u.OK {
		tag = "success"
	}
	return tag, digest(append(raw, data...)), nil
}

// CheckAllocation covers a process death on either side of ReserveTaskStep.
// An existing directory must agree with the reserved step and have no receipt.
func (s *Store) CheckAllocation(req workflow.RunRequest, seq int, step string, action workflow.SessionAction) error {
	dir, err := s.existingRunPath(req.RunID)
	if err != nil {
		return err
	}
	paths := StepPaths(dir, req.ExecutorSelection, seq, "")
	if step != paths.StepID {
		return errors.New("allocation step mismatch")
	}
	if _, err = os.Lstat(paths.StepArtifactDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	tag, _, err := s.InspectAttempt(req, seq, step, action)
	if err != nil || tag != "unknown" {
		return errors.New("inconsistent unfinished step allocation")
	}
	return nil
}
