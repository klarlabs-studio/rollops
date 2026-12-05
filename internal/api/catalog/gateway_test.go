package catalog_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	"go.klarlabs.de/rollops/internal/trafficrouting"
)

func TestGatewayBindingIsScopedAndPersisted(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	svc := catalogapi.New(t.Context(), engine.New(db, itarget.NewRegistry()), db, security.DefaultRBACPolicy())
	admin := catalogapi.WithCaller(t.Context(), rollout.Identity{Kind: "human", Name: "admin"})
	project, err := svc.CreateProject(admin, &pb.CreateProjectRequest{Name: "store"})
	must(t, err)

	route := &pb.GatewayTraffic{Route: "store.internal", StableService: "store-stable", CanaryService: "store-canary"}
	binding := &pb.TargetSpec{Name: "app", Driver: "kubernetes", GatewayTraffic: route,
		Config: map[string]*pb.Value{"ref": literal("store/prod/app"), "namespace": literal("prod")}}
	req := &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: "prod", IdempotencyKey: "create-prod",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION, Targets: []*pb.TargetSpec{binding}}
	created, err := svc.CreateEnvironment(admin, req)
	must(t, err)
	loaded, err := svc.GetEnvironment(admin, &pb.GetEnvironmentRequest{Id: created.GetId()})
	must(t, err)
	if !loaded.GetTargets()[0].GetGatewayTrafficConfigured() {
		t.Fatal("read did not report the configured Gateway route")
	}
	env, err := db.Environments().Get(t.Context(), identity.EnvironmentID(created.GetId()))
	must(t, err)
	want := deployment.GatewayTraffic{Route: route.GetRoute(), StableService: route.GetStableService(), CanaryService: route.GetCanaryService()}
	if got := env.Targets[0].GatewayTraffic; got != want {
		t.Fatalf("stored Gateway binding = %+v, want %+v", got, want)
	}
	route.Route = "other"
	if _, err := svc.CreateEnvironment(admin, req); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("changed Gateway binding did not conflict with the original idempotency key: %v", err)
	}
	req.Name, req.IdempotencyKey = "other", "create-other"
	binding.Driver = "ftp"
	if _, err := svc.CreateEnvironment(admin, req); err == nil {
		t.Fatal("Gateway control was accepted for a non-Kubernetes target")
	}
}

type catalogGateway struct {
	mu         sync.Mutex
	topology   trafficrouting.GatewayWorkloadObservation
	exposure   trafficrouting.GatewayExposure
	lastKey    string
	writes     int
	dropReply  bool
	failBefore bool
}

func (g *catalogGateway) InspectWorkload(context.Context, trafficrouting.Change, string) (trafficrouting.GatewayWorkloadObservation, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.topology, nil
}

func (g *catalogGateway) InspectExposure(context.Context, trafficrouting.Change) (trafficrouting.GatewayExposure, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.exposure, nil
}

func (g *catalogGateway) ObserveReviewedExposure(_ context.Context, _ trafficrouting.Change, before trafficrouting.GatewayExposure, weights []trafficrouting.GatewayWeights, key string) (trafficrouting.GatewayExposure, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastKey == key {
		before.Generation++
		before.Weights = weights
	}
	if !g.exposure.Matches(before) {
		return trafficrouting.GatewayExposure{}, trafficrouting.ErrGatewayChanged
	}
	return g.exposure, nil
}

func (g *catalogGateway) SetReviewedExposure(_ context.Context, _ trafficrouting.Change, before trafficrouting.GatewayExposure, weights []trafficrouting.GatewayWeights, key string) (trafficrouting.GatewayExposure, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastKey == key {
		return g.exposure, nil
	}
	if !g.exposure.Matches(before) {
		return trafficrouting.GatewayExposure{}, trafficrouting.ErrGatewayChanged
	}
	if g.failBefore {
		g.failBefore = false
		return trafficrouting.GatewayExposure{}, trafficrouting.ErrGatewayUnavailable
	}
	g.exposure.Generation++
	g.exposure.Weights = weights
	g.lastKey = key
	g.writes++
	if g.dropReply {
		g.dropReply = false
		return trafficrouting.GatewayExposure{}, trafficrouting.ErrGatewayUnavailable
	}
	return g.exposure, nil
}

