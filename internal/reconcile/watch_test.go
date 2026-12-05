package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	base := []string{"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func makeRepo(t *testing.T, content string) string {
	t.Helper()
	return makeRepoFiles(t, map[string]string{"rollops.yaml": content})
}

func makeRepoFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	// Let a push to the checked-out branch update the working tree, so image
	// automation's commit+push to this file:// remote succeeds in the test.
	gitRun(t, dir, "config", "receive.denyCurrentBranch", "updateInstead")
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "init")
	return dir
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func openWatchTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type fakeTarget struct {
	applied           []rollout.Manifest
	fp                rollout.Fingerprint
	observeErr        error
	unhealthyChecksum string
}

func (f *fakeTarget) Apply(_ context.Context, m rollout.Manifest) (targetv1.ApplyResult, error) {
	f.applied = append(f.applied, m)
	f.fp = rollout.Fingerprint{Value: m.Checksum} // deploy stamps the checksum
	return targetv1.ApplyResult{Changed: true}, nil
}
func (f *fakeTarget) Observe(context.Context) (rollout.Fingerprint, error) {
	if f.observeErr != nil {
		return rollout.Fingerprint{}, f.observeErr
	}
	return f.fp, nil
}
func (f *fakeTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	if f.unhealthyChecksum != "" && f.fp.Value == f.unhealthyChecksum {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy}, nil
	}
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
}

func newWatchFixture(t *testing.T, base string, spec RepoSpec, opts ...WatcherOption) (*Watcher, error) {
	t.Helper()
	db := openWatchTestStore(t)
	env, err := identity.NewEnvironmentID(identity.NewGenerator())
	mustWatch(t, err)
	spec.CatalogEnvironment = env
	opts = append(opts, WithCatalogDrift(deploy.New(engine.New(db, itarget.NewRegistry()), db), security.NewPolicy()))
	return NewWatcher(t.Context(), nil, base, []RepoSpec{spec}, opts...)
}

func TestWatcher_TickHintMatchesRepoOrAll(t *testing.T) {
	w := &Watcher{repos: []*watched{
		{spec: RepoSpec{Name: "east", URL: "https://github.com/acme/east.git"}},
		{spec: RepoSpec{Name: "west", URL: "https://github.com/acme/west.git"}},
	}}
	if got := w.matching("acme/east"); len(got) != 1 || got[0].spec.Name != "east" {
		t.Fatalf("matching hint = %+v, want east", got)
	}
	if got := w.matching("unknown/repo"); len(got) != 2 {
		t.Fatalf("unknown hint matched %d repos, want all 2", len(got))
	}
}

func TestWatcher_LeaderElectionSkipsNonLeader(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "leader.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	w1 := &Watcher{locks: newRepoLocks(), leases: db, owner: "one", leaseTTL: time.Minute, now: func() time.Time { return now }}
	w2 := &Watcher{locks: newRepoLocks(), leases: db, owner: "two", leaseTTL: time.Minute, now: func() time.Time { return now.Add(time.Second) }}

	if out := w1.Tick(context.Background()); len(out) != 0 {
		t.Fatalf("leader with no repos should produce no outcomes, got %+v", out)
	}
	out := w2.Tick(context.Background())
	if len(out) != 1 || out[0].Err != ErrNotLeader {
		t.Fatalf("non-leader outcome = %+v", out)
	}
	w2.now = func() time.Time { return now.Add(2 * time.Minute) }
	if out := w2.Tick(context.Background()); len(out) != 0 {
		t.Fatalf("expired leader lease should be acquirable, got %+v", out)
	}
}

