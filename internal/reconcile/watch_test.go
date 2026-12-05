package reconcile

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

const repoConfigV1 = `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: demo
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: low
    spec:
      x: 1
  strategy:
    type: rolling
`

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
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "rollops.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "init")
	return dir
}

func newWatcher(t *testing.T, fake *fakeTarget) *Watcher {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	id := 0
	eng := engine.New(db, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { id++; return "ro" }))
	rec := New(eng, audit.New(io.Discard))
	return &Watcher{rec: rec, locks: newRepoLocks()}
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

func TestWatcher_TickReconcilesFromGit(t *testing.T) {
	upstream := makeRepo(t, repoConfigV1)
	fake := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}} // drift vs desired
	w := newWatcher(t, fake)

	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}, src)

	results := w.Tick(context.Background())
	if len(results) != 1 {
		t.Fatalf("want 1 repo outcome, got %d", len(results))
	}
	r := results[0]
	if r.Err != nil {
		t.Fatalf("tick err: %v", r.Err)
	}
	if !r.Outcome.Drift || !r.Outcome.Reconciled {
		t.Fatalf("expected drift+reconcile, got %+v", r.Outcome)
	}
	if len(fake.applied) != 1 {
		t.Errorf("watcher should reconcile drift once, applied=%d", len(fake.applied))
	}
}

func TestWatcher_RolloutSetReconcilesIndependently(t *testing.T) {
	const setYAML = `apiVersion: rollops.klarlabs.de/v1
kind: RolloutSet
metadata: { name: web }
generators:
  - list:
      elements:
        - { name: east }
        - { name: west }
template:
  spec:
    target:
      kind: fake
      ref: "web@{{name}}"
      criticality: low
      spec: { x: 1 }
    strategy: { type: rolling }
`
	upstream := makeRepo(t, setYAML)
	east := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
	west := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "set.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(tgt config.Target) (testtarget.Double, error) {
		switch tgt.Ref {
		case "web@east":
			return east, nil
		case "web@west":
			return west, nil
		default:
			return &fakeTarget{}, nil
		}
	}))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	id := 0
	eng := engine.New(db, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { id++; return "ro" }))
	w := &Watcher{rec: New(eng, audit.New(io.Discard)), locks: newRepoLocks()}
	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Path: "rollops.yaml"}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}, src)

	out := w.Tick(context.Background())
	if len(out) != 2 {
		t.Fatalf("want 2 independent reconciles, got %d: %+v", len(out), out)
	}
	for _, o := range out {
		if o.Err != nil {
			t.Errorf("%s: %v", o.Repo, o.Err)
		}
	}
	if len(east.applied) != 1 || len(west.applied) != 1 {
		t.Errorf("each generated config must reconcile on its own: east=%d west=%d", len(east.applied), len(west.applied))
	}
}

func TestWatcher_DependsOnWaitsUntilPromoted(t *testing.T) {
	files := map[string]string{
		"app.yaml": `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: { name: app }
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: low
    spec: { x: 1 }
  strategy: { type: rolling }
  dependsOn: [demo/prod/db]
`,
		"db.yaml": `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: { name: db }
spec:
  target:
    kind: fake
    ref: demo/prod/db
    criticality: low
    spec: { x: 1 }
  strategy: { type: rolling }
`,
	}
	// app.yaml sorts before db.yaml — without topo-sort + wait, app would apply first.
	upstream := makeRepoFiles(t, files)
	appTgt := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
	dbTgt := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}

	store, err := sqlite.Open(filepath.Join(t.TempDir(), "dep.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(tgt config.Target) (testtarget.Double, error) {
		switch tgt.Ref {
		case "demo/prod/app":
			return appTgt, nil
		case "demo/prod/db":
			return dbTgt, nil
		default:
			return &fakeTarget{}, nil
		}
	}))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	id := 0
	eng := engine.New(store, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { id++; return "ro" }))
	w := &Watcher{rec: New(eng, audit.New(io.Discard)), locks: newRepoLocks()}
	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Path: "."}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}, src)

	out := w.Tick(context.Background())
	if len(out) != 2 {
		t.Fatalf("want 2 outcomes, got %d: %+v", len(out), out)
	}
	for _, o := range out {
		if o.Err != nil {
			t.Errorf("%s: %v", o.Repo, o.Err)
		}
	}
	if len(dbTgt.applied) != 1 {
		t.Errorf("db should apply first, applied=%d", len(dbTgt.applied))
	}
	if len(appTgt.applied) != 1 {
		t.Errorf("app should apply after db promoted in the same tick, applied=%d", len(appTgt.applied))
	}
}

