package sqlite

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/rollout"
)

func TestStageRecoveryPreservesRolloutAndHistory(t *testing.T) {
	requireRecoveryCLI(t)
	path := filepath.Join(t.TempDir(), "rollops.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	saved := sampleRollout("recover-me", rollout.PhasePromoted)
	if err := db.SaveRollout(t.Context(), saved); err != nil {
		t.Fatal(err)
	}
	var page, pageSize int64
	if err := db.db.QueryRow("SELECT rootpage FROM sqlite_schema WHERE name='idx_rollouts_target'").Scan(&page); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Damage an index page while leaving the underlying rollout and history intact.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteAt([]byte{0}, (page-1)*pageSize)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if _, err := OpenChecked(t.Context(), path); !errors.Is(err, ErrCorruptStore) {
		t.Fatalf("OpenChecked error = %v, want ErrCorruptStore", err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	candidate, err := StageRecovery(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenChecked(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recovered.Close() }()
	if _, err := recovered.LoadRollout(t.Context(), saved.ID); err != nil {
		t.Fatalf("rollout was not salvaged: %v", err)
	}
	var history int
	if err := recovered.db.QueryRow("SELECT count(*) FROM history WHERE rollout_id = ?", saved.ID).Scan(&history); err != nil || history != 1 {
		t.Fatalf("recovered history count = %d, error = %v", history, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatalf("source changed during recovery: %v", err)
	}
	if _, err := StageRecovery(t.Context(), path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second recovery error = %v, want existing candidate", err)
	}
}

func TestStageRecoveryIncludesCommittedWAL(t *testing.T) {
	requireRecoveryCLI(t)
	path := filepath.Join(t.TempDir(), "writer.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	saved := sampleRollout("in-wal", rollout.PhasePromoted)
	if err := db.SaveRollout(t.Context(), saved); err != nil {
		t.Fatal(err)
	}

	// Build an offline fixture with committed data that has not been checkpointed.
	snapshot := filepath.Join(t.TempDir(), "rollops.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(snapshot+suffix, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	candidate, err := StageRecovery(t.Context(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenChecked(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recovered.Close() }()
	if _, err := recovered.LoadRollout(t.Context(), saved.ID); err != nil {
		t.Fatalf("committed WAL rollout was not salvaged: %v", err)
	}
}

func TestStageRecoveryDoesNotPublishIncompleteDatabase(t *testing.T) {
	requireRecoveryCLI(t)
	path := filepath.Join(t.TempDir(), "rollops.db")
	if output, err := exec.Command("sqlite3", "-batch", "-init", os.DevNull, path, "CREATE TABLE unrelated(id);").CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v: %s", err, output)
	}
	if candidate, err := StageRecovery(t.Context(), path); err == nil || candidate != "" {
		t.Fatalf("StageRecovery = %q, %v, want no candidate", candidate, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("failed recovery left files behind: %v, %v", entries, err)
	}
}

func TestOpenCheckedClassifiesNonDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollops.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte("invalid "), 512), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenChecked(t.Context(), path); !errors.Is(err, ErrCorruptStore) {
		t.Fatalf("OpenChecked error = %v, want ErrCorruptStore", err)
	}
}

func requireRecoveryCLI(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "probe.db")
	if err := exec.Command("sqlite3", "-batch", "-init", os.DevNull, path, "CREATE TABLE probe(id INTEGER PRIMARY KEY AUTOINCREMENT); INSERT INTO probe DEFAULT VALUES;").Run(); err != nil {
		t.Skipf("sqlite3 unavailable: %v", err)
	}
	cmd := exec.Command("sqlite3", "-batch", "-bail", "-safe", "-init", os.DevNull, path, ".recover --ignore-freelist")
	recovery, err := cmd.Output()
	if err != nil {
		t.Skipf("sqlite3 recovery unavailable: %v", err)
	}
	// Older recovery implementations can extract a database but emit SQL that
	// fails to restore sqlite_sequence. Rollops history uses AUTOINCREMENT.
	restored := filepath.Join(t.TempDir(), "probe-recovered.db")
	importCmd := exec.Command("sqlite3", "-batch", "-bail", "-safe", "-init", os.DevNull, restored)
	importCmd.Stdin = bytes.NewReader(recovery)
	if output, err := importCmd.CombinedOutput(); err != nil {
		t.Skipf("sqlite3 recovery cannot restore AUTOINCREMENT tables: %v: %s", err, output)
	}
}
