package orchestration

import (
	"errors"
	"slices"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Unresolved returns the first attempt requiring an explicit host decision.
// Absence of an attempt is pending. A persisted attempt without a disposition
// is running, even when a separate usage record has already been written.
func (s *PlanState) Unresolved() *TaskAttempt {
	for i := range s.Attempts {
		a := &s.Attempts[i]
		if a.Revision != s.Revision || a.Resolution != "" {
			continue
		}
		if a.Finished.IsZero() {
			return a
		}
		switch a.Disposition {
		case "exhausted":
			if s.Status == workflow.StatusMaxStepsExceeded {
				continue
			}
		case "retry":
			// Earlier schema 17 writers authorized retry from the fault
			// category alone. Only an unspent request can still replay it.
			if a.ReplaySafe || s.Pending[a.Task].Retry == "" || slices.ContainsFunc(s.Attempts[i+1:], func(later TaskAttempt) bool {
				return later.Revision == a.Revision && later.Task == a.Task
			}) {
				continue
			}
		case "published":
			if _, err := s.publication(a); err == nil {
				continue
			}
		case "paused", "challenge", "superseded", "not_started":
			continue
		case "":
			// Pre-P8 schema 17. Require positive publication evidence, never just
			// a finish time. Old failures have no durable retry authorization.
			if a.Blocked {
				continue
			}
			if a.Step == "" && a.Error == "" && a.Binding != "" {
				confirmed := false
				for _, v := range s.Versions[a.Task] {
					if v.Key == a.Binding && v.Commit == a.Commit && (v.Commit != "" || v.Body != nil) {
						confirmed = true
						break
					}
				}
				if confirmed {
					continue
				}
			}
		}
		return a
	}
	return nil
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
	bound := map[string]string{}
	for _, a := range s.Attempts {
		if a.Charge != "" {
			bound[a.Charge] = a.Step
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