func TestWatcher_DependsOnSkipsWhenMissing(t *testing.T) {
	const appYAML = `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: { name: app }
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: low
    spec: { x: 1 }
  strategy: { type: rolling }
  dependsOn: [demo/prod/db]
`
	upstream := makeRepo(t, appYAML)
	appTgt := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
	var logs []string
	w := newWatcher(t, appTgt)
	w.logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Path: "rollops.yaml"}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}, src)

	out := w.Tick(context.Background())
	if len(out) != 1 {
		t.Fatalf("want 1 outcome, got %d", len(out))
	}
	if out[0].Err != nil {
		t.Fatalf("skip must not be fatal: %v", out[0].Err)
	}
	sink := newFakeSink()
	recordTick(sink, 0, out)
	if sink.results["waiting_dependency"] != 1 || sink.results["insync"] != 0 {
		t.Fatalf("dependency wait metrics = %v", sink.results)
	}
	if len(appTgt.applied) != 0 {
		t.Fatalf("app must not apply while db is not promoted, applied=%d", len(appTgt.applied))
	}
	found := false
	for _, l := range logs {
		if strings.Contains(l, "dependsOn") && strings.Contains(l, "demo/prod/db") {
			found = true
		}
	}
	if !found {
		t.Errorf("skip must be logged, got %v", logs)
	}
}

func TestWatcher_RejectsDependencyCycles(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dependencies map[string]string
		diagnostic   string
	}{
		{name: "self", dependencies: map[string]string{"app": "app"}, diagnostic: "depend on itself"},
		{name: "mutual", dependencies: map[string]string{"app": "db", "db": "app"}, diagnostic: "cycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"unrelated.yaml": strings.ReplaceAll(repoConfigV1, "/app", "/unrelated")}
			for target, dependency := range tc.dependencies {
				files[target+".yaml"] = strings.ReplaceAll(repoConfigV1, "/app", "/"+target) +
					"  dependsOn: [demo/prod/" + dependency + "]\n"
			}
			upstream := makeRepoFiles(t, files)
			fake := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
			w := newWatcher(t, fake)
			src, err := git.Clone(t.Context(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
			if err != nil {
				t.Fatal(err)
			}
			w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Path: "."}}, src)
			out := w.Tick(t.Context())
			if len(out) != 1 || out[0].Err == nil || !strings.Contains(out[0].Err.Error(), tc.diagnostic) {
				t.Fatalf("want actionable dependency cycle error, got %+v", out)
			}
			if len(fake.applied) != 0 {
				t.Fatalf("invalid repository batch applied %d targets", len(fake.applied))
			}
		})
	}
}

func TestWatcher_TickHintMatchesRepoOrAll(t *testing.T) {
	cfg := func(name string) string {
		return strings.ReplaceAll(repoConfigV1, "demo/prod/app", "demo/prod/"+name)
	}
	upA := makeRepo(t, cfg("east"))
	upB := makeRepo(t, cfg("west"))
	east := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
	west := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "hint.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(tgt config.Target) (testtarget.Double, error) {
		switch tgt.Ref {
		case "demo/prod/east":
			return east, nil
		case "demo/prod/west":
			return west, nil
		default:
			return &fakeTarget{}, nil
		}
	}))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	id := 0
	eng := engine.New(db, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { id++; return "ro" }))
	w := &Watcher{rec: New(eng, audit.New(io.Discard)), locks: newRepoLocks()}

	srcA, err := git.Clone(context.Background(), "file://"+upA, "main", filepath.Join(t.TempDir(), "east"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	srcB, err := git.Clone(context.Background(), "file://"+upB, "main", filepath.Join(t.TempDir(), "west"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{
		Name: "east", URL: "https://github.com/acme/east.git",
		Ref: config.RepoRef{Path: "rollops.yaml"}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"},
	}, srcA)
	w.AddExisting(RepoSpec{
		Name: "west", URL: "https://github.com/acme/west.git",
		Ref: config.RepoRef{Path: "rollops.yaml"}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"},
	}, srcB)

	if out := w.TickHint(context.Background(), "acme/east"); len(out) != 1 || out[0].Repo != "east/rollops.yaml" {
		t.Fatalf("matching hint should tick only east, got %+v", out)
	}
	if len(east.applied) != 1 {
		t.Errorf("east applied=%d, want 1", len(east.applied))
	}
	if len(west.applied) != 0 {
		t.Errorf("west must not tick for an east hint, applied=%d", len(west.applied))
	}

	if out := w.TickHint(context.Background(), "unknown/repo"); len(out) != 2 {
		t.Fatalf("unknown hint should tick every watched repo, got %d: %+v", len(out), out)
	}
	if len(west.applied) != 1 {
		t.Errorf("unknown hint should still tick west (bounded by watch list), applied=%d", len(west.applied))
	}
}

func TestWatcher_PicksUpNewCommit(t *testing.T) {
	upstream := makeRepo(t, repoConfigV1)
	fake := &fakeTarget{}
	w := newWatcher(t, fake)

	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Path: "rollops.yaml"}}, src)

	// First tick deploys (create); fake now stamps the v1 checksum.
	w.Tick(context.Background())
	afterFirst := len(fake.applied)

	// Change desired state upstream → new checksum → next tick must reconcile.
	v2 := strings.Replace(repoConfigV1, "x: 1", "x: 2", 1)
	if err := os.WriteFile(filepath.Join(upstream, "rollops.yaml"), []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "commit", "-am", "v2")

	out := w.Tick(context.Background())
	if !out[0].Changed {
		t.Error("tick should detect the new commit")
	}
	if len(fake.applied) <= afterFirst {
		t.Errorf("new desired state should trigger a reconcile: %d -> %d", afterFirst, len(fake.applied))
	}
}

