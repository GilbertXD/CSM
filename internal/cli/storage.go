package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

type cachePlan struct {
	Run   string                `json:"run_id"`
	State string                `json:"state_sha256"`
	Files []storage.CacheFile   `json:"files"`
	Git   *workspace.Retirement `json:"git,omitempty"`
}

func planCache(ctx context.Context, store *storage.Store, id, branch string, cutoff time.Time) (cachePlan, error) {
	var p cachePlan
	h, err := store.ReadPlan(id)
	if err != nil {
		return p, err
	}
	var s planState
	if h.Schema != storage.StaticSchema || !h.Status.IsTerminal() || h.FinishedAt == nil || h.FinishedAt.After(cutoff) ||
		json.Unmarshal(h.State, &s) != nil || s.ID != id || s.Status != h.Status || s.Schema != h.Schema || s.Graph != h.Graph ||
		s.InFlight != "" || s.Interrupt != nil || len(s.Waiting) != 0 || s.Unresolved() != nil {
		return p, errors.New("ineligible or inconsistent Run")
	}
	dir, err := store.RunDir(id)
	if err != nil {
		return p, err
	}
	tasks, err := storage.New(filepath.Join(dir, "tasks"), storage.StaticGraph)
	if err != nil {
		return p, err
	}
	scope := storage.CacheScope{Logs: map[string]bool{}, Sessions: map[string]bool{}}
	for _, req := range s.AllRequests() {
		if err := tasks.RequireNoResidualProcesses(req.RunID); err != nil {
			return p, err
		}
		sel := req.ExecutorSelection
		if !filepath.IsLocal(sel.Builder) || strings.Contains(sel.Builder+sel.BuilderInstance, "/") || sel.Builder == "." ||
			sel.BuilderInstance == "." || sel.BuilderInstance == ".." {
			return p, errors.New("invalid task binding")
		}
		paths := storage.StepPaths(filepath.Join("tasks", req.RunID), sel, 1, "env-001")
		scope.Sessions[filepath.Dir(paths.SessionDataDir)] = true
	}
	for _, a := range s.Attempts {
		if a.Blocked || a.Step == "" {
			continue
		}
		requests := s.Requests
		if a.Revision != s.Revision {
			if a.Revision < 1 || a.Revision > len(s.Archives) {
				return p, errors.New("invalid attempt graph")
			}
			requests = s.Archives[a.Revision-1].Requests
		}
		req, ok := requests[a.Task]
		if !ok || !strings.HasPrefix(a.Step, "step-") || strings.Contains(a.Step, "/") {
			return p, errors.New("invalid task step")
		}
		for _, name := range []string{"stdout.log", "stderr.log"} {
			scope.Logs[filepath.Join("tasks", req.RunID, "artifacts", a.Step, name)] = true
		}
	}
	p.Run, p.State = id, h.SHA
	if branch != "" {
		if s.Status != workflow.StatusCompleted || s.Delivery == nil || !s.Delivery.GitCommitBound || !s.Delivery.CodeVerified ||
			s.Delivery.FinalCommit != s.Delivery.VerifiedCommit {
			return p, errors.New("a verified delivery is required to retire refs")
		}
		r := orchestration.Run{Record: s, Dir: dir}
		if err := r.VerifyTreeOwners(); err != nil {
			return p, err
		}
		var trees []workspace.RetiredTree
		for _, tree := range s.Trees {
			trees = append(trees, workspace.RetiredTree{Spec: tree.Spec, Head: tree.Head, Checkpoints: tree.Refs})
		}
		p.Git, err = workspace.PreviewRetirement(ctx, s.Repo, branch, s.Delivery.FinalCommit, trees)
		if err != nil {
			return p, err
		}
	}
	if slices.ContainsFunc(s.Trees, func(t orchestration.TaskTree) bool { return !t.Cleaned }) {
		return p, errors.New("review the managed worktrees before cleanup")
	}
	p.Files, err = store.CacheFiles(ctx, id, scope)
	return p, err
}

type storageReport struct {
	Root    string            `json:"state_dir"`
	Bytes   int64             `json:"bytes"`
	Runs    []cachePlan       `json:"runs"`
	Skipped map[string]string `json:"skipped,omitempty"`
	Preview string            `json:"preview_digest"`
	Applied bool              `json:"applied"`
}

