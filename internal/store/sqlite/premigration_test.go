package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

// legacyStore writes a store at the released 0012 schema with one rollout,
// the oldest store rollopsd still opens (#444).
func legacyStore(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "rollops.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	err = func() error {
		defer func() { _ = db.Close() }()
		if err := applyLegacySchema(t.Context(), db); err != nil {
			return err
		}
		return (&Store{db: db}).SaveRollout(t.Context(), sampleRollout("before-the-upgrade", rollout.PhasePromoted))
	}()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// storeOneBehind writes a store at the schema before the last migration.
func storeOneBehind(t *testing.T, dir string) string {
	t.Helper()
	path := legacyStore(t, dir)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := baselineLegacySchema(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := applyVersioned(t.Context(), db, domainMigrations[:len(domainMigrations)-1]); err != nil {
		t.Fatal(err)
	}
	return path
}

// onlyWhereTheLockExists skips a test of the lock itself where the platform
// has none (see premigration_other.go).
func onlyWhereTheLockExists(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("no migration lock on " + runtime.GOOS)
	}
}

// An in-memory store has nothing on disk: no copy and no lock file.
func TestAnInMemoryStoreLeavesNoLockFile(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if left, _ := filepath.Glob("*.migrate.lock"); len(left) != 0 {
		t.Fatalf("an in-memory store left %v", left)
	}
}

func lastVersion() int { return domainMigrations[len(domainMigrations)-1].version }

func copiesIn(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "rollops.db.pre-migration-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, m := range matches {
		if copyName.MatchString(strings.TrimPrefix(filepath.Base(m), "rollops.db")) {
			found = append(found, m)
		}
	}
	slices.Sort(found)
	return found
}

func highestApplied(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var v sql.NullInt64
	if err := db.QueryRow(`SELECT max(version) FROM schema_migrations`).Scan(&v); err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return 0 // a legacy store records no versions
		}
		t.Fatal(err)
	}
	return int(v.Int64)
}

func captureMigrationLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var said bytes.Buffer
	previous := migrationLog
	migrationLog = &said
	t.Cleanup(func() { migrationLog = previous })
	return &said
}

func noStagingLeft(t *testing.T, dir string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, ".rollops-backup-*"))
	if err != nil || len(left) != 0 {
		t.Errorf("staging left behind: %v, %v", left, err)
	}
}

