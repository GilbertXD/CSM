package orchestration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

var (
	ErrInactiveAttempt = errors.New("no matching active attempt. Check graph_id and active_attempts with csm status --brief")
	ErrCancelPending   = errors.New("cancellation already requested for this attempt. Wait for its owner to record the result")
)

// Only an exact in-flight attempt can be targeted. Its owner reaps children
// and publishes the receipt. A request never edits run.json.
func (r *Run) Cancel(graph int, node string, attempt int) error {
	s := &r.Record
	if s.Schema != storage.StaticSchema || graph != s.Revision || s.Status != workflow.StatusRunning || attempt <= 0 || attempt > len(s.Attempts) {
		return ErrInactiveAttempt
	}
	a := s.Attempts[attempt-1]
	active, err := r.Store.PlanActive(s.ID)
	if err != nil {
		return err
	}
	if !active || a.ID != attempt || a.Task != node || a.Revision != graph || !a.Finished.IsZero() {
		return ErrInactiveAttempt
	}
	file, err := os.OpenFile(filepath.Join(r.Dir, fmt.Sprintf("cancel-%d", attempt)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return ErrCancelPending
	}
	if err != nil {
		return err
	}
	return file.Close()
}

func watchCancel(ctx context.Context, dir string, seq int) (context.Context, func()) {
	child, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(80 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-child.Done():
				return
			case <-tick.C:
				if _, err := os.Lstat(filepath.Join(dir, fmt.Sprintf("cancel-%d", seq))); err == nil {
					stop()
					return
				}
			}
		}
	}()
	return child, func() { stop(); <-done }
}
