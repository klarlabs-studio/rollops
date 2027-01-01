package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

var ErrNotLeader = errors.New("watch: not reconcile leader")

// RepoSpec declares one watched repo: where it lives, how to authenticate, the
// and its v1 desired release bindings.
type RepoSpec struct {
	Name string
	URL  string
	Ref  config.RepoRef // branch + path (defaults applied)
	Auth git.Auth
	// CatalogEnvironment binds a DesiredRelease watch to an operator-selected environment.
	CatalogEnvironment identity.EnvironmentID
	CatalogBatch       []CatalogBatchEntry
	CatalogMode        config.CatalogMode
	CatalogMarkerOnly  bool
	// AdmissionKeyFile, when set, is the public key this watch's declared
	// releases are verified with instead of the fleet admission's (ADR-0013).
	// It comes from the operator's watch configuration only.
	AdmissionKeyFile string
}

// Watcher watches N repos and reconciles each on every tick — the always-on
// brain. Each tick pulls the latest desired state from Git (poll, which
// doubles as the drift heartbeat) and reconciles. A GitHub HMAC webhook
// calls TickHint for the matching repo (or every watched repo when the
// payload does not name one). Poll remains the safety net. Repos are
// independent and serialized per repo.
type Watcher struct {
	audit     *audit.Logger
	baseDir   string
	repos     []*watched
	locks     *repoLocks
	leases    store.LeaseStore
	owner     string
	leaseTTL  time.Duration
	now       func() time.Time
	logf      func(format string, args ...any)
	imageAuto *ImageAuto
	admission deploy.Admission
	// watchKeyAdmission derives the admission for a watch with its own key.
	watchKeyAdmission func(keyPath string) deploy.Admission
	metrics           MetricsSink
	catalog           *catalogDriftWatch

	// failures tracks consecutive errors and delays retries after a permanent refusal.
	failures *failStreak
	// imageReports keeps image automation from logging the same result every poll.
	imageReports *imageReports
	// recordFailures tracks drift checks whose result could not be recorded.
	recordFailures *failStreak
}

const stuckAfterCycles = 10

// watched is one repo of the watch list. src is nil until its clone succeeds:
// a repo that could not be cloned stays on the list and is cloned again on
// every tick, so access granted later (a GitHub App installation, a deploy
// key) takes effect without a restart.
type watched struct {
	spec RepoSpec
	src  *git.Source
}

type WatcherOption func(*Watcher)

func WithLeaderElection(leases store.LeaseStore, owner string, ttl time.Duration) WatcherOption {
	return func(w *Watcher) {
		w.leases = leases
		w.owner = owner
		w.leaseTTL = ttl
	}
}

// WithLogger sets a logger for per-tick reconcile outcomes (errors, applied
// drifts). Without it, the loop reconciles silently.
func WithLogger(logf func(format string, args ...any)) WatcherOption {
	return func(w *Watcher) { w.logf = logf }
}

// WithImageAutomation enables registry-poll image automation: before each
// reconcile, configs with an imagePolicy are scanned for newer tags and bumped
// back to Git.
func WithImageAutomation(ia *ImageAuto) WatcherOption {
	return func(w *Watcher) { w.imageAuto = ia }
}

// NewWatcher clones each repo into baseDir and returns a ready watcher. A repo
// whose clone fails is kept and retried on every tick.
func NewWatcher(ctx context.Context, auditLog *audit.Logger, baseDir string, specs []RepoSpec, opts ...WatcherOption) (*Watcher, error) {
	w := &Watcher{audit: auditLog, baseDir: baseDir, locks: newRepoLocks(), owner: "watcher", leaseTTL: 2 * time.Minute,
		now: time.Now, failures: newFailStreak(stuckAfterCycles), imageReports: newImageReports(),
		recordFailures: newFailStreak(stuckAfterCycles)}
	for _, opt := range opts {
		opt(w)
	}
	environments := make(map[identity.EnvironmentID]string)
	for _, s := range specs {
		switch s.CatalogMode {
		case config.CatalogOff:
			continue
		case "", config.CatalogDetect, config.CatalogAlert, config.CatalogReconcile:
		default:
			return nil, fmt.Errorf("watch: repo %q has an invalid catalogMode", s.Name)
		}
		entries, err := catalogWatchEntries(s)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("watch: repo %q needs a catalog environment or batch", s.Name)
		}
		if w.catalog == nil || w.catalog.policy == nil {
			return nil, fmt.Errorf("watch: repo %q needs a catalog service and policy", s.Name)
		}
		for _, entry := range entries {
			if prior, ok := environments[entry.Environment]; ok {
				return nil, fmt.Errorf("watch: repos %q and %q select the same catalog environment", prior, s.Name)
			}
			environments[entry.Environment] = s.Name
		}
	}
	cloned := 0
	for _, s := range specs {
		if s.CatalogMode == config.CatalogOff {
			continue
		}
		s.Ref = s.Ref.WithDefaults()
		r := &watched{spec: s}
		w.repos = append(w.repos, r)
		// One unreachable repo must not take the whole daemon down: the other
		// repos still reconcile, and this one is cloned again on every tick
		// (tickOne), where a lasting failure is logged once and then held quiet.
		if err := w.clone(ctx, r); err == nil {
			cloned++
		} else if w.logf != nil {
			w.logf("watch: repo %q not cloned, retrying every tick: %v", s.Name, err)
		}
	}
	if w.logf != nil {
		w.logf("watch: %d of %d repo(s) cloned at startup; %d awaiting clone", cloned, len(w.repos), len(w.repos)-cloned)
	}
	return w, nil
}