// orderLog records the interleaving of image scans and target applies across a
// tick, so a test can assert image automation for EVERY config runs before ANY
// reconcile (the decoupling that stops a blocked rollout starving another app's
// bump). Guarded because a reconcile could, in principle, run concurrently.
type orderLog struct {
	mu     sync.Mutex
	events []string
}

func (o *orderLog) add(e string) { o.mu.Lock(); o.events = append(o.events, e); o.mu.Unlock() }

// fakeScanner is a TagLister offering one newer minor tag (v1.0.0 -> v1.1.0) and
// recording each scan in the shared order log.
type fakeScanner struct{ log *orderLog }

func (f *fakeScanner) Tags(_ context.Context, _ string) ([]string, error) {
	f.log.add("scan")
	return []string{"v1.0.0", "v1.1.0"}, nil
}
func (f *fakeScanner) Digest(_ context.Context, _ string) (string, error) {
	return "sha256:" + strings.Repeat("a", 64), nil
}

// orderTarget is a fakeTarget that records each apply in the shared order log.
type orderTarget struct {
	fakeTarget
	log *orderLog
}

func (o *orderTarget) Apply(ctx context.Context, m rollout.Manifest) (targetv1.ApplyResult, error) {
	o.log.add("apply")
	return o.fakeTarget.Apply(ctx, m)
}

func imgConfig(name, image string) string {
	return `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: ` + name + `
spec:
  target:
    kind: fake
    ref: demo/prod/` + name + `
    criticality: low
    spec:
      x: 1
      image: ` + image + `
  strategy:
    type: rolling
  imagePolicy:
    mode: minor
`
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

// TestWatcher_ImageAutoDecoupledFromReconcile guards the fix: image automation for
// EVERY config must run before ANY reconcile in the same tick. Interleaving them
// (bump→deploy per config) let a slow/blocked progressive rollout for one app
// starve the image bumps of the apps after it in the loop — so a published tag
// sat undeployed indefinitely (observed: one app never auto-bumped). The order log
// makes the regression detectable even though the fake reconcile is instant: on the
// old code the order is scan,apply,scan,apply; the assertion below requires both
// scans before any apply.
func TestWatcher_ImageAutoDecoupledFromReconcile(t *testing.T) {
	upstream := makeRepoFiles(t, map[string]string{
		"app-a.yaml": imgConfig("app-a", "ghcr.io/acme/app-a:v1.0.0"),
		"app-b.yaml": imgConfig("app-b", "ghcr.io/acme/app-b:v1.0.0"),
	})

	log := &orderLog{}
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return &orderTarget{log: log}, nil }))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	id := 0
	eng := engine.New(db, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { id++; return "ro" }))
	w := &Watcher{rec: New(eng, audit.New(io.Discard)), locks: newRepoLocks(), imageAuto: &ImageAuto{Scanner: &fakeScanner{log: log}}}

	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Branch: "main", Path: "."}}, src)

	if out := w.Tick(context.Background()); len(out) != 2 {
		t.Fatalf("want 2 config outcomes, got %d: %+v", len(out), out)
	}

	// Every scan must precede every apply (decoupled phases). On the interleaved
	// code an apply appears before the second scan.
	firstApply, lastScan := -1, -1
	for i, e := range log.events {
		if e == "apply" && firstApply == -1 {
			firstApply = i
		}
		if e == "scan" {
			lastScan = i
		}
	}
	if got := len(log.events); got < 4 {
		t.Fatalf("want >=4 events (2 scan, 2 apply), got %d: %v", got, log.events)
	}
	if firstApply != -1 && firstApply < lastScan {
		t.Errorf("a reconcile ran before all image bumps — image automation is not decoupled: %v", log.events)
	}
	// And both configs really were bumped in Git.
	for _, name := range []string{"app-a.yaml", "app-b.yaml"} {
		data, _ := os.ReadFile(filepath.Join(src.Dir(), name))
		if !strings.Contains(string(data), "v1.1.0") {
			t.Errorf("%s not bumped to v1.1.0:\n%s", name, data)
		}
	}
}