func runStorage(ctx context.Context, name string, f *flag.FlagSet, args []string, out, stderr io.Writer) int {
	fail := func(err error) int { return commandError(out, stderr, "storage_error", err.Error()) }
	if err := f.Parse(args); err != nil {
		return fail(err)
	}
	id, branch := flagValue[string](f, "run-id"), flagValue[string](f, "merged-into")
	age, custom := flagValue[time.Duration](f, "older-than"), flagWasSet(f, "older-than")
	apply, digest := flagValue[bool](f, "apply"), flagValue[string](f, "preview-digest")
	if f.NArg() != 0 || age < 0 || apply != (digest != "") || flagWasSet(f, "run-id") && id == "" || flagWasSet(f, "merged-into") && (id == "" || branch == "") {
		return fail(errors.New("check arguments: --merged-into requires --run-id, and --apply requires --preview-digest"))
	}
	store, err := openStore(f)
	if err != nil {
		return fail(err)
	}
	list, err := store.ListRuns(storage.ListRunsOptions{})
	if err != nil {
		return fail(err)
	}
	if id != "" {
		list.Runs = slices.DeleteFunc(list.Runs, func(i storage.RunListItem) bool { return i.RunID != id })
		if len(list.Runs) == 0 {
			return fail(errors.New("unknown Run"))
		}
	}
	if name == "usage" {
		type item struct {
			Run    string          `json:"run_id"`
			Status workflow.Status `json:"status"`
			Active bool            `json:"active_lock"`
			storage.DiskUsage
			Error string `json:"error,omitempty"`
		}
		runs := []item{}
		var total int64
		for _, i := range list.Runs {
			u, err := store.Usage(ctx, i.RunID)
			row := item{i.RunID, i.Status, i.ActiveLock, u, i.Error}
			if err != nil {
				row.Error = err.Error()
			}
			total += u.Bytes
			runs = append(runs, row)
		}
		return reportJSON(out, stderr, map[string]any{"state_dir": list.StateDir, "bytes": total, "runs": runs})
	}
	report := storageReport{Root: list.StateDir, Runs: []cachePlan{}, Skipped: map[string]string{}}
	now := time.Now()
	for _, i := range list.Runs {
		ttl := age
		if !custom {
			ttl = 72 * time.Hour
			if i.Status != workflow.StatusCompleted {
				ttl = 14 * 24 * time.Hour
			}
		}
		cutoff := now.Add(-ttl)
		switch {
		case i.ActiveLock || !i.Readable || i.StorageSchemaVersion != storage.StaticSchema || !i.Status.IsTerminal():
			report.Skipped[i.RunID] = "active, unfinished, unreadable or historical"
			continue
		case i.FinishedAt.IsZero() || i.FinishedAt.After(cutoff):
			report.Skipped[i.RunID] = "within retention window"
			continue
		}
		// Rebuild the complete manifest while holding every candidate lock.
		// Never delete part of a stale preview on account of a busy Run.
		lock, err := store.LockRun(i.RunID)
		if err != nil {
			report.Skipped[i.RunID] = err.Error()
			continue
		}
		p, err := planCache(ctx, store, i.RunID, branch, cutoff)
		if err != nil {
			lock.Close()
			if branch != "" {
				return fail(err)
			}
			report.Skipped[i.RunID] = err.Error()
			continue
		}
		if len(p.Files) == 0 && (p.Git == nil || len(p.Git.Refs) == 0) {
			lock.Close()
			continue
		}
		if apply {
			defer lock.Close()
		} else {
			lock.Close()
		}
		report.Runs = append(report.Runs, p)
		for _, file := range p.Files {
			report.Bytes += file.Size
		}
	}
	slices.SortFunc(report.Runs, func(a, b cachePlan) int { return strings.Compare(a.Run, b.Run) })
	report.Preview = fingerprint([]any{report.Root, id, branch, age, custom, report.Runs})
	if apply {
		if digest != report.Preview {
			return fail(errors.New("cleanup candidates changed. Preview again"))
		}
		for _, p := range report.Runs {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			if p.Git != nil {
				if err := p.Git.Apply(ctx); err != nil {
					return fail(err)
				}
			}
			if err := store.RemoveCache(ctx, p.Run, p.Files); err != nil {
				return fail(fmt.Errorf("cleanup stopped at %s, inspect storage before retrying: %w", p.Run, err))
			}
		}
		report.Applied = true
	}
	return reportJSON(out, stderr, report)
}