func setupCatalogGateway(t *testing.T, steps []*pb.CanaryStep) (*catalogapi.Service, context.Context,
	*sqlite.Store, *itarget.Registry, *blockedTarget, *catalogGateway, *pb.CreatePlanRequest, context.CancelFunc) {
	t.Helper()
	const ref = "checkout/dev/app"
	shape, err := trafficrouting.GatewayManifestWorkload(testManifest)
	must(t, err)
	gateway := &catalogGateway{topology: trafficrouting.GatewayWorkloadObservation{Workload: shape, Topology: digest.Of([]byte("topology")).String()},
		exposure: trafficrouting.GatewayExposure{Layout: digest.Of([]byte("route")).String(), Generation: 7,
			Weights: []trafficrouting.GatewayWeights{{Stable: 45, Canary: 0}}}}
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	withGateway := engine.WithReviewedGatewayBuilder(func() trafficrouting.ReviewedGateway { return gateway })
	eng := engine.New(db, reg, withGateway)
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, security.DefaultRBACPolicy())
	t.Cleanup(func() { cancel(); svc.Wait() })
	admin := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})
	project, err := svc.CreateProject(admin, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	env, err := svc.CreateEnvironment(admin, &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: "dev",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT, Targets: []*pb.TargetSpec{{
			Name: "app", Driver: "kubernetes",
			GatewayTraffic: &pb.GatewayTraffic{Route: "checkout", StableService: "checkout-stable", CanaryService: "checkout-canary"},
			CanarySteps:    steps,
			Config:         map[string]*pb.Value{"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest)},
		}}})
	must(t, err)
	image := digest.Of([]byte("test image")).String()
	artifact, err := svc.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	release, err := svc.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: artifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	})
	must(t, err)
	req := &pb.CreatePlanRequest{EnvironmentId: env.GetId(), ReleaseId: release.GetId(), Strategy: pb.Strategy_STRATEGY_CANARY}
	return svc, admin, db, reg, target, gateway, req, cancel
}

type denyPromotion struct{}

func (denyPromotion) Evaluate(_ context.Context, req governance.Request) (governance.Decision, error) {
	return governance.Decision{Allowed: req.Action != "promote"}, nil
}

