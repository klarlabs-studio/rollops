package grpcapi

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

// A pre-deploy database hook runs once per deployment, before the first
// target write, and any outcome but a confirmed completion stops the
// deployment before that write (#422).

const (
	hookTarget   = "checkout/dev/app"
	hookLeaseKey = "target:" + hookTarget
	// hookLeaseTTL is short enough that a hook outlasts it within a test,
	// and long enough that a busy machine does not miss a renewal by itself.
	hookLeaseTTL = 3 * time.Second
)

// faultyLeases is the engines' store: renewing a lease fails while
// failLease says so, as a busy database would.
type faultyLeases struct {
	*sqlite.Store
	failLease func() bool
}

func (s faultyLeases) AcquireLease(ctx context.Context, key, owner string, ttl time.Duration, now time.Time) (bool, error) {
	if s.failLease != nil && s.failLease() {
		return false, errors.New("sqlite: lease begin: database is locked")
	}
	return s.Store.AcquireLease(ctx, key, owner, ttl, now)
}

func (s faultyLeases) RenewLease(ctx context.Context, key, owner string, ttl time.Duration, now time.Time) (bool, error) {
	if s.failLease != nil && s.failLease() {
		return false, errors.New("sqlite: lease begin: database is locked")
	}
	return s.Store.RenewLease(ctx, key, owner, ttl, now)
}

type hookDeployment struct {
	db     *sqlite.Store
	target *recordingDeploymentTarget
	engine func(owner string, opts ...engine.Option) *engine.Engine
	plan   plan.DeploymentPlan
	svc    deploy.DeploymentService
	actor  rollout.Identity
	cmd    deploy.PlanCommand
	// hook is what the registered command does when the engine runs it;
	// hooks, by command path, overrides it for one command.
	hook  func(ctx context.Context) error
	hooks map[string]func(ctx context.Context) error
	// calls counts runs per command path.
	calls sync.Map
	// leaseFaults counts down: while positive, each lease renewal fails
	// once. Negative fails every renewal.
	leaseFaults atomic.Int64
}

// newHookDeployment promotes a baseline release, then plans the next one,
// whose release names a pre-deploy hook. The engines share one store and one
// target, as two rollopsd processes would.
func newHookDeployment(t *testing.T, leaseTTL, hookTimeout time.Duration) *hookDeployment {
	t.Helper()
	return newHookDeploymentWith(t, leaseTTL, release.DatabaseHooks{
		Forward:            release.DatabaseCommand{Command: "backup", Timeout: hookTimeout},
		When:               release.DatabasePreDeploy,
		BackwardCompatible: true,
	}, false)
}

