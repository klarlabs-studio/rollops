//go:build linux || darwin

package sqlite

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

// diskFree reports the bytes available to this user in dir.
func diskFree(dir string) (uint64, bool, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, false, err
	}
	return s.Bavail * uint64(s.Bsize), true, nil //nolint:gosec // Bsize is a positive block size
}

// sameFilesystem reports whether two folders lie on one filesystem, where a
// copy and a migration share the free space.
func sameFilesystem(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return true // count both against one volume: the stricter answer
	}
	sa, okA := ia.Sys().(*syscall.Stat_t)
	sb, okB := ib.Sys().(*syscall.Stat_t)
	return !okA || !okB || sa.Dev == sb.Dev
}

// lockMigration holds an exclusive lock on <store>.migrate.lock until the
// returned function runs, waiting while another opener holds it and giving
// up when ctx ends. Every opener of this version takes it around the check,
// the copy and the migration. The lock file is never followed through a
// symlink, and the empty file stays beside the store.
func lockMigration(ctx context.Context, store string) (func(), error) {
	f, err := os.OpenFile(store+".migrate.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd()) //nolint:gosec // a file descriptor fits in an int
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return func() {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