func TestANewStoreIsNotCopied(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenForV1(t.Context(), filepath.Join(dir, "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Fatalf("a new store was copied: %v", got)
	}
}

func TestAStoreAtTheCurrentSchemaIsNotCopied(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.db")
	for range 2 {
		s, err := OpenForV1(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Fatalf("a store at the current schema was copied: %v", got)
	}
}

func TestAStoreBehindIsCopiedBeforeItMigrates(t *testing.T) {
	for _, tc := range []struct {
		name, from string
		make       func(*testing.T, string) string
	}{
		{"legacy", "legacy", legacyStore},
		{"one behind", "v35", storeOneBehind},
	} {
		t.Run(tc.name, func(t *testing.T) {
			said := captureMigrationLog(t)
			dir := t.TempDir()
			path := tc.make(t, dir)
			wantFrom := highestApplied(t, path)

			s, err := OpenForV1(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			_ = s.Close()

			copies := copiesIn(t, dir)
			if len(copies) != 1 {
				t.Fatalf("copies = %v, want exactly one", copies)
			}
			name := filepath.Base(copies[0])
			if !strings.HasPrefix(name, "rollops.db.pre-migration-"+tc.from+"-") {
				t.Errorf("copy %q does not name the schema it was taken from (%s)", name, tc.from)
			}
			info, err := os.Stat(copies[0])
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("copy mode = %v (%v), want 0600", info.Mode().Perm(), err)
			}
			if got := highestApplied(t, copies[0]); got != wantFrom {
				t.Errorf("copy is at schema %d, want the schema before the migration (%d)", got, wantFrom)
			}
			kept, err := sql.Open("sqlite", "file:"+copies[0]+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = kept.Close() }()
			var id string
			if err := kept.QueryRow(`SELECT id FROM rollouts`).Scan(&id); err != nil || id != "before-the-upgrade" {
				t.Errorf("the copy lost the store's data: %q, %v", id, err)
			}
			if got := highestApplied(t, path); got != lastVersion() {
				t.Errorf("store at schema %d after the start, want %d", got, lastVersion())
			}
			if !strings.Contains(said.String(), name) {
				t.Errorf("log %q does not name the copy", said.String())
			}
			noStagingLeft(t, dir)
		})
	}
}

func TestNoRoomForTheCopyMeansNoMigration(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	previous := freeSpace
	freeSpace = func(string) (uint64, bool, error) { return 1, true, nil }
	t.Cleanup(func() { freeSpace = previous })

	_, err := OpenForV1(t.Context(), path)
	if err == nil {
		t.Fatal("the store was opened without room for its copy")
	}
	for _, way := range []string{"free", "ROLLOPS_MIGRATION_BACKUP_DIR", "ROLLOPS_MIGRATION_BACKUP=off"} {
		if !strings.Contains(err.Error(), way) {
			t.Errorf("error %q does not name the way forward %q", err, way)
		}
	}
	if got := highestApplied(t, path); got != lastVersion()-1 {
		t.Errorf("store migrated to %d without a copy", got)
	}
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Errorf("copies = %v, want none", got)
	}
	noStagingLeft(t, dir)
}

func TestAFolderThatCannotTakeTheCopyMeansNoMigration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	readOnly := filepath.Join(t.TempDir(), "copies")
	if err := os.Mkdir(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

	_, err := OpenForV1(t.Context(), path, WithMigrationBackup(MigrationBackup{Dir: readOnly}))
	if err == nil {
		t.Fatal("the store was opened although the copy could not be written")
	}
	if !strings.Contains(err.Error(), "ROLLOPS_MIGRATION_BACKUP=off") {
		t.Errorf("error %q does not say how to go on", err)
	}
	if got := highestApplied(t, path); got != lastVersion()-1 {
		t.Errorf("store migrated to %d without a copy", got)
	}
}

func TestTheCopyGoesToTheNamedFolder(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	path := storeOneBehind(t, dir)
	s, err := OpenForV1(t.Context(), path, WithMigrationBackup(MigrationBackup{Dir: elsewhere}))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if got := copiesIn(t, elsewhere); len(got) != 1 {
		t.Errorf("copies in the named folder = %v, want one", got)
	}
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Errorf("copies beside the store = %v, want none", got)
	}
}

func TestSkippingTheCopyOnPurposeMigratesAndSaysSo(t *testing.T) {
	said := captureMigrationLog(t)
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	s, err := OpenForV1(t.Context(), path, WithMigrationBackup(MigrationBackup{Off: true}))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Errorf("copies = %v, want none", got)
	}
	if got := highestApplied(t, path); got != lastVersion() {
		t.Errorf("store at %d, want it migrated", got)
	}
	if !strings.Contains(said.String(), "without a copy") {
		t.Errorf("log %q does not say that no copy was made", said.String())
	}
}

func TestMigrationBackupFromTheEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    MigrationBackup
		wantErr bool
	}{
		{"unset", nil, MigrationBackup{}, false},
		{"off", map[string]string{"ROLLOPS_MIGRATION_BACKUP": "off"}, MigrationBackup{Off: true}, false},
		{"a folder", map[string]string{"ROLLOPS_MIGRATION_BACKUP_DIR": "/var/lib/rollops/copies"}, MigrationBackup{Dir: "/var/lib/rollops/copies"}, false},
		{"a typo", map[string]string{"ROLLOPS_MIGRATION_BACKUP": "of"}, MigrationBackup{}, true},
		{"false", map[string]string{"ROLLOPS_MIGRATION_BACKUP": "false"}, MigrationBackup{}, true},
		{"on", map[string]string{"ROLLOPS_MIGRATION_BACKUP": "on"}, MigrationBackup{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MigrationBackupFromEnv(func(k string) string { return tc.env[k] })
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v, error %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestOnlyTheNewestThreeCopiesAreKept(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	old := time.Now().Add(-time.Hour)
	for i, name := range []string{
		"rollops.db.pre-migration-v30-20261201T000000Z.db",
		"rollops.db.pre-migration-v31-20261202T000000Z.db",
		"rollops.db.pre-migration-v32-20261203T000000Z.db",
		"rollops.db.pre-migration-v33-20261204T000000Z.db",
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("an older copy"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old.Add(time.Duration(i)*time.Minute), old.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := []string{
		"rollops-before-v1.7.0.db", "notes.txt", "other.db.pre-migration-v30-20261201T000000Z.db",
		"rollops.db.pre-migration-manual.db", "rollops.db.pre-migration-v30-20261201T000000Z.db.bak",
		"rollops.db.pre-migration-v30-20261201T000000Z-1.db",
	}
	for _, name := range unrelated {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	s, err := OpenForV1(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	got := copiesIn(t, dir)
	want := []string{
		filepath.Join(dir, "rollops.db.pre-migration-v32-20261203T000000Z.db"),
		filepath.Join(dir, "rollops.db.pre-migration-v33-20261204T000000Z.db"),
	}
	if len(got) != 3 || !slices.Equal(got[:2], want) || !strings.Contains(got[2], "pre-migration-v35-") {
		t.Fatalf("kept %v, want the two newest older copies and the new one", got)
	}
	for _, name := range unrelated {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}

// A migration that fails at every start must not fill the volume with
// copies: pruning runs before the migration (#444).
func TestAMigrationThatAlwaysFailsKeepsAtMostThreeCopies(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	beforeTheUpgrade := fmt.Sprintf("pre-migration-v%d-", lastVersion()-1)
	previous := domainMigrations
	domainMigrations = append(slices.Clone(previous), migration{
		version: lastVersion() + 1, name: "always_fails",
		apply: func(context.Context, *sql.Tx) error { return errors.New("this migration always fails") },
	})
	t.Cleanup(func() { domainMigrations = previous })

	for start := range 5 {
		if _, err := OpenForV1(t.Context(), path); err == nil || !strings.Contains(err.Error(), "always fails") {
			t.Fatalf("start %d = %v, want the failing migration", start+1, err)
		}
	}
	got := copiesIn(t, dir)
	if len(got) > 3 || len(got) == 0 {
		t.Errorf("copies after five failing starts = %v, want one to three", got)
	}
	// The first start committed the last real migration before the failing
	// one; the copy from before the upgrade must survive the later starts.
	if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, beforeTheUpgrade) }) {
		t.Errorf("copies %v lost the one from before the upgrade (%s)", got, beforeTheUpgrade)
	}
	domainMigrations = previous
	s, err := OpenForV1(t.Context(), path)
	if err != nil {
		t.Fatalf("the store cannot be read after the failing starts: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.LoadRollout(t.Context(), "before-the-upgrade"); err != nil {
		t.Errorf("the store lost its data: %v", err)
	}
}

// A crash after the copy and before the migration leaves a complete copy and
// a store still behind; the next start copies again and migrates.
func TestACopyWithoutItsMigrationDoesNotStopTheNextStart(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	if err := Backup(t.Context(), path, filepath.Join(dir, "rollops.db.pre-migration-v35-20261228T000000Z.db")); err != nil {
		t.Fatal(err)
	}
	s, err := OpenForV1(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if got := copiesIn(t, dir); len(got) != 2 {
		t.Errorf("copies = %v, want the earlier one and a new one", got)
	}
	if got := highestApplied(t, path); got != lastVersion() {
		t.Errorf("store at %d, want it migrated", got)
	}
}

func TestTwoCopiesInTheSameSecondKeepBoth(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	previous := now
	fixed := time.Date(2026, 12, 28, 6, 15, 0, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = previous })

	var names []string
	for range 2 {
		written, err := writePreMigrationCopy(t.Context(), path, dir, "v35")
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, filepath.Base(written))
	}
	want := []string{
		"rollops.db.pre-migration-v35-20261228T061500Z.db",
		"rollops.db.pre-migration-v35-20261228T061500Z-2.db",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
}

// A second opener that saw a pending migration before another finished it
// checks again under the migration lock, so it never copies a store that is
// being migrated and calls it the old schema (#444).
func TestASecondOpenerChecksAgainUnderTheLock(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	held, err := lockMigration(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	previous := afterPendingCheck
	afterPendingCheck = func() { close(waiting) }
	t.Cleanup(func() { afterPendingCheck = previous })

	done := make(chan error, 1)
	go func() {
		s, err := OpenForV1(context.Background(), path)
		if err == nil {
			_ = s.Close()
		}
		done <- err
	}()
	select {
	case <-waiting:
	case err := <-done:
		held()
		t.Fatalf("the opener finished without waiting for the migration lock: %v", err)
	}
	// The other opener, holding the lock, migrates the store.
	other, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	if err := applyVersioned(t.Context(), other, domainMigrations); err != nil {
		t.Fatal(err)
	}
	_ = other.Close()
	held()

	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Errorf("the second opener copied a store another one had migrated: %v", got)
	}
}

func TestConcurrentStartupsCopyOnce(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	start := make(chan struct{})
	errs := make(chan error, 6)
	for range 6 {
		go func() {
			<-start
			s, err := OpenForV1(context.Background(), path)
			if err == nil {
				_ = s.Close()
			}
			errs <- err
		}()
	}
	close(start)
	for range 6 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := copiesIn(t, dir); len(got) != 1 {
		t.Errorf("copies = %v, want exactly one", got)
	}
}

// The copy just written is kept even when older copies carry later times,
// for example after the clock was set back, and no more than three remain.
func TestTheNewCopyIsKeptWhenTheClockWentBack(t *testing.T) {
	dir := t.TempDir()
	path := storeOneBehind(t, dir)
	later := time.Now().Add(time.Hour)
	for i, name := range []string{
		"rollops.db.pre-migration-v32-20270101T000000Z.db",
		"rollops.db.pre-migration-v33-20270102T000000Z.db",
		"rollops.db.pre-migration-v34-20270103T000000Z.db",
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("a copy from a later clock"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, later.Add(time.Duration(i)*time.Minute), later.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	s, err := OpenForV1(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	got := copiesIn(t, dir)
	if len(got) != 3 || !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, "pre-migration-v35-") }) {
		t.Fatalf("kept %v, want three with the new one among them", got)
	}
}

func TestWaitingForTheMigrationLockEndsWithTheContext(t *testing.T) {
	onlyWhereTheLockExists(t)
	path := filepath.Join(t.TempDir(), "rollops.db")
	held, err := lockMigration(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := lockMigration(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock while held = %v, want the context's end", err)
	}
}

func TestTheMigrationLockIsNotFollowedThroughASymlink(t *testing.T) {
	onlyWhereTheLockExists(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.db")
	elsewhere := filepath.Join(t.TempDir(), "planted")
	if err := os.Symlink(elsewhere, path+".migrate.lock"); err != nil {
		t.Fatal(err)
	}
	if release, err := lockMigration(t.Context(), path); err == nil {
		release()
		t.Fatal("the lock was taken through a symlink")
	}
	if _, err := os.Lstat(elsewhere); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the symlink's target was created: %v", err)
	}
}

// New stores are set up under the lock too, so a second opener never copies
// one half made.
func TestConcurrentStartupsOnANewStoreCopyNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.db")
	// A WAL file without tables, as TestConcurrentStartupAppliesDomainMigrationOnce
	// prepares one: several processes creating the file itself at once is
	// SQLite's own matter and not what this test is about.
	empty, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(empty.Ping(), empty.Close()); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 6)
	for range 6 {
		go func() {
			<-start
			s, err := OpenForV1(context.Background(), path)
			if err == nil {
				_ = s.Close()
			}
			errs <- err
		}()
	}
	close(start)
	for range 6 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := copiesIn(t, dir); len(got) != 0 {
		t.Errorf("copies of a new store = %v, want none", got)
	}
}

func TestOnlySQLiteMemoryNamesCountAsInMemory(t *testing.T) {
	for path, want := range map[string]bool{
		":memory:":                         true,
		"file::memory:?cache=shared":       true,
		"file:shared?mode=memory&cache=x":  true,
		"/data/mode=memory/rollops.db":     false,
		"/var/lib/rollops/rollops.db":      false,
		"file:/var/lib/rollops/rollops.db": false,
	} {
		if got := inMemory(path); got != want {
			t.Errorf("inMemory(%q) = %t, want %t", path, got, want)
		}
	}
}