// TestWatcher_ImageAutoLogsCoverageSummary asserts a per-tick summary names EVERY
// config and its image-automation decision, so a starved/stuck target is visible
// instead of silently indistinguishable from an up-to-date one.
func TestWatcher_ImageAutoLogsCoverageSummary(t *testing.T) {
	upstream := makeRepoFiles(t, map[string]string{
		"app-a.yaml": imgConfig("app-a", "ghcr.io/acme/app-a:v1.0.0"),
		"app-b.yaml": imgConfig("app-b", "ghcr.io/acme/app-b:v1.0.0"),
	})

	var logmu sync.Mutex
	var logs []string
	logf := func(f string, a ...any) { logmu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); logmu.Unlock() }

	db, err := sqlite.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return &fakeTarget{}, nil }))
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	id := 0
	eng := engine.New(db, reg, engine.WithClock(func() time.Time { return clock }), engine.WithIDGen(func() string { id++; return "ro" }))
	w := &Watcher{rec: New(eng, audit.New(io.Discard)), locks: newRepoLocks(), imageAuto: &ImageAuto{Scanner: &fakeScanner{log: &orderLog{}}}, logf: logf}

	src, err := git.Clone(context.Background(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Branch: "main", Path: "."}}, src)
	w.Tick(context.Background())

	var summary string
	for _, l := range logs {
		if strings.HasPrefix(l, "image automation demo:") && strings.Contains(l, "config(s)") {
			summary = l
		}
	}
	if summary == "" {
		t.Fatalf("no image-automation coverage summary logged; logs: %v", logs)
	}
	if !strings.Contains(summary, "2 config(s)") {
		t.Errorf("summary should count 2 configs: %q", summary)
	}
	for _, name := range []string{"app-a", "app-b"} {
		if !strings.Contains(summary, name) {
			t.Errorf("coverage summary must name %s (else a starved target is invisible): %q", name, summary)
		}
	}
}

func TestWatcher_ImageSummaryReportsFailedReconcile(t *testing.T) {
	upstream := makeRepo(t, imgConfig("app", "ghcr.io/acme/app:v1.1.0"))
	w := newWatcher(t, &fakeTarget{})
	w.imageAuto = &ImageAuto{Scanner: &fakeScanner{log: &orderLog{}}}
	var summary string
	w.logf = func(format string, args ...any) {
		if strings.HasPrefix(format, "image automation %s:") && strings.Contains(format, "config(s)") {
			summary = fmt.Sprintf(format, args...)
		}
	}
	src, err := git.Clone(t.Context(), "file://"+upstream, "main", filepath.Join(t.TempDir(), "co"), git.Auth{})
	if err != nil {
		t.Fatal(err)
	}
	spec := RepoSpec{URL: "file://" + upstream, Name: "demo", Ref: config.RepoRef{Branch: "main", Path: "."}}
	w.AddExisting(spec, src)
	// A store failure occurs before planning or applying the target.
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	w.rec = New(engine.New(db, itarget.NewRegistry()), nil)

	out := w.Tick(t.Context())
	if len(out) != 1 || out[0].Err == nil || !strings.Contains(out[0].Err.Error(), "database is closed") {
		t.Fatalf("tick = %+v, want store failure", out)
	}
	if !strings.Contains(summary, "app{image=git-current(v1.1.0),reconcile=failed}") {
		t.Fatalf("summary = %q, want distinct Git and failed reconcile states", summary)
	}
}

