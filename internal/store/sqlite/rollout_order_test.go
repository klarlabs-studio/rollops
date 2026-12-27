package sqlite

import (
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

// The rollout lists are newest first, and callers take the first rollout of a
// target as its current one: drift, the fleet view, the prior manifest and
// rolling back the latest rollout. Updated times were sorted as RFC3339Nano
// text, which trims trailing zeros, so within one second "…01.5Z" sorted
// after the later "…01.55Z", and a whole second after every fraction of it.
func TestTheRolloutListsAreNewestFirstWithinASecond(t *testing.T) {
	berlin := time.FixedZone("CET", 3600)
	base := time.Date(2026, 12, 27, 12, 0, 1, 0, time.UTC)
	for name, tt := range map[string]struct{ older, newer time.Time }{
		"fewer fraction digits first":    {base.Add(500 * time.Millisecond), base.Add(550 * time.Millisecond)},
		"a whole second, then later":     {base, base.Add(time.Millisecond)},
		"an older write in another zone": {base.Add(time.Hour).In(berlin), base.Add(time.Hour + time.Second)},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "rollops.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			ctx := t.Context()
			for _, r := range []rollout.Rollout{
				{ID: "older", TargetRef: "shop/prod/app", Phase: rollout.PhasePromoted, CreatedAt: tt.older, UpdatedAt: tt.older},
				{ID: "newer", TargetRef: "shop/prod/app", Phase: rollout.PhaseVerifying, CreatedAt: tt.newer, UpdatedAt: tt.newer},
			} {
				if err := s.SaveRollout(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			all, err := s.ListRollouts(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			latest, err := s.LatestRollouts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(all) != 2 || all[0].ID != "newer" || len(latest) != 1 || latest[0].ID != "newer" {
				t.Fatalf("ListRollouts starts with %s, LatestRollouts = %v; want the newer rollout first in both", all[0].ID, ids(latest))
			}
		})
	}
}

func ids(rs []rollout.Rollout) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return out
}

// Rows written before #438 keep the trimmed text until the migration
// rewrites them; afterwards the lists are in time order for them as well,
// and the instants are unchanged.
func TestTheMigrationMakesExistingRolloutTimesSortable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	older := time.Date(2026, 12, 27, 12, 0, 1, 500_000_000, time.UTC)
	newer := older.Add(50 * time.Millisecond)
	for _, r := range []rollout.Rollout{
		{ID: "older", TargetRef: "shop/prod/app", Phase: rollout.PhasePromoted, CreatedAt: older, UpdatedAt: older},
		{ID: "newer", TargetRef: "shop/prod/app", Phase: rollout.PhaseVerifying, CreatedAt: newer, UpdatedAt: newer},
	} {
		if err := s.SaveRollout(ctx, r); err != nil {
			t.Fatal(err)
		}
		// As a store before #438 wrote it.
		old := r.UpdatedAt.Format(time.RFC3339Nano)
		if _, err := s.db.ExecContext(ctx, `UPDATE rollouts SET created_at = ?, updated_at = ? WHERE id = ?`, old, old, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 36`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	all, err := s.ListRollouts(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if all[0].ID != "newer" || !all[0].UpdatedAt.Equal(newer) || !all[1].UpdatedAt.Equal(older) || !all[1].CreatedAt.Equal(older) {
		t.Fatalf("after the migration the list is %v at %v, %v; want newer first with its instants unchanged",
			ids(all), all[0].UpdatedAt, all[1].UpdatedAt)
	}
}
