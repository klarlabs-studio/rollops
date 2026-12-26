package integration

// run.sh brings up a compose stack of servers with well-known credentials. It
// must take that stack down however the run ends: tests pass, tests fail,
// setup fails, or the run is interrupted (#378). Until it did, every run that
// reached the tests left all five containers running, and a teardown failure
// was swallowed.
//
// These tests run the real run.sh, copied into a temporary checkout, with
// stand-ins for docker, ssh, ssh-keygen, curl and go on PATH. They need bash
// but no Docker, so they run in every `go test ./...`.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeTools are the stand-ins. Each docker call is logged, one per line. A
// fake behaves as the FAKE_* variables say.
var fakeTools = map[string]string{
	"docker": `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
case " $* " in
  *" up "*)   [ -n "$FAKE_UP_FAIL" ] && { echo "fake up failed" >&2; exit 1; } ;;
  *" down "*) [ -n "$FAKE_DOWN_FAIL" ] && { echo "fake down failed" >&2; exit 1; } ;;
esac
exit 0
`,
	"ssh-keygen": `#!/bin/sh
while [ $# -gt 0 ]; do [ "$1" = "-f" ] && { : > "$2"; : > "$2.pub"; }; shift; done
exit 0
`,
	"ssh":  "#!/bin/sh\nexit 0\n",
	"curl": "#!/bin/sh\nexit 0\n",
	"go": `#!/bin/sh
case "$FAKE_GO" in
  fail) exit 1 ;;
  hang)
    trap 'exit 143' TERM
    sleep 30 &
    echo "$$ $!" > "$FAKE_GO_MARK"
    wait $!
    exit 0 ;;
esac
exit 0
`,
}

type harnessRun struct {
	elapsed time.Duration // from the signal (or start) to run.sh's exit
	err     error
	code    int
	stderr  string
	docker  []string // docker invocations, in order
	compose string   // the compose file run.sh must name
	left    []int    // processes of the fake go test still running after run.sh exited
}

// runHarness runs run.sh in a temporary checkout with the fakes on PATH.
// signal, when set, is sent to run.sh once the fake go test is running.
func runHarness(t *testing.T, env map[string]string, signal os.Signal) harnessRun {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "test", "integration")
	bin := filepath.Join(root, "bin")
	for _, d := range []string{dir, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"run.sh", "docker-compose.test.yml"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range fakeTools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(root, "docker.log")
	mark := filepath.Join(root, "go.running")

	cmd := exec.Command(bash, filepath.Join(dir, "run.sh"))
	// No cosign on this PATH, so the cosign step is skipped.
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root, "FAKE_LOG=" + log, "FAKE_GO_MARK=" + mark}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if signal != nil {
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(mark); err == nil {
				break
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatal("the fake go test never started")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := cmd.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("run.sh did not finish")
	}
	run := harnessRun{elapsed: time.Since(start), err: waitErr, stderr: stderr.String(), compose: filepath.Join(dir, "docker-compose.test.yml")}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		run.code = exitErr.ExitCode()
	}
	if raw, err := os.ReadFile(log); err == nil {
		run.docker = strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	if raw, err := os.ReadFile(mark); err == nil {
		for _, field := range strings.Fields(string(raw)) {
			var pid int
			if _, err := fmt.Sscan(field, &pid); err == nil && syscall.Kill(pid, 0) == nil {
				run.left = append(run.left, pid)
				_ = syscall.Kill(pid, syscall.SIGKILL) // do not leak it from the test
			}
		}
	}
	return run
}

var composeCall = regexp.MustCompile(`^compose -p (rollops-it-[0-9]+) -f (\S+) (.*)$`)