// clone checks r out into its cache directory under baseDir.
func (w *Watcher) clone(ctx context.Context, r *watched) error {
	dir := filepath.Join(w.baseDir, r.spec.Name)
	// The directory is a cache of the remote, owned by this watcher. Whatever
	// an interrupted run left in it would make git refuse to clone, and as
	// baseDir usually outlives the container, no restart would clear it.
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear stale clone directory: %w", err)
	}
	src, err := git.Clone(ctx, r.spec.URL, r.spec.Ref.Branch, dir, r.spec.Auth)
	if err != nil {
		_ = os.RemoveAll(dir) // a partial checkout must not block the next attempt
		return err
	}
	r.src = src
	return nil
}

// Outcome reports v1 drift and the execution it triggered.
type Outcome struct {
	Drift      bool
	Reconciled bool
	Rollout    *rollout.Rollout
}

// RepoOutcome is the result of reconciling one watched repo on a tick.
type RepoOutcome struct {
	Repo                  string
	Changed               bool // git HEAD moved this tick
	Outcome               Outcome
	WaitingOn             string // dependency target ref that is not yet promoted
	ImageAutomation       ImageOutcome
	ImageAutomationReason string
	Err                   error
	held                  bool // the previous failure is still within its retry delay
}

// Tick pulls and reconciles every watched repo once. Per-repo errors are
// captured in the result, not fatal to the others.
func (w *Watcher) Tick(ctx context.Context) []RepoOutcome {
	return w.TickHint(ctx, "")
}

// TickHint is Tick filtered by a GitHub webhook repo hint (owner/repo or a
// remote URL). An empty or unmatched hint ticks every watched repo — still
// bounded by the watch list, never an unbounded fan-out.
func (w *Watcher) TickHint(ctx context.Context, repoHint string) []RepoOutcome {
	if w.leases != nil {
		ok, err := w.leases.AcquireLease(ctx, "reconcile:leader", w.owner, w.leaseTTL, w.now().UTC())
		if err != nil {
			return []RepoOutcome{{Err: fmt.Errorf("watch: acquire leader lease: %w", err)}}
		}
		if !ok {
			w.forgetFailures()
			return []RepoOutcome{{Err: ErrNotLeader}}
		}
	}
	repos := w.matching(repoHint)
	out := make([]RepoOutcome, 0, len(repos))
	for _, r := range repos {
		out = append(out, w.tickOne(ctx, r)...)
	}
	return out
}

func (w *Watcher) matching(hint string) []*watched {
	if strings.TrimSpace(hint) == "" {
		return w.repos
	}
	matched := make([]*watched, 0, 1)
	for _, r := range w.repos {
		if git.SameRepo(r.spec.URL, hint) {
			matched = append(matched, r)
		}
	}
	if len(matched) == 0 {
		return w.repos
	}
	return matched
}