// #98: a target reported the same idle-looking verdict for ~1,100 consecutive
// reconciles over 18.5 hours while serving a stale image. Naming the wait every
// cycle makes it visible; it does not make cycle 1,100 distinguishable from
// cycle 1, and it is the later one that means something is wrong.
func TestWatcher_AwaitingStreakEscalates(t *testing.T) {
	w := &Watcher{}

	for i := 1; i < stuckAfterCycles; i++ {
		if got := w.noteAwaiting("acme", "a.yaml"); got != i {
			t.Fatalf("cycle %d: got count %d", i, got)
		}
	}
	if got := w.noteAwaiting("acme", "a.yaml"); got != stuckAfterCycles {
		t.Fatalf("streak should reach the escalation threshold, got %d", got)
	}

	// Separate configs must not share a streak, or one stuck target would drag
	// a healthy one over the threshold with it.
	if got := w.noteAwaiting("acme", "b.yaml"); got != 1 {
		t.Errorf("streaks are per config: got %d for a different path", got)
	}
	if got := w.noteAwaiting("other", "a.yaml"); got != 1 {
		t.Errorf("streaks are per repo: got %d for a different repo", got)
	}
}

// The streak is CONSECUTIVE, not cumulative. A target that alternates between
// waiting and deploying is working, and must never accumulate its way into an
// alert.
func TestWatcher_AwaitingStreakResets(t *testing.T) {
	w := &Watcher{}

	for i := 0; i < stuckAfterCycles-1; i++ {
		w.noteAwaiting("acme", "a.yaml")
	}
	w.clearAwaiting("acme", "a.yaml")

	if got := w.noteAwaiting("acme", "a.yaml"); got != 1 {
		t.Fatalf("a deploy or current verdict must reset the streak, got %d", got)
	}

	// Clearing something that was never waiting is a no-op, not a panic.
	w.clearAwaiting("never", "seen.yaml")
	(&Watcher{}).clearAwaiting("nil", "map.yaml")
}

// #154: a RolloutConfig deleted from the repo must be NAMED, not silently
// forgotten. The reported incident ran 19 hours with the Deployment serving
// nothing and no warning anywhere, because the watcher loads the world fresh
// each tick and never compares it with the last one.
func TestWatcher_ReportsVanishedConfig(t *testing.T) {
	upstream := makeRepoFiles(t, map[string]string{
		"a.yaml": repoConfigV1,
		"b.yaml": strings.ReplaceAll(strings.ReplaceAll(repoConfigV1, "name: demo", "name: other"), "demo/prod/app", "other/prod/app"),
	})
	fake := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
	w := newWatcher(t, fake)
	// Fire on the second absent tick so the test does not run ten of them; the
	// production threshold is stuckAfterCycles.
	w.orphans = newReaper(2)

	var logs []string
	w.logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }

	co := filepath.Join(t.TempDir(), "co")
	src, err := git.Clone(context.Background(), "file://"+upstream, "main", co, git.Auth{})
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Branch: "main", Path: "."}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}, src)

	w.Tick(context.Background()) // both declared

	// Retire b the way the incident did: delete the manifest and push.
	if err := os.Remove(filepath.Join(upstream, "b.yaml")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "add", "-A")
	gitRun(t, upstream, "commit", "-m", "retire b")

	w.Tick(context.Background()) // absent 1 — must stay silent
	for _, l := range logs {
		if strings.Contains(l, "orphaned target") {
			t.Fatalf("reported after a single absent tick: %q", l)
		}
	}

	w.Tick(context.Background()) // absent 2 — threshold
	var found string
	for _, l := range logs {
		if strings.Contains(l, "orphaned target") {
			found = l
		}
	}
	if found == "" {
		t.Fatalf("vanished config was never reported; logs=%v", logs)
	}
	if !strings.Contains(found, "b.yaml") {
		t.Errorf("report does not name the vanished config: %q", found)
	}
	// Post-#160 every apply labels resources, so the report must name how to
	// identify them — and that they will not be deleted without reapOnDelete.
	if !strings.Contains(found, "rollops.klarlabs.de/target=") {
		t.Errorf("report does not name the target label: %q", found)
	}
	if !strings.Contains(found, "reapOnDelete") {
		t.Errorf("report does not say deletion requires reapOnDelete: %q", found)
	}

	// And it must not repeat every tick thereafter.
	before := len(logs)
	w.Tick(context.Background())
	for _, l := range logs[before:] {
		if strings.Contains(l, "orphaned target") {
			t.Errorf("repeated the report on a later tick: %q", l)
		}
	}
}