func TestNewWatcher_ReclonesOverStaleDirectory(t *testing.T) {
	upstream := makeRepo(t, "{}")

	base := t.TempDir()
	stale := filepath.Join(base, "demo")
	if err := os.MkdirAll(filepath.Join(stale, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "leftover"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := RepoSpec{Name: "demo", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}}
	got, err := newWatchFixture(t, base, spec)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	if len(got.repos) != 1 {
		t.Fatalf("repo skipped after a stale directory: %d watched", len(got.repos))
	}
	if _, err := os.Stat(filepath.Join(stale, "leftover")); !os.IsNotExist(err) {
		t.Fatalf("stale content survived the re-clone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stale, "rollops.yaml")); err != nil {
		t.Fatalf("fresh checkout missing: %v", err)
	}
}

// A clone that fails leaves nothing behind that could block the next attempt.
func TestNewWatcher_FailedCloneLeavesNoDirectory(t *testing.T) {
	base := t.TempDir()

	spec := RepoSpec{Name: "gone", URL: "file://" + filepath.Join(base, "does-not-exist"), Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}}
	got, err := newWatchFixture(t, base, spec)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	if len(got.repos) != 1 || got.repos[0].src != nil {
		t.Fatalf("an unreachable repo should stay watched, uncloned: %+v", got.repos)
	}
	if _, err := os.Stat(filepath.Join(base, "gone")); !os.IsNotExist(err) {
		t.Fatalf("failed clone left a directory behind: %v", err)
	}
}

// A repo that cannot be cloned at startup is cloned on a later tick once it
// can be. Before, it was dropped until the daemon restarted: a GitHub App
// granted access to the repo after startup changed nothing, and the repo sat
// absent with no line after the first saying so.
func TestWatcher_RetriesAFailedCloneOnEveryTick(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	upstream := filepath.Join(t.TempDir(), "later")
	spec := RepoSpec{Name: "later", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}}
	got, err := newWatchFixture(t, t.TempDir(), spec, WithLogger(logf))
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	if !strings.Contains(strings.Join(logs, "\n"), "0 of 1 repo(s) cloned at startup; 1 awaiting clone") {
		t.Errorf("startup log must report the failed clone: %q", logs)
	}

	// The failure is named every tick, like any transient error, until it has
	// repeated stuckAfterCycles times; it is then escalated once and held quiet.
	for i := range stuckAfterCycles + 1 {
		out := got.Tick(context.Background())
		if len(out) != 1 || out[0].Err == nil || !strings.Contains(out[0].Err.Error(), "clone") {
			t.Fatalf("tick %d before the repo exists = %+v, want a clone error", i, out)
		}
		got.logOutcomes(out) // as tickAndRecord does
	}
	if !strings.Contains(strings.Join(logs, "\n"), "still failing") {
		t.Errorf("a lasting clone failure was never escalated: %q", logs)
	}
	before := len(logs)
	got.logOutcomes(got.Tick(context.Background()))
	if len(logs) != before {
		t.Errorf("an escalated clone failure is still logged every tick: %q", logs[before:])
	}

	if err := os.MkdirAll(upstream, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(upstream, "rollops.yaml"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "add", ".")
	gitRun(t, upstream, "commit", "-m", "init")

	out := got.Tick(context.Background())
	if len(out) != 1 || out[0].Err == nil || !strings.Contains(out[0].Err.Error(), "expected a v1 DesiredRelease") {
		t.Fatalf("tick after the repo appeared = %+v, want the v1 config check", out)
	}
	if !strings.Contains(strings.Join(logs[before:], "\n"), `repo "later" clone retry succeeded`) {
		t.Errorf("missing clone recovery in %v", logs[before:])
	}
	if !out[0].Changed || got.repos[0].src == nil {
		t.Errorf("the fresh clone was not processed: %+v", out[0])
	}
}

func newGitRepo(t *testing.T, content string) *git.Source {
	t.Helper()
	const relPath = "apps/web.yaml"
	bare := t.TempDir()
	gitRun(t, bare, "init", "--bare", "-b", "main")
	work := t.TempDir()
	gitRun(t, work, "init", "-b", "main")
	gitRun(t, work, "remote", "add", "origin", bare)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(work, relPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, relPath), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, "add", ".")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "init")
	gitRun(t, work, "push", "-u", "origin", "main")
	return git.Open(work, "main", git.Auth{})
}

type refusingPreflightTarget struct {
	fakeTarget
	checks  int
	refuses bool
}

var errMiddlewareForbidden = errors.New("(Forbidden): cannot create middlewares in API group traefik.io")

func (tgt *refusingPreflightTarget) Preflight(context.Context, rollout.Manifest) error {
	tgt.checks++
	if tgt.refuses {
		return errMiddlewareForbidden
	}
	return nil
}

func (tgt *refusingPreflightTarget) Apply(ctx context.Context, manifest rollout.Manifest) (targetv1.ApplyResult, error) {
	if tgt.refuses {
		return targetv1.ApplyResult{}, errMiddlewareForbidden
	}
	return tgt.fakeTarget.Apply(ctx, manifest)
}
