package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

// Backup publishes a validated, standalone snapshot of an existing Rollops
// database. Committed WAL changes are included. An existing destination is
// preserved, even when multiple backups attempt to publish to the same path.
func Backup(ctx context.Context, source, destination string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return fmt.Errorf("backup source: %w", err)
	}
	destination, err = filepath.Abs(destination)
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil {
		return fmt.Errorf("backup destination directory: %w", err)
	}
	destination = filepath.Join(dir, filepath.Base(destination))
	switch destination {
	case source, source + "-wal", source + "-shm", source + "-journal":
		return errors.New("backup destination must differ from the source database and its sidecars")
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return fmt.Errorf("backup destination: %w", err)
	}
	work, err := os.MkdirTemp(dir, ".rollops-backup-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	staged := filepath.Join(work, "snapshot.db")
	if err := createOnlineSnapshot(ctx, source, staged); err != nil {
		return err
	}
	if err := validateSnapshot(ctx, staged); err != nil {
		return fmt.Errorf("validate backup: %w", err)
	}
	if err := publishSnapshot(ctx, staged, destination); err != nil {
		return fmt.Errorf("publish backup: %w", err)
	}
	// Persist the directory entry along with the already-synced snapshot.
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

func createOnlineSnapshot(ctx context.Context, source, staged string) error {
	dsn := (&url.URL{
		Scheme: "file", Path: source, RawQuery: "mode=ro&_pragma=busy_timeout(5000)",
	}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	// SQLite reads one consistent transaction, including committed WAL pages.
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", staged); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("create SQLite backup: %w", err)
	}
	return db.Close()
}
