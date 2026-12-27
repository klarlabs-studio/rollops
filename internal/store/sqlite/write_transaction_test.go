package sqlite

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

// Two writers that each read before they write, as most service
// transactions do (look up, then record), must both succeed: the second
// waits for the first instead of failing with "database is locked" (#440).
func TestTwoReadThenWriteTransactionsBothCommit(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	read := make(chan struct{}, 2)
	proceed := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range []string{"first", "second"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.WithinTransaction(ctx, func(ctx context.Context) error {
				var n int
				if err := s.conn(ctx).QueryRowContext(ctx, `SELECT count(*) FROM rollouts`).Scan(&n); err != nil {
					return err
				}
				read <- struct{}{}
				select {
				case <-proceed:
				case <-time.After(2 * time.Second):
				}
				now := time.Now().UTC()
				return s.SaveRollout(ctx, rollout.Rollout{ID: id, TargetRef: "shop/prod/" + id, Phase: rollout.PhasePending, CreatedAt: now, UpdatedAt: now})
			})
		}()
	}
	// Release both writers once both have read, or after a while: a worker
	// that failed before its read never signals, and the test must still
	// reach its assertions instead of hanging.
	deadline := time.After(3 * time.Second)
	for range 2 {
		select {
		case <-read:
		case <-deadline:
		}
	}
	close(proceed)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("transaction %d: %v", i, err)
		}
	}
}