func TestGatewayBlueGreenSwitchesOnlyAfterVerification(t *testing.T) {
	svc, admin, db, reg, target, gateway, req, _ := setupCatalogGateway(t, nil)
	req.Strategy = pb.Strategy_STRATEGY_BLUE_GREEN
	p, err := svc.CreatePlan(admin, req)
	must(t, err)
	if gateway.writes != 0 || !strings.Contains(p.String(), "one cutover on promotion") {
		t.Fatalf("plan did not bind a promotion-only change: %v", p)
	}
	d, err := svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash()})
	must(t, err)
	svc.Wait()
	if gateway.writes != 0 || target.calls.Load() != 1 {
		t.Fatalf("apply must stage only the candidate: route=%d target=%d", gateway.writes, target.calls.Load())
	}
	verify := &pb.VerifyDeploymentRequest{DeploymentId: d.GetId()}
	promote := &pb.PromoteDeploymentRequest{DeploymentId: d.GetId(), IdempotencyKey: "promote-checkout"}
	target.unhealthy.Store(true)
	if _, err := svc.PromoteDeployment(admin, promote); !errors.Is(err, engine.ErrVerificationFailed) || gateway.writes != 0 {
		t.Fatalf("unhealthy candidate was not held: route=%d err=%v", gateway.writes, err)
	}
	target.unhealthy.Store(false)
	v, err := svc.VerifyDeployment(admin, verify)
	must(t, err)
	if v.GetRun().GetVerdict() != pb.Verdict_VERDICT_PASS || gateway.writes != 0 {
		t.Fatalf("verify did not remain read-only: route=%d verdict=%v", gateway.writes, v.GetRun().GetVerdict())
	}
	withGateway := engine.WithReviewedGatewayBuilder(func() trafficrouting.ReviewedGateway { return gateway })
	denied := catalogapi.New(t.Context(), engine.New(db, reg, withGateway, engine.WithGovernance(denyPromotion{})), db, security.DefaultRBACPolicy())
	t.Cleanup(denied.Wait)
	if _, err := denied.PromoteDeployment(admin, promote); !errors.Is(err, engine.ErrGovernanceDenied) || gateway.writes != 0 {
		t.Fatalf("governance refused promotion after a route write: route=%d err=%v", gateway.writes, err)
	}

	gateway.failBefore = true
	if _, err := svc.PromoteDeployment(admin, promote); !errors.Is(err, engine.ErrTargetUnavailable) || gateway.writes != 0 {
		t.Fatalf("unavailable patch changed route: route=%d err=%v", gateway.writes, err)
	}
	target.unhealthy.Store(true)
	if _, err := svc.PromoteDeployment(admin, promote); !errors.Is(err, engine.ErrVerificationFailed) || gateway.writes != 0 {
		t.Fatalf("replayed intent exposed an unhealthy candidate: route=%d err=%v", gateway.writes, err)
	}
	target.unhealthy.Store(false)
	gateway.dropReply = true
	if _, err := svc.PromoteDeployment(admin, promote); !errors.Is(err, engine.ErrTargetUnavailable) {
		t.Fatalf("unacknowledged cutover = %v", err)
	}
	if gateway.writes != 1 || gateway.exposure.Weights[0] != (trafficrouting.GatewayWeights{Canary: 100}) {
		t.Fatalf("unexpected route after atomic cutover: writes=%d weights=%v", gateway.writes, gateway.exposure.Weights)
	}
	restarted := engine.New(db, reg, withGateway)
	post := catalogapi.New(t.Context(), restarted, db, security.DefaultRBACPolicy())
	t.Cleanup(post.Wait)
	target.unhealthy.Store(true)
	if _, err := post.PromoteDeployment(admin, promote); !errors.Is(err, engine.ErrVerificationFailed) {
		t.Fatalf("promotion replay skipped health verification: %v", err)
	}
	target.unhealthy.Store(false)
	_, err = post.PromoteDeployment(admin, promote)
	must(t, err)
	if gateway.writes != 1 || target.calls.Load() != 1 {
		t.Fatalf("promotion replay duplicated work: route=%d target=%d", gateway.writes, target.calls.Load())
	}

	// The operator completes the stable handoff before staging another release.
	exactStable := trafficrouting.GatewayWeights{Stable: 45}
	gateway.exposure.Generation++
	gateway.exposure.Weights = []trafficrouting.GatewayWeights{exactStable}
	nextImage := digest.Of([]byte("next image")).String()
	nextArtifact, err := post.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: p.GetProjectId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: nextImage, Locator: "oci://example.com/checkout@" + nextImage})
	must(t, err)
	next, err := post.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: p.GetProjectId(), Version: "1.1.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: nextArtifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("b", 40)},
	})
	must(t, err)
	req.ReleaseId = next.GetId()
	nextPlan, err := post.CreatePlan(admin, req)
	must(t, err)
	second, err := post.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: nextPlan.GetId(), PlanHash: nextPlan.GetHash()})
	must(t, err)
	post.Wait()
	gateway.dropReply = true
	_, err = post.PromoteDeployment(admin, &pb.PromoteDeploymentRequest{DeploymentId: second.GetId()})
	if !errors.Is(err, engine.ErrTargetUnavailable) {
		t.Fatalf("unacknowledged second cutover = %v", err)
	}
	if _, err := post.CancelDeployment(admin, &pb.CancelDeploymentRequest{DeploymentId: second.GetId(), Reason: "stop the pending operation"}); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("cancel abandoned a potentially exposed candidate: %v", err)
	}
	_, err = post.RollbackDeployment(admin, &pb.RollbackDeploymentRequest{DeploymentId: second.GetId(), Reason: "restore reviewed exposure"})
	must(t, err)
	if gateway.writes != 3 || gateway.exposure.Weights[0] != exactStable || target.calls.Load() != 3 {
		t.Fatalf("rollback did not restore the exact route and workload: weights=%v route=%d target=%d",
			gateway.exposure.Weights, gateway.writes, target.calls.Load())
	}
}

