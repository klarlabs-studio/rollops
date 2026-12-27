package grpcapi

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

// slowBackgroundReads is the engine's store. A rollout read on the service's
// lifetime context, which only a catalogue worker uses after it has answered
// the caller, is slowed down and counted while it runs.
type slowBackgroundReads struct {
	*sqlite.Store
	lifetime context.Context
	inUse    atomic.Int64
	entered  chan struct{}
	once     sync.Once
}

func (s *slowBackgroundReads) LoadRollout(ctx context.Context, id string) (rollout.Rollout, error) {
	if ctx == s.lifetime {
		s.inUse.Add(1)
		defer s.inUse.Add(-1)
		s.once.Do(func() { close(s.entered) })
		time.Sleep(100 * time.Millisecond)
	}
	return s.Store.LoadRollout(ctx, id)
}

// A catalogue worker keeps working after it has answered the caller: after
// a refused apply it looks for an automatic rollback. The test that built the
// service must wait for it before its store closes and its temp directory is
// removed, as rollopsd waits for it before closing its store. Otherwise the
// worker's read races the cleanup, and SQLite's WAL files appear and vanish
// while the directory is emptied ("TempDir RemoveAll cleanup: directory not
// empty", CI run 52037892842).
func TestCatalogWorkersFinishBeforeTheTestStoreCloses(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "deploy.db"))
	mustDeploy(t, err)
	t.Cleanup(func() { _ = db.Close() })
	store := &slowBackgroundReads{Store: db, lifetime: ctx, entered: make(chan struct{})}
	// Runs right before db.Close: nothing may still be reading.
	t.Cleanup(func() {
		if n := store.inUse.Load(); n != 0 {
			t.Errorf("%d catalogue worker reads still run while the test closes its store", n)
		}
	})
	target := &recordingDeploymentTarget{fingerprint: "external marker"}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	eng := engine.New(store, reg)

	principal := identity.Principal{ID: "felix", Type: identity.PrincipalHuman}
	actor := rollout.Identity{Kind: "human", Name: "felix"}
	env, rel, _ := seedDeployment(t, db, principal)
	p, err := deploy.New(eng, db).PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
		Actor: principal, Lifetime: time.Hour,
	}, func(context.Context, deploy.PolicyRequest) (policy.Decision, error) {
		decision := policy.Decision{Allowed: true}
		decision.Risk.Level = policy.RiskLow
		return decision, nil
	})
	mustDeploy(t, err)
	env.Labels = map[string]string{"new": "revision"}
	_, err = db.Environments().Update(ctx, env)
	mustDeploy(t, err)

	rbac := security.LocalRBACPolicy()
	rbac.Bind("human:felix", security.RoleAdmin)
	service := catalogapi.New(ctx, eng, db, rbac)
	addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-felix": actor}))
	remote := dialCatalog(t, addr, "t-felix")
	if _, err := remote.Catalog().ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: string(p.ID), PlanHash: p.Hash.String()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("daemon apply of a stale plan = %v, want FailedPrecondition", err)
	}
	select {
	case <-store.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the worker never looked for an automatic rollback after the refusal")
	}
}
