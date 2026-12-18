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

// Only an exact in-flight attempt can be targeted. Its owner reaps children
// and publishes the receipt. A request never edits run.json.
func (r *Run) Cancel(graph int, node string, attempt int) error {
	s := &r.Record
	if s.Schema != storage.StaticSchema || graph != s.Revision || s.Status != workflow.StatusRunning || attempt <= 0 || attempt > len(s.Attempts) {
		return errors.New("no such active attempt")
	}
	a := s.Attempts[attempt-1]
	active, err := r.Store.PlanActive(s.ID)
	if err != nil || !active || a.Task != node || a.Revision != graph || !a.Finished.IsZero() {
		return errors.New("not an active attempt")
	}
	file, err := os.OpenFile(filepath.Join(r.Dir, fmt.Sprintf("cancel-%d", attempt)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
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