// newHookDeploymentWith is newHookDeployment for any reviewed hooks. The
// registered commands are /usr/bin/<name>.
func newHookDeploymentWith(t *testing.T, leaseTTL time.Duration, hooks release.DatabaseHooks, automaticRollback bool) *hookDeployment {
	t.Helper()
	t.Setenv(config.DatabaseCommandsEnv, `{`+
		`"backup":{"`+hookTarget+`":["/usr/bin/backup","private-arguments"]},`+
		`"contract":{"`+hookTarget+`":["/usr/bin/contract","private-arguments"]},`+
		`"restore":{"`+hookTarget+`":["/usr/bin/restore","private-arguments"]}}`)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "deploy.db"))
	mustDeploy(t, err)
	t.Cleanup(func() { _ = db.Close() })
	h := &hookDeployment{db: db, target: &recordingDeploymentTarget{trackAppliedFingerprint: true}}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return h.target, nil }))
	runner := databaseRunnerFunc(func(ctx context.Context, args []string) error {
		n, _ := h.calls.LoadOrStore(args[0], new(atomic.Int64))
		n.(*atomic.Int64).Add(1)
		if run, ok := h.hooks[args[0]]; ok {
			return run(ctx)
		}
		if h.hook == nil {
			return errors.New("no hook expected")
		}
		return h.hook(ctx)
	})
	h.engine = func(owner string, opts ...engine.Option) *engine.Engine {
		leases := faultyLeases{Store: db, failLease: func() bool {
			n := h.leaseFaults.Load()
			if n > 0 {
				return h.leaseFaults.CompareAndSwap(n, n-1)
			}
			return n < 0
		}}
		return engine.New(leases, reg, append([]engine.Option{engine.WithLeaseOwner(owner), engine.WithLeaseTTL(leaseTTL),
			engine.WithDatabaseRollbackRunner(runner)}, opts...)...)
	}

	ctx := t.Context()
	h.actor = rollout.Identity{Kind: "human", Name: "release-operator"}
	principal := identity.Principal{ID: h.actor.Name, Type: identity.PrincipalHuman}
	env, initial, _ := seedDeployment(t, db, principal)
	h.svc = deploy.New(h.engine("engine-a"), db)
	cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: initial.ID, Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour}
	baseline, err := h.svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	_, err = h.svc.ApplyStoredPlan(ctx, baseline.ID, h.actor, allowAnyTarget)
	mustDeploy(t, err)
	_, err = h.svc.Engine.PromoteAdmitted(ctx, baseline.ID, h.actor, "")
	mustDeploy(t, err)

	next := registerNextDeploymentRelease(t, db, principal, initial)
	next.Database = hooks
	next.ID, next.Version = "", "1.1.1"
	next, err = release.New(identity.NewGenerator(), identity.NewSystemClock(), principal, next)
	mustDeploy(t, err)
	mustDeploy(t, db.Releases().Create(ctx, next))
	cmd.ReleaseID = next.ID
	cmd.AutomaticRollback = automaticRollback
	h.cmd = cmd
	h.plan, err = h.svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	if len(h.target.applied) != 1 {
		t.Fatalf("baseline wrote the target %d times, want 1", len(h.target.applied))
	}
	return h
}

func allowAnyTarget(config.Target) error { return nil }

// callsOf is how often the registered command at path ran.
func (h *hookDeployment) callsOf(path string) int64 {
	n, ok := h.calls.Load(path)
	if !ok {
		return 0
	}
	return n.(*atomic.Int64).Load()
}

// requireNoNewWrite fails unless the target still holds only the baseline.
func (h *hookDeployment) requireNoNewWrite(t *testing.T) {
	t.Helper()
	if n := len(h.target.applied); n != 1 {
		t.Fatalf("the target was written %d times, want only the baseline's write: the deployment went on past its database hook", n)
	}
}

func (h *hookDeployment) requirePhase(t *testing.T, want rollout.Phase) {
	t.Helper()
	r, err := h.db.LoadRollout(t.Context(), string(h.plan.ID))
	mustDeploy(t, err)
	if r.Phase != want {
		t.Fatalf("deployment phase = %s, want %s", r.Phase, want)
	}
}

func TestAFailedPreDeployHookFailsTheDeploymentBeforeAnyWrite(t *testing.T) {
	h := newHookDeployment(t, 2*time.Minute, 0)
	h.hook = func(context.Context) error { return errors.New("private backup output") }

	if _, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget); err == nil {
		t.Fatal("a deployment whose backup failed was applied")
	}
	h.requireNoNewWrite(t)
	h.requirePhase(t, rollout.PhaseFailed)
}

func TestAPreDeployHookThatTimesOutIsStoppedAndFailsBeforeAnyWrite(t *testing.T) {
	h := newHookDeployment(t, 2*time.Minute, 100*time.Millisecond)
	stopped := make(chan error, 1)
	h.hook = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			stopped <- ctx.Err()
			return ctx.Err()
		case <-time.After(30 * time.Second):
			return nil
		}
	}

	if _, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget); err == nil {
		t.Fatal("a deployment whose backup timed out was applied")
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the hook was stopped by %v, want its timeout", err)
		}
	default:
		t.Fatal("the hook was not stopped at its timeout")
	}
	h.requireNoNewWrite(t)
	h.requirePhase(t, rollout.PhaseFailed)
}

