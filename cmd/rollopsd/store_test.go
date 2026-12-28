package main

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/store/sqlite"
)

func TestStartupStoreRecoveryRequiresOptInAndStillFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		optIn   bool
		attempt bool
	}{
		{name: "default"},
		{name: "enabled", optIn: true, attempt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "rollops.db")
			if err := os.WriteFile(path, bytes.Repeat([]byte("invalid "), 512), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir) // Exercise a failed recovery without relying on sqlite3.
			db, err := openStartupStore(t.Context(), path, tc.optIn)
			if db != nil || !errors.Is(err, sqlite.ErrCorruptStore) {
				t.Fatalf("openStartupStore = %v, %v, want corruption error", db, err)
			}
			if got := strings.Contains(err.Error(), "extract SQLite recovery SQL"); got != tc.attempt {
				t.Fatalf("recovery attempted = %t, want %t (%v)", got, tc.attempt, err)
			}
		})
	}
}

func TestStartupStoreDoesNotSalvageAnIOError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	db, err := openStartupStore(t.Context(), filepath.Join(dir, "missing", "rollops.db"), true)
	if db != nil || err == nil || errors.Is(err, sqlite.ErrCorruptStore) || strings.Contains(err.Error(), "recovery") {
		t.Fatalf("openStartupStore = %v, %v, want an open error without recovery", db, err)
	}
}

func TestRunBackupDoesNotStartDaemon(t *testing.T) {
	source := filepath.Join(t.TempDir(), "live.db")
	destination := filepath.Join(t.TempDir(), "backup.db")
	t.Setenv("ROLLOPS_DB", source)
	t.Setenv("ROLLOPS_ADDR", "invalid")
	db, err := sqlite.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := run([]string{"backup", destination}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(destination); err != nil {
		t.Fatal(err)
	}
}

func TestRunRequiresOriginalScheduleDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	t.Setenv("ROLLOPS_DB", path)
	t.Setenv("ROLLOPS_ADDR", "127.0.0.1:0") // the listener binds first (#446); the store must still refuse
	t.Setenv("ROLLOPS_GRPC_ADDR", "")
	t.Setenv("ROLLOPS_MCP_ADDR", "")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
		CREATE TABLE rollouts (id TEXT, target_ref TEXT, phase TEXT);
		CREATE TABLE schedules (id TEXT, target_ref TEXT, due_at TEXT, manifest TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(t.Context(), `INSERT INTO schedules (id, target_ref, due_at, manifest)
		VALUES ('sch-upgrade', 'project/prod/app', '2027-01-02T03:04:05Z', 'saved manifest')`); err != nil {
		t.Fatal(err)
	}

	if err := run(nil); err == nil || !strings.Contains(err.Error(), "rollops migrate state") {
		t.Fatalf("run = %v, want the v1 schedule migration diagnostic", err)
	}
	var migrated bool
	if err := raw.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'schema_migrations')`).Scan(&migrated); err != nil || migrated {
		t.Fatalf("startup migrated the blocked database: %t, %v", migrated, err)
	}
	inventory, err := sqlite.InspectV1Cutover(t.Context(), path)
	if err != nil || len(inventory.QueuedSchedules) != 1 || inventory.QueuedSchedules[0].ID != "sch-upgrade" {
		t.Fatalf("startup changed original queue: %+v, %v", inventory, err)
	}
}

func TestRunRequiresOriginalRolloutDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	t.Setenv("ROLLOPS_DB", path)
	t.Setenv("ROLLOPS_ADDR", "127.0.0.1:0") // the listener binds first (#446); the store must still refuse
	t.Setenv("ROLLOPS_GRPC_ADDR", "")
	t.Setenv("ROLLOPS_MCP_ADDR", "")
	t.Setenv("ROLLOPS_WATCH", "")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_, err = raw.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
		CREATE TABLE rollouts (id TEXT, target_ref TEXT, phase TEXT);
		INSERT INTO rollouts VALUES ('ro-pending', 'project/prod/app', 'awaiting-approval')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(nil); err == nil || !strings.Contains(err.Error(), "rollops migrate state") {
		t.Fatalf("run = %v, want the v1 rollout migration diagnostic", err)
	}
	var migrated bool
	if err := raw.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'schema_migrations')`).Scan(&migrated); err != nil || migrated {
		t.Fatalf("startup migrated the blocked database: %t, %v", migrated, err)
	}
	var phase string
	if err := raw.QueryRowContext(t.Context(), `SELECT phase FROM rollouts WHERE id = 'ro-pending'`).Scan(&phase); err != nil || phase != "awaiting-approval" {
		t.Fatalf("original rollout phase = %q, %v", phase, err)
	}
}

// A misspelled ROLLOPS_MIGRATION_BACKUP stops the start before the store is
// opened: only "off" skips the copy before a migration (#444).
func TestAMisspelledMigrationBackupSettingStopsTheStart(t *testing.T) {
	store, workdir := untouched(t)
	t.Setenv("ROLLOPS_MIGRATION_BACKUP", "of")
	err := run(nil)
	if err == nil || !strings.Contains(err.Error(), "ROLLOPS_MIGRATION_BACKUP") {
		t.Fatalf("run = %v, want the setting refused", err)
	}
	assertAbsent(t, store, workdir)
}
