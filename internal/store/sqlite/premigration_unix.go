//go:build linux || darwin

package sqlite

import (
	"os"
	"syscall"
)

// diskFree reports the bytes available to this user in dir.
func diskFree(dir string) (uint64, bool, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, false, err
	}
	return s.Bavail * uint64(s.Bsize), true, nil //nolint:gosec // Bsize is a positive block size
}

// lockMigration holds an exclusive lock on <store>.migrate.lock until the
// returned function runs. Every opener of this version takes it around the
// check, the copy and the migration, so two openers never copy a store that
// the other is migrating. The empty lock file stays beside the store.
func lockMigration(store string) (func(), error) {
	f, err := os.OpenFile(store+".migrate.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd()) //nolint:gosec // a file descriptor fits in an int
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