// The process that ran the hook stops while the hook is running. Another
// rollopsd on the same store recovers the deployment: what the hook did is
// unknown, so it fails, and nothing writes the target.
func TestADeploymentInterruptedDuringItsHookFailsWithoutAWrite(t *testing.T) {
	h := newHookDeployment(t, hookLeaseTTL, 0)
	running := make(chan struct{})
	h.hook = func(context.Context) error {
		close(running)
		runtime.Goexit() // the process stops here; nothing after the hook runs
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.svc.ApplyStoredPlan(context.WithoutCancel(t.Context()), h.plan.ID, h.actor, allowAnyTarget)
	}()
	<-running
	<-done

	r, err := h.db.LoadRollout(t.Context(), string(h.plan.ID))
	mustDeploy(t, err)
	if r.Phase != rollout.PhaseDeploying || len(r.ReviewedDatabase) == 0 {
		t.Fatalf("the interrupted deployment was not left mid-hook: phase=%s", r.Phase)
	}
	// Nothing of the stopped call may keep the target: after a lease
	// period, another engine takes it.
	time.Sleep(hookLeaseTTL + hookLeaseTTL/2)
	taken, err := h.db.AcquireLease(t.Context(), hookLeaseKey, "engine-c", hookLeaseTTL, time.Now().UTC())
	mustDeploy(t, err)
	if !taken {
		t.Fatal("the stopped call still renews the target lease: nobody else can ever take the target")
	}
	mustDeploy(t, h.db.ReleaseLease(t.Context(), hookLeaseKey, "engine-c"))
	restarted := h.engine("engine-b")
	deadline := time.Now().Add(30 * time.Second)
	for {
		mustDeploy(t, restarted.RecoverStoredDeployments(t.Context()))
		r, err = h.db.LoadRollout(t.Context(), string(h.plan.ID))
		mustDeploy(t, err)
		if r.Phase != rollout.PhaseDeploying || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.requireNoNewWrite(t)
	h.requirePhase(t, rollout.PhaseFailed)
}

// A hook may run up to 30 minutes; the target lease lasts far less. The
// engine keeps the lease while the hook runs, and if it loses it anyway, it
// stops before the first target write.
func TestThePreDeployHookKeepsTheTargetLease(t *testing.T) {
	const ttl = hookLeaseTTL
	t.Run("kept while the hook outlasts the lease", func(t *testing.T) {
		h := newHookDeployment(t, ttl, 0)
		var taken bool
		h.hook = func(ctx context.Context) error {
			time.Sleep(ttl + ttl/2)
			var err error
			taken, err = h.db.AcquireLease(ctx, hookLeaseKey, "engine-b", ttl, time.Now().UTC())
			return err
		}

		_, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget)
		if taken {
			t.Fatal("another engine took the target while the hook still ran: the lease expired under it")
		}
		mustDeploy(t, err)
		if len(h.target.applied) != 2 {
			t.Fatalf("the target was written %d times, want the baseline and this deployment", len(h.target.applied))
		}
	})
	t.Run("kept through a renewal that fails once", func(t *testing.T) {
		h := newHookDeployment(t, ttl, 0)
		var taken bool
		h.hook = func(ctx context.Context) error {
			h.leaseFaults.Store(1)
			time.Sleep(ttl + ttl/2)
			var err error
			taken, err = h.db.AcquireLease(ctx, hookLeaseKey, "engine-b", ttl, time.Now().UTC())
			return err
		}

		_, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget)
		if taken {
			t.Fatal("another engine took the target after one failed renewal")
		}
		mustDeploy(t, err)
		if h.leaseFaults.Load() != 0 {
			t.Fatal("the failing renewal was never attempted")
		}
		if len(h.target.applied) != 2 {
			t.Fatalf("one failed renewal stopped the deployment: the target was written %d times, want 2", len(h.target.applied))
		}
	})
	t.Run("lost when no renewal succeeds for a lease period", func(t *testing.T) {
		h := newHookDeployment(t, ttl, 0)
		h.hook = func(context.Context) error {
			h.leaseFaults.Store(-1)
			time.Sleep(ttl + ttl/2)
			return nil
		}

		_, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget)
		if !errors.Is(err, engine.ErrTargetBusy) {
			t.Fatalf("apply without a renewal for a lease period = %v, want ErrTargetBusy", err)
		}
		h.requireNoNewWrite(t)
	})
	t.Run("lost during the hook", func(t *testing.T) {
		h := newHookDeployment(t, ttl, 0)
		h.hook = func(ctx context.Context) error {
			if err := h.db.ReleaseLease(ctx, hookLeaseKey, "engine-a"); err != nil {
				return err
			}
			taken, err := h.db.AcquireLease(ctx, hookLeaseKey, "engine-b", time.Hour, time.Now().UTC())
			if err != nil || !taken {
				t.Errorf("the other engine could not take the free target: taken=%v err=%v", taken, err)
			}
			return err
		}

		_, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget)
		if !errors.Is(err, engine.ErrTargetBusy) {
			t.Fatalf("apply after losing the target = %v, want ErrTargetBusy", err)
		}
		h.requireNoNewWrite(t)
	})
}

