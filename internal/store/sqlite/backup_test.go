package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/rollout"
)

func TestBackupRestoresCommittedWALAndHistory(t *testing.T) {
	source := filepath.Join(t.TempDir(), "writer.db")
	db, err := Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	saved := sampleRollout("saved-in-wal", rollout.PhaseDeploying)
	if err := db.SaveRollout(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	saved.Phase = rollout.PhasePromoted
	if err := db.SaveRollout(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	if wal, err := os.Stat(source + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("want committed WAL before backup, got %v, %v", wal, err)
	}

	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := Backup(t.Context(), source, backup); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(backup); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("want private backup, got %v, %v", info, err)
	}
	if err := db.SaveRollout(t.Context(), sampleRollout("after-backup", rollout.PhasePromoted)); err != nil {
		t.Fatal(err)
	}
	if err := Backup(t.Context(), source, backup); !errors.Is(err, os.ErrExist) {
		t.Fatalf("want existing backup preserved, got %v", err)
	}

	restore := filepath.Join(t.TempDir(), "restored.db")
	if err := copyRecoveryFile(t.Context(), backup, restore); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenChecked(t.Context(), restore)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	got, err := restored.LoadRollout(t.Context(), saved.ID)
	if err != nil || got.Phase != rollout.PhasePromoted {
		t.Fatalf("restored rollout phase = %s, error = %v", got.Phase, err)
	}
	history, err := restored.History(t.Context(), saved.TargetRef)
	if err != nil || len(history) != 2 || history[1].Phase != rollout.PhaseDeploying {
		t.Fatalf("restored history = %+v, error = %v", history, err)
	}
}

func TestBackupDoesNotPublishOnFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	invalid := filepath.Join(dir, "invalid.db")
	if err := os.WriteFile(invalid, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "backup.db")
	if err := Backup(t.Context(), missing, destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source error = %v", err)
	}
	if err := Backup(t.Context(), invalid, destination); err == nil {
		t.Fatal("damaged source was backed up")
	}
	if err := Backup(ctx, invalid, destination); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled backup error = %v", err)
	}
	for _, path := range []string{missing, destination} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected file %s: %v", path, err)
		}
	}
}