func TestGatewayCanaryBindsThePlanAndReplaysAnInterruptedStep(t *testing.T) {
	for _, phase := range []rollout.Phase{rollout.PhasePromoted, rollout.PhaseDeploying, rollout.PhasePaused} {
		t.Run(string(phase), func(t *testing.T) {
			testGatewayCanaryRollback(t, phase)
		})
	}
}

func testGatewayCanaryRollback(t *testing.T, phase rollout.Phase) {
	t.Helper()
	const bake = time.Minute
	steps := []*pb.CanaryStep{{Weight: 10, Pause: durationpb.New(bake)}, {Weight: 100}}
	svc, admin, db, reg, target, gateway, req, cancel := setupCatalogGateway(t, steps)
	withGateway := engine.WithReviewedGatewayBuilder(func() trafficrouting.ReviewedGateway { return gateway })
	p, err := svc.CreatePlan(admin, req)
	must(t, err)
	if !strings.Contains(p.String(), "gateway.exposure") || gateway.writes != 0 {
		t.Fatalf("plan did not bind route exposure read-only: %v", p)
	}
	gateway.exposure.Generation++
	if _, err := svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash()}); !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("stale route was accepted: %v", err)
	}
	if target.calls.Load() != 0 || gateway.writes != 0 {
		t.Fatal("stale route plan wrote to the target")
	}

	fresh, err := svc.CreatePlan(admin, req)
	must(t, err)
	gateway.dropReply = true
	first, err := svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: fresh.GetId(), PlanHash: fresh.GetHash()})
	must(t, err)
	svc.Wait()
	cancel()

	read := func() rollout.Rollout {
		t.Helper()
		r, err := db.LoadRollout(t.Context(), fresh.GetId())
		must(t, err)
		return r
	}
	r := read()
	if r.Phase != rollout.PhaseDeploying || r.StepIndex != 0 || gateway.writes != 1 {
		t.Fatalf("uncertain write was not checkpointed: phase=%s step=%d writes=%d", r.Phase, r.StepIndex, gateway.writes)
	}
	now := time.Now().Add(2 * bake)
	restarted := engine.New(db, reg, withGateway, engine.WithClock(func() time.Time { return now }))
	must(t, restarted.RecoverStoredDeployments(t.Context()))
	r = read()
	if r.Phase != rollout.PhaseDeploying || r.StepIndex != 1 || r.StepWeight != 10 || gateway.writes != 1 {
		t.Fatalf("first bake did not start after clean replay: phase=%s step=%d weight=%d writes=%d", r.Phase, r.StepIndex, r.StepWeight, gateway.writes)
	}
	now = now.Add(bake)
	must(t, restarted.RecoverStoredDeployments(t.Context()))
	r = read()
	if r.Phase != rollout.PhaseVerifying || r.StepWeight != 100 || gateway.writes != 2 || target.calls.Load() != 1 {
		t.Fatalf("canary did not finish once: phase=%s weight=%d route writes=%d target writes=%d",
			r.Phase, r.StepWeight, gateway.writes, target.calls.Load())
	}

	postLifetime, stopPost := context.WithCancel(t.Context())
	post := catalogapi.New(postLifetime, restarted, db, security.DefaultRBACPolicy())
	t.Cleanup(func() {
		stopPost()
		post.Wait()
	})
	admin = catalogapi.WithCaller(t.Context(), rollout.Identity{Kind: "human", Name: "admin"})
	_, err = post.PromoteDeployment(admin, &pb.PromoteDeploymentRequest{DeploymentId: first.GetId()})
	must(t, err)
	exactStable := trafficrouting.GatewayWeights{Stable: 45}
	gateway.exposure.Generation++
	gateway.exposure.Weights = []trafficrouting.GatewayWeights{exactStable}
	v, err := post.VerifyDeployment(admin, &pb.VerifyDeploymentRequest{DeploymentId: first.GetId()})
	must(t, err)
	if v.GetRun().GetVerdict() != pb.Verdict_VERDICT_FAIL {
		t.Fatalf("changed Gateway exposure passed verification: %v", v)
	}
	secondImage := digest.Of([]byte("next test image")).String()
	nextArtifact, err := post.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: p.GetProjectId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: secondImage, Locator: "oci://example.com/checkout@" + secondImage})
	must(t, err)
	next, err := post.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: p.GetProjectId(), Version: "1.1.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: nextArtifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("b", 40)},
	})
	must(t, err)
	req.ReleaseId = next.GetId()
	nextPlan, err := post.CreatePlan(admin, req)
	must(t, err)
	second, err := post.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: nextPlan.GetId(), PlanHash: nextPlan.GetHash()})
	must(t, err)
	// Stop the worker during its bake, once the saved step can be recovered.
	// The fake clock stays fixed until shutdown.
	for deadline := time.Now().Add(10 * time.Second); ; {
		checkpoint, err := db.LoadRollout(t.Context(), nextPlan.GetId())
		must(t, err)
		if checkpoint.Phase == rollout.PhaseDeploying && checkpoint.StepIndex == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("next deployment did not record its first bake: phase=%s step=%d", checkpoint.Phase, checkpoint.StepIndex)
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopPost()
	post.Wait()
	mutations := catalogapi.New(t.Context(), restarted, db, security.DefaultRBACPolicy())
	t.Cleanup(mutations.Wait)
	switch phase {
	case rollout.PhasePromoted:
		now = now.Add(bake)
		must(t, restarted.RecoverStoredDeployments(t.Context()))
		_, err = mutations.PromoteDeployment(admin, &pb.PromoteDeploymentRequest{DeploymentId: second.GetId()})
		must(t, err)
	case rollout.PhasePaused:
		_, err = mutations.PauseDeployment(admin, &pb.PauseDeploymentRequest{DeploymentId: second.GetId()})
		must(t, err)
	}
	beforeRollback := gateway.writes
	gateway.dropReply = true
	rollback := &pb.RollbackDeploymentRequest{DeploymentId: second.GetId(), Reason: "restore reviewed route and release",
		IdempotencyKey: "restore-checkout"}
	if _, err := mutations.RollbackDeployment(admin, rollback); !errors.Is(err, engine.ErrTargetUnavailable) {
		t.Fatalf("unacknowledged rollback = %v", err)
	}
	if gateway.writes != beforeRollback+1 || gateway.exposure.Weights[0] != exactStable || target.calls.Load() != 2 {
		t.Fatalf("rollback did not restore exact weights before workload: weights=%v route writes=%d target writes=%d",
			gateway.exposure.Weights, gateway.writes, target.calls.Load())
	}
	restored, err := mutations.RollbackDeployment(admin, rollback)
	must(t, err)
	if restored.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLED_BACK {
		t.Fatalf("rollback replay did not settle: %v", restored)
	}
	now = now.Add(bake)
	must(t, restarted.RecoverStoredDeployments(t.Context()))
	if gateway.writes != beforeRollback+1 || target.calls.Load() != 3 {
		t.Fatalf("replayed rollback did not restore only once: route writes=%d target writes=%d", gateway.writes, target.calls.Load())
	}
}