// The caller's context ends while the hook runs. The deployment stops before
// any write and at once, without waiting out lease retries. It stays
// deploying, as before #422: the cancelled call cannot record anything, so
// recovery fails it.
func TestCancellingTheCallerDuringTheHookStopsBeforeAnyWrite(t *testing.T) {
	const ttl = hookLeaseTTL
	h := newHookDeployment(t, ttl, 0)
	ctx, cancel := context.WithCancel(t.Context())
	h.hook = func(hookCtx context.Context) error {
		cancel()
		<-hookCtx.Done()
		return hookCtx.Err()
	}

	started := time.Now()
	_, err := h.svc.ApplyStoredPlan(ctx, h.plan.ID, h.actor, allowAnyTarget)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("apply after the caller cancelled = %v, want context.Canceled", err)
	}
	// Waiting out lease retries would take a full lease period; a slow
	// machine does not get there by itself.
	if took := time.Since(started); took >= ttl {
		t.Fatalf("apply took %s after the caller cancelled, want it to stop well before a lease period", took)
	}
	h.requireNoNewWrite(t)
	h.requirePhase(t, rollout.PhaseDeploying)

	mustDeploy(t, h.engine("engine-b").RecoverStoredDeployments(t.Context()))
	h.requireNoNewWrite(t)
	h.requirePhase(t, rollout.PhaseFailed)
}

const (
	contractHook = "/usr/bin/contract"
	restoreHook  = "/usr/bin/restore"
	backupHook   = "/usr/bin/backup"
)

func postPromoteHooks(timeout time.Duration) release.DatabaseHooks {
	return release.DatabaseHooks{
		Forward:            release.DatabaseCommand{Command: "contract", Timeout: timeout},
		When:               release.DatabasePostPromote,
		BackwardCompatible: true,
	}
}

func reverseHooks() release.DatabaseHooks {
	return release.DatabaseHooks{
		Forward:            release.DatabaseCommand{Command: "backup"},
		Reverse:            release.DatabaseCommand{Command: "restore"},
		When:               release.DatabasePreDeploy,
		BackwardCompatible: true,
	}
}

// applied applies the planned deployment; it is then verifying.
func (h *hookDeployment) applied(t *testing.T) *hookDeployment {
	t.Helper()
	_, err := h.svc.ApplyStoredPlan(t.Context(), h.plan.ID, h.actor, allowAnyTarget)
	mustDeploy(t, err)
	return h
}

func (h *hookDeployment) promoteAs(ctx context.Context, owner, reason string) (rollout.Rollout, error) {
	return h.engine(owner).PromoteAdmitted(ctx, h.plan.ID, h.actor, reason)
}

func (h *hookDeployment) checkpoint(t *testing.T) string {
	t.Helper()
	r, err := h.db.LoadRollout(t.Context(), string(h.plan.ID))
	mustDeploy(t, err)
	return string(r.ReviewedDatabase)
}

// stealLease gives the target to engine-b while engine-a still works.
func (h *hookDeployment) stealLease(ctx context.Context, t *testing.T) {
	if err := h.db.ReleaseLease(ctx, hookLeaseKey, "engine-a"); err != nil {
		t.Error(err)
	}
	if taken, err := h.db.AcquireLease(ctx, hookLeaseKey, "engine-b", time.Hour, time.Now().UTC()); err != nil || !taken {
		t.Errorf("engine-b could not take the free target: taken=%v err=%v", taken, err)
	}
}

func (h *hookDeployment) freeLease(t *testing.T, owner string) {
	t.Helper()
	mustDeploy(t, h.db.ReleaseLease(t.Context(), hookLeaseKey, owner))
}
