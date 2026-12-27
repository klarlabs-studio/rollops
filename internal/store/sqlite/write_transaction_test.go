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
	// Each worker marks its read once, also when it fails before reading,
	// so waiting for both marks cannot hang.
	var reads sync.WaitGroup
	reads.Add(2)
	proceed := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range []string{"first", "second"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var once sync.Once
			markRead := func() { once.Do(reads.Done) }
			defer markRead()
			errs[i] = s.WithinTransaction(ctx, func(ctx context.Context) error {
				var n int
				if err := s.conn(ctx).QueryRowContext(ctx, `SELECT count(*) FROM rollouts`).Scan(&n); err != nil {
					return err
				}
				markRead()
				select {
				case <-proceed:
				case <-time.After(2 * time.Second):
				}
				now := time.Now().UTC()
				return s.SaveRollout(ctx, rollout.Rollout{ID: id, TargetRef: "shop/prod/" + id, Phase: rollout.PhasePending, CreatedAt: now, UpdatedAt: now})
			})
		}()
	}
	reads.Wait()
	close(proceed)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("transaction %d: %v", i, err)
		}
	}
}
