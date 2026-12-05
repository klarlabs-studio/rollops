package sqlite

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

func TestInspectV1CutoverReadsOriginalStateWithoutUpgrading(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy # state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("PRAGMA journal_mode=WAL")
	exec(migration0001)
	due := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, row := range []struct {
		id    string
		phase rollout.Phase
	}{
		{"ro-paused", rollout.PhasePaused}, {"ro-review", rollout.PhaseAwaitingApproval},
		{"ro-failed", rollout.PhaseFailed}, {"ro-promoted", rollout.PhasePromoted},
		{"pln_01a24841-39ad-7271-a7bb-90f224d78fde", rollout.PhaseDeploying},
	} {
		exec(`INSERT INTO rollouts (id, target_ref, phase, strategy, manifest, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			row.id, "acme/prod/web", row.phase, "canary", "never read this manifest", due.Format(timeFormat), due.Format(timeFormat))
	}
	exec(`INSERT INTO schedules (id, target_ref, due_at, manifest) VALUES (?, ?, ?, ?)`,
		"sch-1", "acme/prod/web", due.Format(timeFormat), "never read this manifest")

	report, err := InspectV1Cutover(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if report.ExecutionReady || len(report.ActiveRollouts) != 2 || report.ActiveRollouts[0].ID != "ro-paused" ||
		report.ActiveRollouts[1].Phase != rollout.PhaseAwaitingApproval || report.OriginalRollouts != 4 {
		t.Fatalf("rollout inventory = %+v", report)
	}
	if len(report.QueuedSchedules) != 1 || report.QueuedSchedules[0].ID != "sch-1" || !report.QueuedSchedules[0].DueAt.Equal(due) {
		t.Fatalf("schedule inventory = %+v", report.QueuedSchedules)
	}
	var versions int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name = 'schema_migrations'`).Scan(&versions); err != nil || versions != 0 {
		t.Fatalf("inspection changed the original schema: %d, %v", versions, err)
	}

	exec(`UPDATE rollouts SET phase = 'rolled-back' WHERE id = 'ro-paused'`)
	exec(`UPDATE rollouts SET phase = 'cancelled' WHERE id = 'ro-review'`)
	exec(`DELETE FROM schedules WHERE id = 'sch-1'`)
	report, err = InspectV1Cutover(ctx, path)
	if err != nil || !report.ExecutionReady || report.OriginalRollouts != 4 || len(report.ActiveRollouts) != 0 || len(report.QueuedSchedules) != 0 {
		t.Fatalf("drained inventory = %+v, %v", report, err)
	}
}

func TestInspectV1CutoverDoesNotCreateAMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	if _, err := InspectV1Cutover(t.Context(), path); err == nil {
		t.Fatal("inspection succeeded for an absent database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection left a file at the missing path: %v", err)
	}
}
