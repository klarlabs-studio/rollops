//go:build unix

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A hook or smoke command that is stopped, by its timeout or its caller,
// takes everything it started with it (#423). A script's child that outlives
// it would otherwise keep working on the database after Rollops has given up
// on the run, and a second run could overlap with it.
func TestAStoppedCommandStopsWhatItStarted(t *testing.T) {
	script := `(sleep 1; echo late > "$1") & sleep 30`
	for _, tc := range []struct {
		name string
		run  func(ctx context.Context, command []string) error
	}{
		{"database hook", execDBRollback{}.Run},
		{"smoke check", func(ctx context.Context, command []string) error {
			_, err := execSmoke{}.Run(ctx, command)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "late")
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := tc.run(ctx, []string{"/bin/sh", "-c", script, "sh", marker})
			if !errors.Is(err, errCommandStopped) {
				t.Fatalf("a command stopped by its timeout = %v, want errCommandStopped", err)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Fatalf("stopping the command took %s", took)
			}
			time.Sleep(1500 * time.Millisecond)
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a child of the stopped command kept running and wrote after the timeout")
			}
		})
	}
}

// A command that ends by itself reports its own exit, and nothing it left
// running survives it either.
func TestACommandThatEndsByItselfIsNotStopped(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "late")
	err := execDBRollback{}.Run(context.Background(),
		[]string{"/bin/sh", "-c", `(sleep 1; echo late > "$1") & exit 3`, "sh", marker})
	var exit interface{ ExitCode() int }
	if errors.Is(err, errCommandStopped) || !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("a command that exited 3 = %v, want its own exit code", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a child the command left behind kept running and wrote")
	}
}
