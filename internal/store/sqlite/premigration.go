package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	freeSpace = diskFree
	// afterPendingCheck lets a test act between the first check and the lock.
	afterPendingCheck = func() {}
)

// prepareMigration copies the store before a pending schema migration. It
// returns with the migration lock held; the caller migrates and then calls
// release. A normal start, with nothing pending, takes no lock.
func prepareMigration(ctx context.Context, db *sql.DB, store string, b MigrationBackup) (release func(), err error) {
	if inMemory(store) {
		return func() {}, nil // nothing on disk to copy or to lock
	}
	if _, pending, err := pendingMigration(ctx, db); err != nil || !pending {
		return func() {}, err
	}
	afterPendingCheck()
	// One lock per store file, however it is reached.
	if resolved, err := filepath.EvalSymlinks(store); err == nil {
		store = resolved
	}
	release, err = lockMigration(ctx, store)
	if err != nil {
		return nil, fmt.Errorf("sqlite: lock the store for its migration: %w", err)
	}
	// Check again under the lock: another opener may have migrated the store
	// meanwhile, and a copy taken now must be of the schema it is named after.
	from, pending, err := pendingMigration(ctx, db)
	if err != nil || !pending || from == "" {
		if err != nil {
			release()
			return nil, err
		}
		return release, nil // nothing to do, or a new store: nothing to copy
	}
	if b.Off {
		_, _ = fmt.Fprintf(migrationLog, "sqlite: migrating %s from schema %s without a copy (ROLLOPS_MIGRATION_BACKUP=off); only an earlier backup leads back\n", store, from)
		return release, nil
	}
	dir := cmp.Or(b.Dir, filepath.Dir(store))
	to := fmt.Sprintf("v%d", domainMigrations[len(domainMigrations)-1].version)
	started := time.Now()
	written, err := writeAndPrune(ctx, store, dir, from, to)
	if err != nil {
		release()
		return nil, fmt.Errorf("sqlite: the store needs a schema migration and its copy could not be written, so nothing was migrated: %w; "+
			"free space in %s, set ROLLOPS_MIGRATION_BACKUP_DIR to a folder with room, or set ROLLOPS_MIGRATION_BACKUP=off to migrate without a copy", err, dir)
	}
	_, _ = fmt.Fprintf(migrationLog, "sqlite: copied the store to %s before migrating it from schema %s to %s (%s)\n",
		written, from, to, time.Since(started).Round(time.Millisecond))
	return release, nil
}

// writeAndPrune opens the copy folder once, writes the copy, and prunes in
// that same open folder before the migration runs: a migration that fails at
// every start must not leave one more copy each time.
func writeAndPrune(ctx context.Context, store, dir, from, to string) (string, error) {
	if err := checkRoom(store, dir); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	storeName := filepath.Base(store)
	written, err := writePreMigrationCopy(ctx, root, store, from, to)
	if err != nil {
		return "", err
	}
	pruneCopies(root, storeName, to)
	return filepath.Join(dir, written), nil
}

// inMemory reports whether path names an in-memory SQLite database.
func inMemory(path string) bool {
	if path == ":memory:" || path == "file::memory:" || strings.HasPrefix(path, "file::memory:?") {
		return true
	}
	_, query, isURI := strings.Cut(path, "?")
	return strings.HasPrefix(path, "file:") && isURI && slices.Contains(strings.Split(query, "&"), "mode=memory")
}

