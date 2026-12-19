package orchestration

import (
	"context"
	"errors"
	"slices"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Only schema 18 is writable. Absence of a disposition or a finish time
// cannot prove a publication, even when a runtime receipt exists.
func (s *PlanState) Unresolved() *TaskAttempt {
	for i := range s.Attempts {
		a := &s.Attempts[i]
		if a.Revision != s.Revision {
			continue
		}
		if a.Finished.IsZero() {
			return a
		}
		switch a.Disposition {
		case "published":
			if _, err := s.publication(a); err != nil {
				return a
			}
		case "retry":
			if !a.ReplaySafe && s.Pending[a.Task].RetryOf == a.ID {
				return a
			}
		case "paused", "challenge", "superseded", "not_started", "exhausted", "failed", "canceled":
		default:
			return a
		}
	}
	return nil
}

func (s *PlanState) CanRecover() bool {
	return s.Status == workflow.StatusRunning || (s.Status == workflow.StatusPausedLimit || s.Status == workflow.StatusInterrupted) && s.Unresolved() != nil
}

func (s *PlanState) slotsUsed() int {
	n := 0
	for _, a := range s.Attempts {
		if !a.Blocked {
			n++
		}
	}
	return n
}

// Called outside the ledger lock, before either a plugin or a builtin starts.
func (r *Run) BindReservation(step, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.Record.Attempts) - 1; i >= 0; i-- {
		a := &r.Record.Attempts[i]
		if a.Step == step && a.Revision == r.Record.Revision && a.Charge == "" && a.Finished.IsZero() {
			a.Charge = id
			if err := r.Save(); err != nil {
				// Reserve will release this entry without invoking the executor.
				a.Blocked = true
				return err
			}
			return nil
		}
	}
	return errors.New("no open intent for reservation")
}

func (s *PlanState) CheckReservations(g *dispatchbudget.Guard) error {
	bound := map[string]dispatchbudget.Reservation{}
	for _, a := range s.Attempts {
		if a.Charge != "" {
			if _, exists := bound[a.Charge]; exists {
				return errors.New("duplicate reservation")
			}
			bound[a.Charge] = dispatchbudget.Reservation{
				Step: a.Step, Executor: a.Executor,
				RequireConsumed: a.Version > 0 || a.Disposition == "published" || a.Disposition == "challenge" || a.Disposition == "paused",
			}
		}
	}
	return g.CheckReservations(bound)
}

func (a TaskAttempt) publicationDigest(run string, res TaskResult) string {
	return Fingerprint([]any{run, a.Revision, a.Task, a.ID, a.Step, a.Tree, a.Base, a.Binding, res})
}

// Validate the exact version published by this attempt. A migration or
// candidate revalidation may later create another version without a dispatch.
func (s *PlanState) publication(a *TaskAttempt) (TaskResult, error) {
	versions := s.Versions[a.Task]
	if a.Finished.IsZero() || a.Blocked || a.Version < 1 || a.Version > len(versions) || a.Revision != s.Revision || a.Step == "" || a.Binding == "" {
		return TaskResult{}, errors.New("missing published attempt binding")
	}
	v := versions[a.Version-1]
	if v.Version != a.Version || v.Commit != a.Commit || v.Key != a.Binding || a.publicationDigest(s.ID, v) != a.Publication ||
		v.Body != nil && (v.Body.Graph != a.Revision || v.Body.Node != a.Task || v.Body.Version != v.Version) ||
		v.Source < 0 && (v.Body == nil || a.Tree != "") ||
		v.Source >= 0 && (v.Source >= len(s.Trees) || s.Trees[v.Source].Spec.RunID != a.Tree || v.Commit == "") {
		return TaskResult{}, errors.New("published result does not match attempt")
	}
	return v, nil
}

// ValidatePublications checks the immutable publication separately from
// the current cache. Revoked versions are never promoted back into Results.
func (r *Run) ValidatePublications(ctx context.Context) error {
	s := &r.Record
	last := map[string]int{}
	for i := range s.Attempts {
		a := &s.Attempts[i]
		if a.Revision == s.Revision && !a.Blocked {
			last[a.Task] = i
		}
	}
	for _, task := range s.Plan.Tasks {
		id := task.ID
		i, ok := last[id]
		if !ok {
			continue
		}
		a := &s.Attempts[i]
		fail := func(err error) error {
			r.failRecovery(id, "publication_integrity", err.Error())
			return err
		}
		if a.ID != i+1 {
			return fail(errors.New("attempt identity mismatch"))
		}
		if a.Disposition == "retry" {
			if !a.ReplaySafe || s.Pending[id].RetryOf != a.ID || s.Pending[id].Retry == "" {
				return fail(errors.New("missing retry authorization"))
			}
			continue
		}
		if a.Disposition != "published" {
			continue
		}
		published, err := s.publication(a)
		if err != nil {
			return fail(err)
		}
		if _, pending := s.Pending[id]; pending || slices.Contains(s.Invalidated, id) {
			continue
		}
		res, ok := s.Results[id]
		if !ok || res.Version < published.Version || res.Version != len(s.Versions[id]) || Fingerprint(res) != Fingerprint(s.Versions[id][res.Version-1]) {
			return fail(errors.New("missing or stale published result"))
		}
		if res.Version != published.Version && !r.derivedResult(id, published, res) {
			return fail(errors.New("unrelated version replaced published result"))
		}
		if err = r.Confirm(ctx, res); err != nil {
			return fail(err)
		}
	}
	return nil
}

// Only an integrated delta or a confirmed retention can supersede a
// Builder's version without another dispatch in this graph.
func (r *Run) derivedResult(id string, original, current TaskResult) bool {
	s := &r.Record
	if original.Source < 0 || current.Source < 0 || current.Source >= len(s.Trees) || current.Source == original.Source {
		return false
	}
	tree := s.Trees[current.Source]
	if tree.BoundGraph != s.Revision || tree.BoundTask != id {
		return false
	}
	if rec := r.findRetention(current.RetentionID); rec != nil && rec.Disposition == "confirmed" &&
		rec.Task == id && rec.Revision == s.Revision && rec.CandidateSource == current.Source &&
		rec.CandidateCommit == current.Commit && rec.CandidateKey == current.Key {
		return true
	}
	if current.Key != original.Key || Fingerprint(current.Artifacts) != Fingerprint(original.Artifacts) {
		return false
	}
	if current.Body == nil || original.Body == nil {
		return current.Body == original.Body
	}
	if current.Body.Graph != s.Revision || current.Body.Node != id || current.Body.Version != current.Version {
		return false
	}
	before, err := r.Store.LoadResult(s.ID, *original.Body)
	if err != nil {
		return false
	}
	after, err := r.Store.LoadResult(s.ID, *current.Body)
	return err == nil && Fingerprint(before) == Fingerprint(after)
}
