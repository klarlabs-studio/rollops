package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
)

// StageRecovery salvages a stopped store into path+".recovered". It preserves
// the source and never replaces an existing candidate. Stop all writers,
// including any other daemon, before calling it.
func StageRecovery(ctx context.Context, path string) (string, error) {
	source, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	candidate := source + ".recovered"
	if _, err := os.Lstat(candidate); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return "", fmt.Errorf("recovery candidate %q: %w", candidate, err)
	}
	work, err := os.MkdirTemp(filepath.Dir(source), ".rollops-recovery-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(work) }()

	snapshot := filepath.Join(work, "snapshot.db")
	if err := copyRecoveryFile(ctx, source, snapshot); err != nil {
		return "", fmt.Errorf("copy database: %w", err)
	}
	// SQLite rebuilds the transient shared-memory index from the WAL.
	if err := copyRecoveryFile(ctx, source+"-wal", snapshot+"-wal"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("copy database WAL: %w", err)
	}

	sqlFile, err := os.Create(filepath.Join(work, "recovered.sql"))
	if err != nil {
		return "", err
	}
	extract := recoveryCommand(ctx, snapshot, ".recover --ignore-freelist")
	extract.Stdout = sqlFile
	extractErr := extract.Run()
	closeErr := sqlFile.Close()
	if err := errors.Join(extractErr, closeErr); err != nil {
		return "", fmt.Errorf("extract SQLite recovery SQL: %w", err)
	}

	staged := filepath.Join(work, "recovered.db")
	if err := importRecoverySQL(ctx, staged, sqlFile.Name()); err != nil {
		return "", err
	}
	if err := validateSnapshot(ctx, staged); err != nil {
		return "", fmt.Errorf("validate recovery candidate: %w", err)
	}
	if err := publishSnapshot(ctx, staged, candidate); err != nil {
		return "", fmt.Errorf("publish recovery candidate: %w", err)
	}
	return candidate, nil
}

func publishSnapshot(ctx context.Context, staged, destination string) error {
	if err := os.Chmod(staged, 0600); err != nil {
		return err
	}
	file, err := os.Open(staged)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Link publishes the completed file atomically and refuses to overwrite a
	// destination if another process finishes first.
	return os.Link(staged, destination)
}

func recoveryCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	// Recovery SQL can contain data from the database. Discard diagnostics and
	// startup scripts and use SQLite's safe mode for both shell invocations.
	return exec.CommandContext(ctx, "sqlite3", append([]string{"-batch", "-bail", "-safe", "-init", os.DevNull, path}, args...)...)
}

func importRecoverySQL(ctx context.Context, path, sqlPath string) error {
	input, err := os.Open(sqlPath)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	cmd := recoveryCommand(ctx, path)
	cmd.Stdin = input
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("import SQLite recovery SQL: %w", err)
	}
	return nil
}

func copyRecoveryFile(ctx context.Context, src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q must be a regular file", src)
	}
	from, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	to, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(to, recoveryReader{ctx: ctx, Reader: from})
	return errors.Join(copyErr, to.Close())
}

// Read checks cancellation between chunks of a database snapshot.
type recoveryReader struct {
	ctx context.Context
	io.Reader
}

func (r recoveryReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func validateSnapshot(ctx context.Context, path string) error {
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	// Publish one self-contained file, including anything written to its WAL.
	var journal string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&journal); err != nil || journal != "delete" {
		return errors.New("snapshot could not be finalized as a single database file")
	}
	if err := checkIntegrity(db.QueryRowContext(ctx, "PRAGMA integrity_check(1)"), "integrity_check"); err != nil {
		return errors.New("snapshot failed SQLite integrity check")
	}
	var violation string
	if err := db.QueryRowContext(ctx, "SELECT \"table\" FROM pragma_foreign_key_check LIMIT 1").Scan(&violation); !errors.Is(err, sql.ErrNoRows) {
		return errors.New("snapshot failed SQLite foreign-key check")
	}
	for _, query := range []string{
		"SELECT count(*) FROM (SELECT id FROM rollouts LIMIT 1)",
		"SELECT count(*) FROM (SELECT rollout_id FROM history LIMIT 1)",
		"SELECT count(*) FROM (SELECT target_ref FROM target_state LIMIT 1)",
	} {
		var count int
		if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil {
			return errors.New("snapshot is missing required Rollops history or state tables")
		}
	}
	return db.Close()
}
