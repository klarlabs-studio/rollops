//go:build !linux && !darwin

package sqlite

// RollOps is built for linux and darwin. Elsewhere there is no free-space
// check: the copy is written without it, and a full disk makes the copy fail
// instead, which still stops the migration.
func diskFree(string) (uint64, bool, error) { return 0, false, nil }

// Elsewhere there is no lock between openers: SQLite still serialises each
// migration, but two openers may each write a copy.
func lockMigration(string) (func(), error) { return func() {}, nil }