// pendingMigration reports whether opening the store will change its schema,
// and from which schema. A file without tables is a new store: its schema is
// created under the lock too, so that no other opener copies it half made,
// but from is empty because there is nothing to copy.
func pendingMigration(ctx context.Context, db *sql.DB) (from string, pending bool, err error) {
	var tables, versioned int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE name = 'schema_migrations')
		FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`).Scan(&tables, &versioned); err != nil {
		return "", false, fmt.Errorf("sqlite: read the schema: %w", err)
	}
	if tables == 0 {
		return "", true, nil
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

// writePreMigrationCopy writes a validated copy of the store into root with
// the code of `rollopsd backup` and returns its name. The name carries a
// running number, one above the highest copy there, the schema the copy holds
// and the schema the upgrade goes to:
// <store>.pre-migration-<n>-<from>-to-<to>.db. Order comes from the number
// alone, never from a clock. A name taken meanwhile is never overwritten.
func writePreMigrationCopy(ctx context.Context, root *os.Root, store, from, to string) (string, error) {
	copies, err := listCopies(root, filepath.Base(store))
	if err != nil {
		return "", err
	}
	next := 1
	if len(copies) > 0 {
		next = copies[len(copies)-1].n + 1
	}
	for range 9 {
		name := fmt.Sprintf("%s.pre-migration-%d-%s-to-%s.db", filepath.Base(store), next, from, to)
		err := Backup(ctx, store, filepath.Join(root.Name(), name))
		if errors.Is(err, os.ErrExist) {
			next++
			continue
		}
		if err != nil {
			return "", err
		}
		return name, nil
	}
	return "", fmt.Errorf("nine copy names after number %d are taken", next-9)
}

// checkRoom checks free space for the copy in dir and for the migration's
// growth beside the store: each needs about the store and its WAL, both
// together where the two share a filesystem.
func checkRoom(store, dir string) error {
	size, err := storeSize(store)
	if err != nil {
		return err
	}
	needs := map[string]uint64{dir: size}
	storeDir := filepath.Dir(store)
	if sameFilesystem(dir, storeDir) {
		needs[dir] += size
	} else {
		needs[storeDir] = size
	}
	for _, d := range slices.Sorted(maps.Keys(needs)) {
		avail, known, err := freeSpace(d)
		if err != nil {
			return fmt.Errorf("free space in %s: %w", d, err)
		}
		if known && avail < needs[d] {
			return fmt.Errorf("%s has %d bytes free; the copy and the migration need about %d there", d, avail, needs[d])
		}
	}
	return nil
}

// storeSize is the size of the store and its WAL.
func storeSize(store string) (uint64, error) {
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
	return uint64(size), nil //nolint:gosec // file sizes are not negative
}

// copyName matches only the names writePreMigrationCopy gives.
var copyName = regexp.MustCompile(`^\.pre-migration-([1-9][0-9]*)-(legacy|v[0-9]+)-to-(v[0-9]+)\.db$`)

type preMigrationCopy struct {
	name string
	n    int
	to   string
}

// listCopies returns the store's copies in root, lowest number first.
func listCopies(root *os.Root, storeName string) ([]preMigrationCopy, error) {
	folder, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := folder.ReadDir(-1)
	_ = folder.Close()
	if err != nil {
		return nil, err
	}
	var copies []preMigrationCopy
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), storeName)
		m := copyName.FindStringSubmatch(rest)
		if !ok || m == nil || !e.Type().IsRegular() {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		copies = append(copies, preMigrationCopy{name: e.Name(), n: n, to: m[3]})
	}
	slices.SortFunc(copies, func(a, b preMigrationCopy) int { return cmp.Compare(a.n, b.n) })
	return copies, nil
}

// pruneCopies keeps keptCopies copies of the store in root: the oldest copy
// of the upgrade under way (the copy from before it, even when a later start
// copied a store an earlier migration step had already changed), then the
// highest numbers. Only names writePreMigrationCopy gives count; other files
// are not touched. A failed removal is logged and does not stop the start.
func pruneCopies(root *os.Root, storeName, to string) {
	copies, err := listCopies(root, storeName)
	if err != nil {
		_, _ = fmt.Fprintf(migrationLog, "sqlite: could not list %s to prune older copies: %v\n", root.Name(), err)
		return
	}
	keep := map[string]bool{}
	if i := slices.IndexFunc(copies, func(c preMigrationCopy) bool { return c.to == to }); i >= 0 {
		keep[copies[i].name] = true
	}
	for i := len(copies) - 1; i >= 0 && len(keep) < keptCopies; i-- {
		keep[copies[i].name] = true
	}
	for _, c := range copies {
		if keep[c.name] {
			continue
		}
		if err := root.Remove(c.name); err != nil {
			_, _ = fmt.Fprintf(migrationLog, "sqlite: could not remove the older copy %s: %v\n", c.name, err)
			continue
		}
		_, _ = fmt.Fprintf(migrationLog, "sqlite: removed the older copy %s; %d are kept\n", c.name, keptCopies)
	}
}
