package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// keptCopies is how many pre-migration copies of a store are kept in their
// folder, the one just written included (#444).
const keptCopies = 3

// MigrationBackup says where the copy taken before a schema migration goes
// (#444). The zero value writes it beside the store.
type MigrationBackup struct {
	// Dir is the folder for the copy; empty means the store's own folder.
	// It must exist: rollopsd does not create it.
	Dir string
	// Off skips the copy on purpose; the migration then has no way back but
	// an earlier backup.
	Off bool
}

// MigrationBackupFromEnv reads ROLLOPS_MIGRATION_BACKUP_DIR and
// ROLLOPS_MIGRATION_BACKUP. The only accepted value of the latter is "off",
// so a typo cannot skip the copy by accident.
func MigrationBackupFromEnv(getenv func(string) string) (MigrationBackup, error) {
	b := MigrationBackup{Dir: strings.TrimSpace(getenv("ROLLOPS_MIGRATION_BACKUP_DIR"))}
	switch v := getenv("ROLLOPS_MIGRATION_BACKUP"); v {
	case "":
	case "off":
		b.Off = true
	default:
		return MigrationBackup{}, fmt.Errorf("ROLLOPS_MIGRATION_BACKUP=%q: the only accepted value is off", v)
	}
	return b, nil
}

// OpenOption adjusts how a store is opened.
type OpenOption func(*openConfig)

type openConfig struct {
	backup MigrationBackup
}

// WithMigrationBackup sets where the copy before a schema migration goes.
func WithMigrationBackup(b MigrationBackup) OpenOption {
	return func(c *openConfig) { c.backup = b }
}

var (
	now       = time.Now
	freeSpace = diskFree
	// afterPendingCheck lets a test act between the first check and the lock.
	afterPendingCheck = func() {}
)

// prepareMigration copies the store before a pending schema migration. It
// returns with the migration lock held; the caller migrates and then calls
// release. A normal start, with nothing pending, takes no lock.
func prepareMigration(ctx context.Context, db *sql.DB, store string, b MigrationBackup) (release func(), err error) {
	if _, pending, err := pendingMigration(ctx, db); err != nil || !pending {
		return func() {}, err
	}
	afterPendingCheck()
	release, err = lockMigration(store)
	if err != nil {
		return nil, fmt.Errorf("sqlite: lock the store for its migration: %w", err)
	}
	// Check again under the lock: another opener may have migrated the store
	// meanwhile, and a copy taken now must be of the schema it is named after.
	from, pending, err := pendingMigration(ctx, db)
	if err != nil || !pending {
		if err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
	if b.Off {
		_, _ = fmt.Fprintf(migrationLog, "sqlite: migrating %s from schema %s without a copy (ROLLOPS_MIGRATION_BACKUP=off); only an earlier backup leads back\n", store, from)
		return release, nil
	}
	dir := cmp.Or(b.Dir, filepath.Dir(store))
	started := time.Now()
	written, err := writePreMigrationCopy(ctx, store, dir, from)
	if err != nil {
		release()
		return nil, fmt.Errorf("sqlite: the store needs a schema migration and its copy could not be written, so nothing was migrated: %w; "+
			"free space in %s, set ROLLOPS_MIGRATION_BACKUP_DIR to a folder with room, or set ROLLOPS_MIGRATION_BACKUP=off to migrate without a copy", err, dir)
	}
	_, _ = fmt.Fprintf(migrationLog, "sqlite: copied the store to %s before migrating it from schema %s (%s)\n",
		written, from, time.Since(started).Round(time.Millisecond))
	// Prune before the migration: a migration that fails at every start must
	// not leave one more copy each time.
	pruneCopies(dir, filepath.Base(store), written)
	return release, nil
}

// pendingMigration reports whether opening the store will migrate it, and
// from which schema. A file without tables is a new store: nothing to copy.
func pendingMigration(ctx context.Context, db *sql.DB) (from string, pending bool, err error) {
	var tables, versioned int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE name = 'schema_migrations')
		FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables, &versioned); err != nil {
		return "", false, fmt.Errorf("sqlite: read the schema: %w", err)
	}
	if tables == 0 {
		return "", false, nil
	}
	if versioned == 0 {
		return "legacy", true, nil
	}
	applied, err := appliedSet(ctx, db)
	if err != nil {
		return "", false, err
	}
	highest := 0
	for v := range applied {
		highest = max(highest, v)
	}
	for _, m := range domainMigrations {
		if _, done := applied[m.version]; !done {
			return fmt.Sprintf("v%d", highest), true, nil
		}
	}
	return "", false, nil
}

// writePreMigrationCopy writes a validated copy of the store into dir with
// the code of `rollopsd backup`, named after the schema it holds and the
// time. It never overwrites: a name taken in the same second gets a suffix.
func writePreMigrationCopy(ctx context.Context, store, dir, from string) (string, error) {
	need, err := copyRoom(store)
	if err != nil {
		return "", err
	}
	avail, known, err := freeSpace(dir)
	if err != nil {
		return "", fmt.Errorf("free space in %s: %w", dir, err)
	}
	if known && avail < need {
		return "", fmt.Errorf("%s has %d bytes free; the copy and the migration need about %d", dir, avail, need)
	}
	stem := filepath.Base(store) + ".pre-migration-" + from + "-" + now().UTC().Format("20060102T150405Z")
	for n := 1; n <= 9; n++ {
		name := stem + ".db"
		if n > 1 {
			name = fmt.Sprintf("%s-%d.db", stem, n)
		}
		dest := filepath.Join(dir, name)
		err := Backup(ctx, store, dest)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return dest, nil
	}
	return "", fmt.Errorf("nine copies named %s already exist", stem)
}

// copyRoom is the space a copy and the migration after it need: the store
// and its WAL once for the copy, and once more for the migration's growth.
func copyRoom(store string) (uint64, error) {
	var size int64
	for _, part := range []string{store, store + "-wal"} {
		info, err := os.Stat(part)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		size += info.Size()
	}
	return 2 * uint64(size), nil
}

// pruneCopies keeps the newest keptCopies copies of the store in dir and
// never removes the one just written. Other files are not touched. A failed
// removal is logged and does not stop the start.
func pruneCopies(dir, storeName, written string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		_, _ = fmt.Fprintf(migrationLog, "sqlite: could not list %s to prune older copies: %v\n", dir, err)
		return
	}
	type found struct {
		path string
		mod  time.Time
	}
	var copies []found
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, storeName+".pre-migration-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		copies = append(copies, found{filepath.Join(dir, name), info.ModTime()})
	}
	slices.SortFunc(copies, func(a, b found) int {
		return cmp.Or(b.mod.Compare(a.mod), strings.Compare(b.path, a.path))
	})
	for _, c := range copies[min(keptCopies, len(copies)):] {
		if c.path == written {
			continue
		}
		if err := os.Remove(c.path); err != nil {
			_, _ = fmt.Fprintf(migrationLog, "sqlite: could not remove the older copy %s: %v\n", c.path, err)
			continue
		}
		_, _ = fmt.Fprintf(migrationLog, "sqlite: removed the older copy %s; the newest %d are kept\n", c.path, keptCopies)
	}
}