// The clone directory is a cache of the remote, not state. A directory left by
// an interrupted clone must not wedge the repo: it used to fail every attempt
// with "destination path already exists and is not an empty directory", and
// because the node's /tmp outlives the container, a restart did not clear it.
func TestNewWatcher_ReclonesOverStaleDirectory(t *testing.T) {
	upstream := makeRepo(t, repoConfigV1)
	w := newWatcher(t, &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}})

	base := t.TempDir()
	stale := filepath.Join(base, "demo")
	if err := os.MkdirAll(filepath.Join(stale, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "leftover"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := RepoSpec{Name: "demo", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}}
	got, err := NewWatcher(context.Background(), w.rec, base, []RepoSpec{spec})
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
	w := newWatcher(t, &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}})
	base := t.TempDir()

	spec := RepoSpec{Name: "gone", URL: "file://" + filepath.Join(base, "does-not-exist"), Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}}
	got, err := NewWatcher(context.Background(), w.rec, base, []RepoSpec{spec})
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
	fake := &fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}
	w := newWatcher(t, fake)
	var logs []string
	logf := func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	upstream := filepath.Join(t.TempDir(), "later")
	spec := RepoSpec{Name: "later", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "rollops.yaml"}}
	got, err := NewWatcher(context.Background(), w.rec, t.TempDir(), []RepoSpec{spec}, WithLogger(logf), WithoutPreflight())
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
	if err := os.WriteFile(filepath.Join(upstream, "rollops.yaml"), []byte(repoConfigV1), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "add", ".")
	gitRun(t, upstream, "commit", "-m", "init")

	out := got.Tick(context.Background())
	if len(out) != 1 || out[0].Err != nil {
		t.Fatalf("tick after the repo appeared = %+v", out)
	}
	if !strings.Contains(strings.Join(logs[before:], "\n"), `repo "later" clone retry succeeded`) {
		t.Errorf("missing clone recovery in %v", logs[before:])
	}
	if !out[0].Changed || !out[0].Outcome.Reconciled {
		t.Errorf("the fresh clone was not reconciled: %+v", out[0])
	}
	if len(fake.applied) != 1 {
		t.Errorf("applied %d times, want 1", len(fake.applied))
	}
}

// rootRecorder is a fakeTarget that also preflights, recording the root each
// manifest was rendered against.
type rootRecorder struct {
	fakeTarget
	preflightRoots []string
}

func (r *rootRecorder) Preflight(_ context.Context, m rollout.Manifest) error {
	r.preflightRoots = append(r.preflightRoots, m.Root)
	return nil
}

// A config that is not at the checkout root (deploy/rollops.yaml) references
// its manifests relative to its own directory. The batch preflight must render
// it against that directory too: it once used the checkout root, so a
// kustomize path that applied cleanly was refused before it could.
func TestWatcher_PreflightResolvesAgainstTheConfigsDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	upstream := t.TempDir()
	gitRun(t, upstream, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(upstream, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upstream, "deploy", "rollops.yaml"), []byte(repoConfigV1), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "add", ".")
	gitRun(t, upstream, "commit", "-m", "init")

	rec := &rootRecorder{fakeTarget: fakeTarget{fp: rollout.Fingerprint{Value: "stale"}}}
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return rec, nil }))
	eng := engine.New(db, reg, engine.WithIDGen(func() string { return "ro" }))
	w := &Watcher{rec: New(eng, audit.New(io.Discard)), locks: newRepoLocks(), preflight: true}

	co := filepath.Join(t.TempDir(), "co")
	src, err := git.Clone(context.Background(), "file://"+upstream, "main", co, git.Auth{})
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	w.AddExisting(RepoSpec{Name: "demo", Ref: config.RepoRef{Branch: "main", Path: "deploy/rollops.yaml"}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}, src)

	results := w.Tick(context.Background())
	if len(results) != 1 || results[0].Err != nil {
		t.Fatalf("tick = %+v", results)
	}
	want := filepath.Join(src.Dir(), "deploy")
	if len(rec.preflightRoots) != 1 || rec.preflightRoots[0] != want {
		t.Errorf("preflight rendered against %v, want [%s]", rec.preflightRoots, want)
	}
	if len(rec.applied) != 1 || rec.applied[0].Root != want {
		t.Fatalf("applied = %+v, want one apply rendered against %s", rec.applied, want)
	}
}
