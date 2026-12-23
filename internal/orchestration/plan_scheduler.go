package orchestration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// The run lock protects slot reservations, receipt publication and Git ref
// writes. Builders release it during execution. Verification holds it because
// its integrity snapshot covers all refs of the shared repository.
type planScheduler struct {
	*Run
	ctx        context.Context
	changed    *sync.Cond
	graphs     sync.WaitGroup
	generation int
	active     map[string]bool
	counts     map[string]int
	failure    error
}

func (r *Run) Advance(ctx context.Context) error {
	s := &r.Record
	for {
		if len(s.Waiting) > 0 || s.Interrupt != nil || s.Status != workflow.StatusRunning {
			return errors.New("unconsumed plan interrupt")
		}
		r.settling = false
		err := r.pass(ctx)
		if r.saveErr != nil {
			return r.saveErr
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			if r.settling {
				// Cancellation must stop dispatch immediately. Once all worker
				// callbacks have returned, allow only bounded evidence collection
				// and worktree recovery, without authorizing a retry.
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				recoveryErr := r.settle(cleanup, true)
				cancel()
				return errors.Join(err, ctx.Err(), recoveryErr)
			}
			return errors.Join(err, ctx.Err())
		}
		if !r.settling {
			return err
		}
		if e := r.settle(ctx, false); e != nil {
			return errors.Join(err, e)
		}
		if err != nil || s.Status != workflow.StatusRunning {
			return err
		}
		if s.Backoff > 0 && slices.ContainsFunc(s.Attempts, func(a TaskAttempt) bool {
			return a.Revision == s.Revision && s.Pending[a.Task].RetryOf == a.ID && a.Fault == workflow.FaultEnvTransient
		}) {
			select {
			case <-time.After(s.Backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (r *Run) pass(ctx context.Context) error {
	q := &planScheduler{Run: r, ctx: ctx, changed: sync.NewCond(&r.mu), active: map[string]bool{}, counts: map[string]int{}}
	s := &r.Record
	if a := s.Unresolved(); a != nil {
		return fmt.Errorf("unresolved attempt %d blocks dispatch", a.ID)
	}
	if len(s.Nodes) > 0 {
		s.Schedule = append(s.Schedule, s.Nodes)
	}
	s.Nodes = map[string]*TaskStatus{}
	for _, t := range s.Plan.Tasks {
		s.Nodes[t.ID] = &TaskStatus{State: "waiting"}
	}
	q.refresh()
	// Wake waiters even when the graph is canceled between callbacks.
	stop := context.AfterFunc(ctx, func() { r.mu.Lock(); q.changed.Broadcast(); r.mu.Unlock() })
	defer stop()
	if err := r.Save(); err != nil {
		return err
	}
	q.startGraph()
	q.graphs.Wait()
	if q.failure != nil || ctx.Err() != nil {
		return errors.Join(q.failure, ctx.Err())
	}
	for _, n := range s.Nodes {
		if n.State == "canceled" {
			return context.Canceled
		}
	}
	if s.Status == workflow.StatusMaxStepsExceeded {
		return nil
	}
	if r.settling {
		return nil
	}
	if s.Status == workflow.StatusRunning {
		return r.deliver(ctx)
	}
	return nil
}

// A failed verifier starts a new eager pass immediately. Old callbacks that
// have not started retire. Running work keeps its slot until its receipt is
// saved. Unaffected nodes share their status across passes and run only once.
func (q *planScheduler) startGraph() {
	q.generation++
	generation := q.generation
	q.graphs.Go(func() {
		err := RunTaskGraph(context.WithoutCancel(q.ctx), q.Record.Plan, q.DAG, func(ctx context.Context, id string, in Inputs) Publication {
			return q.run(q.ctx, id, generation, in)
		}, func(id string) {
			q.mu.Lock()
			defer q.mu.Unlock()
			if generation == q.generation {
				q.Record.Nodes[id].Observed = true
			}
		})
		if err != nil {
			q.mu.Lock()
			q.failure = errors.Join(q.failure, err)
			q.changed.Broadcast()
			q.mu.Unlock()
		}
	})
}

func (q *planScheduler) invalidate(verifier string) {
	s := &q.Record
	prior := map[string]*TaskStatus{}
	for target, request := range s.Pending {
		if request.Mode != workflow.ExecutionModeVerifyRework || !q.DAG.Ancestors[verifier][target] {
			continue
		}
		for id, n := range s.Nodes {
			if prior[id] != nil || (id != target && !q.DAG.Ancestors[id][target]) {
				continue
			}
			if id != target && s.Results[id].PendingRevalidation {
				q.RevokePendingRetention(id, "upstream_verify_failed")
				delete(s.Results, id)
			}
			prior[id] = n
			s.Nodes[id] = &TaskStatus{State: "waiting"}
		}
	}
	s.Schedule = append(s.Schedule, prior)
}

func (q *planScheduler) stopped() bool {
	return q.settling || q.saveErr != nil || q.failure != nil || q.ctx.Err() != nil || q.Record.Status != workflow.StatusRunning
}

// Reserve available slots in declaration order. A saturated executor never
// consumes a global slot. Publish wait reasons even before Eino delivers the
// last completion signal.
func (q *planScheduler) refresh() {
	s := &q.Record
	free, reserved := s.Plan.MaxParallel-len(q.active), maps.Clone(q.counts)
	for _, t := range s.Plan.Tasks {
		n := s.Nodes[t.ID]
		if !n.Started.IsZero() {
			continue
		}
		n.BlockedBy = nil
		for _, dep := range t.Depends {
			depState := s.Nodes[dep].State
			allowCandidate := depState == "pending_revalidation" && (t.Kind == "join" || t.Role == "verifier")
			if depState != "completed" && !allowCandidate {
				n.BlockedBy = append(n.BlockedBy, dep)
			}
		}
		if len(n.BlockedBy) > 0 {
			n.Wait = "dependencies"
			continue
		}
		if n.Ready.IsZero() {
			n.Ready = time.Now().UTC()
		}
		n.State, n.Wait = "ready", ""
		name := s.Bindings[t.ID].Executor
		switch {
		case q.stopped():
			n.Wait = "run_stopped"
		case q.active[t.ID]:
			n.Wait = "previous_attempt"
		case free == 0:
			n.Wait = "max_parallel"
		case s.Plan.ExecutorLimits[name] > 0 && reserved[name] >= s.Plan.ExecutorLimits[name]:
			n.Wait = "executor_limit"
		default:
			free--
			reserved[name]++
		}
	}
}

func (q *planScheduler) run(ctx context.Context, id string, generation int, in Inputs) (pub Publication) {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := &q.Record
	n := s.Nodes[id]
	defer func() {
		if generation == q.generation && s.Nodes[id] == n {
			res := s.Results[id]
			pub = Publication{Version: res.Version, Commit: res.Commit, State: n.State}
		}
	}()
	for dep, edge := range in {
		res := s.Results[dep]
		if generation == q.generation && (res.Version != edge.Version || res.Commit != edge.Commit) {
			q.failure = fmt.Errorf("stale dependency %s", dep)
			q.changed.Broadcast()
			return
		}
	}
	for {
		if generation != q.generation || q.stopped() || n.State == "completed" || n.State == "pending_revalidation" {
			return
		}
		if n.State == "ready" && n.Wait == "" {
			break
		}
		q.changed.Wait()
	}
	task := q.DAG.Tasks[id]
	name := s.Bindings[id].Executor
	q.active[id] = true
	q.counts[name]++
	n.State, n.Started = "running", time.Now().UTC()
	if task.Role == "verifier" {
		n.State = "verifying"
	}
	q.refresh()
	if task.Role == "verifier" {
		for _, other := range s.Nodes {
			if other.State == "ready" && other.Wait == "" {
				other.Wait = "git_refs"
			}
		}
	}
	err := q.Save()
	var retry bool
	if err == nil {
		retry, err = q.visit(ctx, task, n, generation)
	}
	delete(q.active, id)
	q.counts[name]--
	n.Finished = time.Now().UTC()
	switch {
	case errors.Is(err, context.Canceled):
		n.State = "canceled"
	case err != nil:
		n.State = "failed"
		q.failure = errors.Join(q.failure, fmt.Errorf("%s: %w", id, err))
	case retry:
		n.State = "failed"
		if task.Role == "verifier" && !q.stopped() {
			q.invalidate(id)
			q.startGraph()
		}
	case q.settling && slices.ContainsFunc(s.Attempts, func(a TaskAttempt) bool { return a.Task == id && a.Revision == s.Revision && a.Disposition == "halt" }):
		n.State = "failed"
	case s.Status == workflow.StatusMaxStepsExceeded && s.Error != nil && s.Error.Node == id:
		n.State, n.Wait = "failed", ""
	case s.Interrupt != nil && s.Interrupt.Task == id:
		n.State, n.Wait = "waiting", s.Interrupt.Kind
	case s.Nodes[id] != n:
		n.State, n.Wait = "waiting", "superseded"
	case s.Results[id].PendingRevalidation:
		n.State = "pending_revalidation"
		if s.Status != workflow.StatusRunning {
			n.Wait = "run_stopped"
		}
	case s.Status != workflow.StatusRunning && (s.Results[id].Key == "" || s.Pending[id].Mode != ""):
		n.State, n.Wait = "waiting", "run_stopped"
	default:
		n.State = "completed"
	}
	q.refresh()
	if err := q.Save(); err != nil {
		q.failure = errors.Join(q.failure, err)
	}
	q.changed.Broadcast()
	return
}
