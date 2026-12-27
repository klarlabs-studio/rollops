package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// untouched sets up a store path and a clone folder that a run must leave
// absent, and a watch spec that would clone into that folder (#446).
func untouched(t *testing.T) (store, workdir string) {
	t.Helper()
	dir := t.TempDir()
	store, workdir = filepath.Join(dir, "rollops.db"), filepath.Join(dir, "repos")
	repo := filepath.Join(dir, "source")
	for _, args := range [][]string{{"init", "-q", "-b", "main", repo}, {"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgSign=false", "commit", "-q", "--allow-empty", "-m", "seed"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	spec, err := json.Marshal([]map[string]string{{"name": "app", "url": "file://" + repo, "branch": "main", "path": ".", "catalogEnvironmentId": "env_00000000-0000-7000-8000-000000000001"}})
	if err != nil {
		t.Fatal(err)
	}
	watch := filepath.Join(dir, "watch.json")
	if err := os.WriteFile(watch, spec, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROLLOPS_DB", store)
	t.Setenv("ROLLOPS_WORKDIR", workdir)
	t.Setenv("ROLLOPS_WATCH", watch)
	t.Setenv("ROLLOPS_ADDR", "127.0.0.1:0")
	t.Setenv("ROLLOPS_GRPC_ADDR", "")
	t.Setenv("ROLLOPS_MCP_ADDR", "")
	return store, workdir
}

func assertAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists after the run (%v); nothing may be touched", p, err)
		}
	}
}

func TestHelpPrintsTheUsageAndTouchesNothing(t *testing.T) {
	for _, arg := range []string{"--help", "-h", "help"} {
		t.Run(arg, func(t *testing.T) {
			store, workdir := untouched(t)
			var out, errOut bytes.Buffer
			if err := runWith([]string{arg}, &out, &errOut); err != nil {
				t.Fatalf("%s = %v, want the usage and exit 0", arg, err)
			}
			if !strings.Contains(out.String(), "usage: rollopsd") || errOut.Len() != 0 {
				t.Fatalf("stdout %q, stderr %q; want the usage on stdout", out.String(), errOut.String())
			}
			assertAbsent(t, store, workdir)
		})
	}
}

func TestAnUnknownArgumentExits2AndTouchesNothing(t *testing.T) {
	for _, args := range [][]string{{"--hepl"}, {"serve"}, {"-v"}, {"version", "extra"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			store, workdir := untouched(t)
			var out, errOut bytes.Buffer
			err := runWith(args, &out, &errOut)
			if exitCode(err) != 2 || !strings.Contains(errOut.String(), "usage: rollopsd") || out.Len() != 0 {
				t.Fatalf("%v = %v (exit %d), stdout %q, stderr %q; want the usage on stderr and exit 2",
					args, err, exitCode(err), out.String(), errOut.String())
			}
			assertAbsent(t, store, workdir)
		})
	}
}

func TestBackupWithTheWrongArgumentsStaysAsItWas(t *testing.T) {
	store, workdir := untouched(t)
	for _, args := range [][]string{{"backup"}, {"backup", ""}, {"backup", "a", "b"}} {
		err := runWith(args, &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil || err.Error() != "usage: rollopsd backup <destination>" || exitCode(err) != 1 {
			t.Fatalf("%v = %v (exit %d), want the backup usage and exit 1", args, err, exitCode(err))
		}
	}
	assertAbsent(t, store, workdir)
}

// A second server beside a running one must end at its listener, before it
// opens the store or clones a watched repository.
func TestASecondServerEndsBeforeTheStoreAndTheClone(t *testing.T) {
	for _, taken := range []string{"ROLLOPS_ADDR", "ROLLOPS_GRPC_ADDR"} {
		t.Run(taken, func(t *testing.T) {
			store, workdir := untouched(t)
			running, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = running.Close() })
			t.Setenv(taken, running.Addr().String())
			err = runWith(nil, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "address already in use") {
				t.Fatalf("run beside a running server = %v, want it to end at the taken address", err)
			}
			assertAbsent(t, store, workdir)
		})
	}
}
