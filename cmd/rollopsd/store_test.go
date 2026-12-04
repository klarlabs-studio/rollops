package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/store/sqlite"
)

func TestStartupStoreRecoveryRequiresOptInAndStillFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		optIn   bool
		attempt bool
	}{
		{name: "default"},
		{name: "enabled", optIn: true, attempt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "rollops.db")
			if err := os.WriteFile(path, bytes.Repeat([]byte("invalid "), 512), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir) // Exercise a failed recovery without relying on sqlite3.
			db, err := openStartupStore(t.Context(), path, tc.optIn)
			if db != nil || !errors.Is(err, sqlite.ErrCorruptStore) {
				t.Fatalf("openStartupStore = %v, %v, want corruption error", db, err)
			}
			if got := strings.Contains(err.Error(), "extract SQLite recovery SQL"); got != tc.attempt {
				t.Fatalf("recovery attempted = %t, want %t (%v)", got, tc.attempt, err)
			}
		})
	}
}

func TestStartupStoreDoesNotSalvageAnIOError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	db, err := openStartupStore(t.Context(), filepath.Join(dir, "missing", "rollops.db"), true)
	if db != nil || err == nil || errors.Is(err, sqlite.ErrCorruptStore) || strings.Contains(err.Error(), "recovery") {
		t.Fatalf("openStartupStore = %v, %v, want an open error without recovery", db, err)
	}
}