// checkTeardown asserts that every docker call is a compose call on one
// project of this run, naming the compose file by its absolute path, and that
// the last one takes that project down with its volumes.
func checkTeardown(t *testing.T, run harnessRun) {
	t.Helper()
	if len(run.docker) == 0 {
		t.Fatalf("run.sh made no docker call (stderr: %s)", run.stderr)
	}
	project := ""
	for _, call := range run.docker {
		m := composeCall.FindStringSubmatch(call)
		if m == nil {
			t.Fatalf("docker %s: every docker call must be `compose -p rollops-it-<pid> -f <absolute file> …`; nothing may act by image, by filter or on all containers", call)
		}
		if project == "" {
			project = m[1]
		}
		if m[1] != project {
			t.Errorf("docker %s: project %s, want this run's %s", call, m[1], project)
		}
		if m[2] != run.compose {
			t.Errorf("docker %s: compose file %s, want %s", call, m[2], run.compose)
		}
	}
	last := composeCall.FindStringSubmatch(run.docker[len(run.docker)-1])
	if last[3] != "down -v --remove-orphans" {
		t.Errorf("last docker call is %q, want the project taken down with `down -v --remove-orphans`", run.docker[len(run.docker)-1])
	}
}

func TestRunShTearsDownItsOwnProject(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      map[string]string
		signal   os.Signal
		wantCode int
	}{
		{name: "tests pass", env: map[string]string{"FAKE_GO": "pass"}, wantCode: 0},
		{name: "tests fail", env: map[string]string{"FAKE_GO": "fail"}, wantCode: 1},
		{name: "setup fails", env: map[string]string{"FAKE_UP_FAIL": "1"}, wantCode: 1},
		{name: "interrupted", env: map[string]string{"FAKE_GO": "hang"}, signal: os.Interrupt, wantCode: 130},
		{name: "terminated", env: map[string]string{"FAKE_GO": "hang"}, signal: syscall.SIGTERM, wantCode: 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runHarness(t, tc.env, tc.signal)
			if run.code != tc.wantCode {
				t.Errorf("exit code %d (%v), want %d; stderr:\n%s", run.code, run.err, tc.wantCode, run.stderr)
			}
			checkTeardown(t, run)
			if len(run.left) > 0 {
				t.Errorf("the go test or its child (pids %v) was still running after run.sh exited; teardown must stop them", run.left)
			}
			// The fake test's child sleeps 30s. Teardown must stop the test's
			// children too (the real one is the compiled test binary), not
			// wait for them or leave them running against a stack that is
			// being removed.
			if tc.signal != nil && run.elapsed > 10*time.Second {
				t.Errorf("run.sh took %s to finish after the signal; the test's children were not stopped", run.elapsed.Round(time.Second))
			}
		})
	}
}

// A teardown that fails leaves servers with known credentials running. The
// run must fail and say which project to remove, even when the tests passed.
func TestRunShReportsAFailedTeardown(t *testing.T) {
	run := runHarness(t, map[string]string{"FAKE_GO": "pass", "FAKE_DOWN_FAIL": "1"}, nil)
	if run.code == 0 {
		t.Fatalf("run.sh exited 0 although the teardown failed; stderr:\n%s", run.stderr)
	}
	checkTeardown(t, run)
	project := composeCall.FindStringSubmatch(run.docker[0])[1]
	for _, want := range []string{project, "docker compose -p " + project, "fake down failed"} {
		if !strings.Contains(run.stderr, want) {
			t.Errorf("stderr does not name %q:\n%s", want, run.stderr)
		}
	}
}

// Two runs, or a run beside another checkout's, must not share a project: a
// shared name would let one run's teardown remove the other's servers.
func TestRunShProjectIsPerRun(t *testing.T) {
	a := runHarness(t, map[string]string{"FAKE_GO": "pass"}, nil)
	b := runHarness(t, map[string]string{"FAKE_GO": "pass"}, nil)
	pa, pb := composeCall.FindStringSubmatch(a.docker[0]), composeCall.FindStringSubmatch(b.docker[0])
	if pa == nil || pb == nil {
		t.Fatalf("no compose project in %q / %q", a.docker[0], b.docker[0])
	}
	if pa[1] == pb[1] {
		t.Errorf("two runs used the same project %s", pa[1])
	}
}
