package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

// fillHistory writes rollouts across targets, each saved through its
// phases, until history holds historyRows rows (#353: the drift report runs
// on every watch tick and every dashboard load; history only grows).
func fillHistory(tb testing.TB, s *Store, targets, historyRows int) {
	tb.Helper()
	ctx := context.Background()
	phases := []rollout.Phase{rollout.PhasePending, rollout.PhaseValidating, rollout.PhaseDeploying, rollout.PhaseVerifying, rollout.PhasePromoted}
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.WithinTransaction(ctx, func(ctx context.Context) error {
		for n := 0; n*len(phases) < historyRows; n++ {
			r := rollout.Rollout{
				ID: fmt.Sprintf("ro-%06d", n), TargetRef: fmt.Sprintf("shop/prod/t%03d", n%targets),
				Desired: rollout.Manifest{Kind: "fake", Spec: []byte(`{}`), Checksum: "c"}, CreatedAt: at,
			}
			for _, p := range phases {
				at = at.Add(time.Second)
				r.Phase, r.UpdatedAt = p, at
				if err := s.SaveRollout(ctx, r); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		tb.Fatal(err)
	}
}

// BenchmarkDriftReportSources measures what DriftReport reads from the store
// with 100,000 history rows over 50 targets.
func BenchmarkDriftReportSources(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	fillHistory(b, s, 50, 100_000)
	ctx := context.Background()
	b.ResetTimer()
	for b.Loop() {
		latest, err := s.LatestRollouts(ctx)
		if err != nil || len(latest) != 50 {
			b.Fatalf("latest rollouts: %d, %v", len(latest), err)
		}
		since, err := s.PhaseEnteredAt(ctx, latest)
		if err != nil || len(since) != 50 {
			b.Fatalf("phase entered: %d, %v", len(since), err)
		}
		if _, err := s.WatchObservations(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