func (w *Watcher) tickOne(ctx context.Context, r *watched) []RepoOutcome {
	release, ok := w.locks.tryAcquire(r.spec.Name)
	if !ok {
		return []RepoOutcome{{Repo: r.spec.Name, Err: fmt.Errorf("watch: repo %s busy", r.spec.Name)}}
	}
	defer release()

	cloned := false
	if r.src == nil {
		// Logged by logOutcomes through failStreak: the first failure is named,
		// identical ones after it are held quiet, so retrying every tick does
		// not repeat the same line every interval.
		if err := w.clone(ctx, r); err != nil {
			return []RepoOutcome{{Repo: r.spec.Name, Err: fmt.Errorf("watch: clone: %w", err)}}
		}
		cloned = true
		if w.logf != nil {
			w.logf("watch: repo %q clone retry succeeded", r.spec.Name)
		}
	}
	changed, _, err := r.src.Pull(ctx)
	if err != nil {
		return []RepoOutcome{{Repo: r.spec.Name, Err: fmt.Errorf("watch: pull: %w", err)}}
	}
	// A fresh checkout is new desired state, however HEAD compares.
	changed = changed || cloned
	if len(r.spec.CatalogBatch) > 0 {
		return w.tickCatalogBatch(ctx, r, changed)
	}
	return []RepoOutcome{w.tickCatalog(ctx, r, changed)}
}

// Run reconciles all repos on each interval tick until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	w.tickAndRecord(ctx) // reconcile immediately on start
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.tickAndRecord(ctx)
		}
	}
}

// tickAndRecord runs one tick, logs it, and records it to the metrics sink.
func (w *Watcher) tickAndRecord(ctx context.Context) {
	start := time.Now()
	outcomes := w.Tick(ctx)
	w.logOutcomes(outcomes)
	recordTick(w.metrics, time.Since(start), outcomes)
	w.recordInFlight(ctx)
}

// logOutcomes surfaces each tick's result so an operator sees reconcile errors
// and applied drifts instead of a silent loop. Not-leader is expected on the
// non-leader instances, so it is left quiet.
func (w *Watcher) logOutcomes(outcomes []RepoOutcome) {
	if w.logf == nil {
		return
	}
	for _, o := range outcomes {
		switch {
		case o.held:
			// Reporting a held failure must not restart its retry delay.
		case o.Err != nil && !errors.Is(o.Err, ErrNotLeader):
			switch w.failures.noteError(o.Repo, o.Err) {
			case failEscalate:
				if isPermanentFailure(o.Err) {
					w.logf("reconcile %s: PERMANENT — %v (retry delayed up to %s)", o.Repo, o.Err, permanentHoldFor)
					w.reportPermanentFailure(o.Repo, o.Err.Error())
				} else {
					w.logf("reconcile %s: still failing after %d identical ticks — %v", o.Repo, stuckAfterCycles, o.Err)
				}
			case failFresh:
				w.logf("reconcile %s: %v", o.Repo, o.Err)
			case failRemind:
				w.logf("reconcile %s: still failing for %s — %v", o.Repo, w.failures.failingFor(o.Repo).Round(time.Minute), o.Err)
			case failQuiet:
				// Same refusal already named. Silence is the feature (#182).
			}
		case o.Outcome.Reconciled && o.Outcome.Rollout != nil:
			w.failures.clear(o.Repo)
			w.logf("reconcile %s: %s → %s", o.Repo, o.Outcome.Rollout.TargetRef, o.Outcome.Rollout.Phase)
		case o.Outcome.Drift && o.Outcome.Rollout != nil:
			w.failures.clear(o.Repo)
			w.logf("reconcile %s: drift on %s → %s", o.Repo, o.Outcome.Rollout.TargetRef, o.Outcome.Rollout.Phase)
		case o.Err == nil:
			w.failures.clear(o.Repo)
		}
	}
}

// repoLocks serializes reconciles per repo (independent repos run in parallel up
// to the caller's scheduling).
type repoLocks struct {
	mu   chan struct{}
	held map[string]bool
}

func newRepoLocks() *repoLocks {
	l := &repoLocks{mu: make(chan struct{}, 1), held: map[string]bool{}}
	l.mu <- struct{}{}
	return l
}

func (l *repoLocks) tryAcquire(key string) (func(), bool) {
	<-l.mu
	if l.held[key] {
		l.mu <- struct{}{}
		return nil, false
	}
	l.held[key] = true
	l.mu <- struct{}{}
	return func() {
		<-l.mu
		delete(l.held, key)
		l.mu <- struct{}{}
	}, true
}

// preflightRefusal preserves one-line reporting while retaining target errors.
type preflightRefusal struct {
	message string
	causes  []error
}

func (e *preflightRefusal) Error() string   { return e.message }
func (e *preflightRefusal) Unwrap() []error { return e.causes }
