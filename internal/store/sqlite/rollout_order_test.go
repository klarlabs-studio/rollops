package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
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

// A row whose time does not parse must not keep the store from opening
// after an upgrade: the migration leaves it as it is, rewrites the others,
// and says how many it left, once.
func TestTheMigrationLeavesARowItCannotParseAndSaysSo(t *testing.T) {
	var said strings.Builder
	previous := migrationLog
	migrationLog = &said
	t.Cleanup(func() { migrationLog = previous })

	path := filepath.Join(t.TempDir(), "rollops.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	when := time.Date(2026, 12, 27, 12, 0, 1, 500_000_000, time.UTC)
	for _, id := range []string{"readable", "damaged"} {
		if err := s.SaveRollout(ctx, rollout.Rollout{ID: id, TargetRef: "shop/prod/" + id, Phase: rollout.PhasePromoted, CreatedAt: when, UpdatedAt: when}); err != nil {
			t.Fatal(err)
		}
	}
	old := when.Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `UPDATE rollouts SET created_at = ?, updated_at = ?`, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE rollouts SET updated_at = 'yesterday' WHERE id = 'damaged'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 36`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("a row with an unreadable time kept the store from opening: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	texts := map[string]string{}
	rows, err := s.db.QueryContext(ctx, `SELECT id, updated_at FROM rollouts`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, text string
		if err := rows.Scan(&id, &text); err != nil {
			t.Fatal(err)
		}
		texts[id] = text
	}
	_ = rows.Close()
	if texts["damaged"] != "yesterday" || texts["readable"] != sortableTime(when) {
		t.Fatalf("rows after the migration = %v; want the damaged one as it was and the other rewritten", texts)
	}
	// The copy before the migration (#444) has its own line.
	if got := said.String(); strings.Count(got, "rollout row") != 1 || !strings.Contains(got, "1 rollout row") {
		t.Fatalf("the migration said %q, want one line counting one row", got)
	}
}

// A new installation: a store opened on an empty path reaches the latest
// schema and lists rollouts in time order.
func TestANewEmptyStoreOpensAtTheLatestSchema(t *testing.T) {
	s, err := OpenChecked(t.Context(), filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatalf("a new store does not open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	applied := appliedVersions(t, s.db)
	if last, want := applied[len(applied)-1], domainMigrations[len(domainMigrations)-1].version; last != want {
		t.Fatalf("a new store is at schema %d, want %d", last, want)
	}
	assertNewestFirst(t, s)
}

// The oldest store this version upgrades: the legacy schema alone, with
// rollouts written in the trimmed form.
func TestTheOldestSupportedStoreUpgradesToSortableTimes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	older := time.Date(2026, 12, 27, 12, 0, 1, 500_000_000, time.UTC)
	newer := older.Add(50 * time.Millisecond)
	err = func() error {
		defer func() { _ = db.Close() }()
		if err := applyLegacySchema(t.Context(), db); err != nil {
			return err
		}
		legacy := &Store{db: db}
		for id, at := range map[string]time.Time{"older": older, "newer": newer} {
			if err := legacy.SaveRollout(t.Context(), rollout.Rollout{ID: id, TargetRef: "shop/prod/app", Phase: rollout.PhasePromoted, CreatedAt: at, UpdatedAt: at}); err != nil {
				return err
			}
			trimmed := at.Format(time.RFC3339Nano)
			if _, err := db.Exec(`UPDATE rollouts SET created_at = ?, updated_at = ? WHERE id = ?`, trimmed, trimmed, id); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		t.Fatal(err)
	}

	s, err := OpenChecked(t.Context(), path)
	if err != nil {
		t.Fatalf("the oldest supported store does not upgrade: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var text string
	if err := s.db.QueryRow(`SELECT updated_at FROM rollouts WHERE id = 'older'`).Scan(&text); err != nil || text != sortableTime(older) {
		t.Fatalf("an upgraded rollout time reads %q (%v), want %q", text, err, sortableTime(older))
	}
	all, err := s.ListRollouts(t.Context(), 0)
	if err != nil || len(all) != 2 || all[0].ID != "newer" {
		t.Fatalf("after the upgrade the list is %v (%v), want newer first", ids(all), err)
	}
}

func assertNewestFirst(t *testing.T, s *Store) {
	t.Helper()
	at := time.Date(2026, 12, 27, 12, 0, 1, 500_000_000, time.UTC)
	for i, id := range []string{"older", "newer"} {
		when := at.Add(time.Duration(i) * 50 * time.Millisecond)
		if err := s.SaveRollout(t.Context(), rollout.Rollout{ID: id, TargetRef: "shop/prod/app", Phase: rollout.PhasePromoted, CreatedAt: when, UpdatedAt: when}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.ListRollouts(t.Context(), 0)
	if err != nil || len(all) != 2 || all[0].ID != "newer" {
		t.Fatalf("the list is %v (%v), want newer first", ids(all), err)
	}
}
