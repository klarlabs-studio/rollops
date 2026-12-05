package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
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
	"go.klarlabs.de/rollops/internal/featureflags"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	"go.klarlabs.de/rollops/pkg/plugin"
)

func TestFlagBindingIsPersistedAndPartOfTheCreateIntent(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	eng := engine.New(db, itarget.NewRegistry())
	svc := catalogapi.New(t.Context(), eng, db, security.DefaultRBACPolicy())
	admin := catalogapi.WithCaller(t.Context(), rollout.Identity{Kind: "human", Name: "admin"})
	project, err := svc.CreateProject(admin, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)

	flag := &pb.FeatureFlagControl{Provider: "checkout-prod", Key: "checkout_v2", Environment: "prod", At: "promote"}
	req := &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: "prod", IdempotencyKey: "create-prod",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION, Targets: []*pb.TargetSpec{{Name: "app", Driver: "kubernetes", FeatureFlag: flag}}}
	created, err := svc.CreateEnvironment(admin, req)
	must(t, err)
	loaded, err := svc.GetEnvironment(admin, &pb.GetEnvironmentRequest{Id: created.GetId()})
	must(t, err)
	if !loaded.GetTargets()[0].GetFeatureFlagConfigured() {
		t.Fatal("read did not report the configured feature flag")
	}
	env, err := db.Environments().Get(t.Context(), identity.EnvironmentID(created.GetId()))
	must(t, err)
	want := deployment.FeatureFlag{Provider: flag.GetProvider(), Key: flag.GetKey(), Environment: flag.GetEnvironment(), At: deployment.FlagAtPromote}
	if got := env.Targets[0].FeatureFlag; got != want {
		t.Fatalf("stored flag binding = %+v, want %+v", got, want)
	}
	flag.Key = "checkout_v3"
	if _, err := svc.CreateEnvironment(admin, req); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("changed flag binding did not conflict with the original idempotency key: %v", err)
	}
	flag.Key = "invalid:unexpected-credential"
	req.Name, req.IdempotencyKey = "invalid-prod", "create-invalid-prod"
	if _, err := svc.CreateEnvironment(admin, req); err == nil || strings.Contains(err.Error(), "unexpected-credential") {
		t.Fatalf("invalid flag ref was accepted or exposed: %v", err)
	}
}

type catalogFlagProvider struct {
	mu           sync.Mutex
	snapshot     plugin.FlagSnapshot
	updates      []plugin.FlagUpdate
	committed    map[string]plugin.FlagSnapshot
	loseResponse bool
}

func (f *catalogFlagProvider) Close() error { return nil }

func (f *catalogFlagProvider) InspectFlag(_ context.Context, ref plugin.FlagRef) (plugin.FlagSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ref != (plugin.FlagRef{Flag: "checkout_v2", Environment: "prod"}) {
		return plugin.FlagSnapshot{}, errors.New("invalid flag ref")
	}
	return f.snapshot, nil
}

func (f *catalogFlagProvider) ApplyReviewedFlag(_ context.Context, update plugin.FlagUpdate) (plugin.FlagUpdateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, ok := f.committed[update.Key]; ok {
		return plugin.FlagUpdateResult{Snapshot: &old}, nil
	}
	if update.ExpectedRevision != f.snapshot.Revision {
		return plugin.FlagUpdateResult{Conflict: true}, nil
	}
	f.updates = append(f.updates, update)
	f.snapshot = plugin.FlagSnapshot{Revision: digest.Of([]byte(update.Key)).String(), Value: update.Desired}
	result := f.snapshot
	if f.committed == nil {
		f.committed = make(map[string]plugin.FlagSnapshot)
	}
	f.committed[update.Key] = result
	if f.loseResponse {
		f.loseResponse = false
		return plugin.FlagUpdateResult{}, errors.New("simulated lost provider response")
	}
	return plugin.FlagUpdateResult{Snapshot: &result}, nil
}

const reviewedFlagTarget = "checkout/dev/app"

type flagDeploymentFixture struct {
	flag         *catalogFlagProvider
	db           *sqlite.Store
	target       *blockedTarget
	reg          *itarget.Registry
	eng          *engine.Engine
	svc          *catalogapi.Service
	lifetime     context.Context
	admin        context.Context
	cancel       context.CancelFunc
	operatorPath string
	project      *pb.Project
	env          *pb.Environment
	release      *pb.Release
}

func setupReviewedFlagDeployment(t *testing.T, timing string, steps ...*pb.CanaryStep) flagDeploymentFixture {
	t.Helper()
	const ref = reviewedFlagTarget
	flag := &catalogFlagProvider{snapshot: plugin.FlagSnapshot{
		Revision: digest.Of([]byte("provider baseline")).String(), Value: plugin.FlagValue{Percentage: 10, Disabled: true},
	}}
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	eng := engine.New(db, reg, engine.WithReviewedFlagProviderBuilder(func(context.Context, *config.FeatureFlags) (featureflags.ReviewedProvider, error) {
		return flag, nil
	}))
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, security.DefaultRBACPolicy())
	t.Cleanup(func() { cancel(); svc.Wait() })
	admin := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})
	project, err := svc.CreateProject(admin, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	env, err := svc.CreateEnvironment(admin, &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: "dev",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT, Targets: []*pb.TargetSpec{{
			Name: "app", Driver: "kubernetes",
			FeatureFlag: &pb.FeatureFlagControl{Provider: "checkout-prod", Key: "checkout_v2", Environment: "prod", At: timing},
			CanarySteps: steps,
			Config:      map[string]*pb.Value{"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest)},
		}}})
	must(t, err)
	operatorPath := filepath.Join(t.TempDir(), "operator-only-flag-provider")
	registration, err := json.Marshal(map[string]config.FlagProviderRegistration{"checkout-prod": {
		Path: operatorPath, SHA256: strings.Repeat("a", 64),
		EnvironmentID: identity.EnvironmentID(env.GetId()), TargetRef: ref, Flag: "checkout_v2", Environment: "prod",
	}})
	must(t, err)
	t.Setenv(config.FlagProvidersEnv, string(registration))
	image := digest.Of([]byte("test image")).String()
	artifact, err := svc.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	release, err := svc.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: artifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	})
	must(t, err)
	return flagDeploymentFixture{flag: flag, db: db, target: target, reg: reg, eng: eng, svc: svc, lifetime: lifetime, admin: admin, cancel: cancel, operatorPath: operatorPath, project: project, env: env, release: release}
}

func TestReviewedFlagPlanChecksRevisionBeforeAdmittingDeployment(t *testing.T) {
	f := setupReviewedFlagDeployment(t, "promote")
	const ref = reviewedFlagTarget
	flag, db, target, reg, eng, svc := f.flag, f.db, f.target, f.reg, f.eng, f.svc
	lifetime, admin, project, env, release := f.lifetime, f.admin, f.project, f.env, f.release
	plan, err := svc.CreatePlan(admin, &pb.CreatePlanRequest{
		EnvironmentId: env.GetId(), ReleaseId: release.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING,
	})
	must(t, err)
	body, err := json.Marshal(plan)
	must(t, err)
	if !strings.Contains(string(body), "featureFlag.exposure") || strings.Contains(string(body), f.operatorPath) {
		t.Fatalf("plan did not bind safe flag intent: %s", body)
	}
	flag.mu.Lock()
	if len(flag.updates) != 0 {
		flag.mu.Unlock()
		t.Fatal("planning mutated the feature flag")
	}
	flag.snapshot.Revision = digest.Of([]byte("operator changed flag")).String()
	flag.mu.Unlock()
	if _, err := svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: plan.GetId(), PlanHash: plan.GetHash()}); !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("changed feature flag was accepted before deployment: %v", err)
	}
	if target.calls.Load() != 0 {
		t.Fatalf("stale plan wrote to the target %d times", target.calls.Load())
	}

	fresh, err := svc.CreatePlan(admin, &pb.CreatePlanRequest{
		EnvironmentId: env.GetId(), ReleaseId: release.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING,
	})
	must(t, err)
	d, err := svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: fresh.GetId(), PlanHash: fresh.GetHash()})
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return svc.GetDeployment(admin, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	flag.mu.Lock()
	flag.loseResponse = true
	flag.mu.Unlock()
	promote := &pb.PromoteDeploymentRequest{DeploymentId: d.GetId(), IdempotencyKey: "promote-checkout"}
	if _, err := svc.PromoteDeployment(admin, promote); err == nil {
		t.Fatal("promotion completed before confirming the flag update")
	}
	resumedEngine := engine.New(db, reg, engine.WithReviewedFlagProviderBuilder(func(context.Context, *config.FeatureFlags) (featureflags.ReviewedProvider, error) {
		return flag, nil
	}))
	resumed := catalogapi.New(lifetime, resumedEngine, db, security.DefaultRBACPolicy())
	t.Cleanup(resumed.Wait)
	promoted, err := resumed.PromoteDeployment(admin, promote)
	must(t, err)
	if promoted.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED {
		t.Fatalf("replayed promotion: %v", promoted)
	}
	flag.mu.Lock()
	if len(flag.updates) != 1 || flag.snapshot.Value != (plugin.FlagValue{Percentage: 100}) {
		flag.mu.Unlock()
		t.Fatal("flag was not promoted exactly once")
	}
	captured := plugin.FlagValue{Percentage: 40, Disabled: true}
	flag.snapshot = plugin.FlagSnapshot{Revision: digest.Of([]byte("adjusted baseline between releases")).String(), Value: captured}
	flag.mu.Unlock()
	report, err := resumed.VerifyDeployment(admin, &pb.VerifyDeploymentRequest{DeploymentId: d.GetId()})
	must(t, err)
	if report.GetRun().GetVerdict() != pb.Verdict_VERDICT_FAIL {
		t.Fatalf("external flag drift passed v1 verification: %v", report)
	}

	image := digest.Of([]byte("next image")).String()
	artifact, err := resumed.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	next, err := resumed.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.1.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: artifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("b", 40)},
	})
	must(t, err)
	nextPlan, err := resumed.CreatePlan(admin, &pb.CreatePlanRequest{
		EnvironmentId: env.GetId(), ReleaseId: next.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING,
	})
	must(t, err)
	current, err := resumed.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: nextPlan.GetId(), PlanHash: nextPlan.GetHash()})
	must(t, err)
	waitForVerifying(t, resumedEngine, ref, func() (*pb.Deployment, error) {
		return resumed.GetDeployment(admin, &pb.GetDeploymentRequest{Id: current.GetId()})
	})
	_, err = resumed.PromoteDeployment(admin, &pb.PromoteDeploymentRequest{DeploymentId: current.GetId()})
	must(t, err)
	flag.mu.Lock()
	flag.loseResponse = true
	flag.mu.Unlock()
	rollback := &pb.RollbackDeploymentRequest{DeploymentId: current.GetId(), Reason: "restore reviewed exposure"}
	if _, err := resumed.RollbackDeployment(admin, rollback); err == nil {
		t.Fatal("rollback completed before confirming flag restore")
	}
	if target.calls.Load() != 2 {
		t.Fatalf("rollback touched workload before confirming flag restore: %d writes", target.calls.Load())
	}
	flag.mu.Lock()
	if len(flag.updates) != 3 || flag.snapshot.Value != captured {
		flag.mu.Unlock()
		t.Fatal("rollback did not restore the originally observed flag value")
	}
	flag.mu.Unlock()
	_, err = resumed.RollbackDeployment(admin, rollback)
	must(t, err)
	flag.mu.Lock()
	defer flag.mu.Unlock()
	if len(flag.updates) != 3 || flag.snapshot.Value != captured || target.calls.Load() != 3 {
		t.Fatalf("rollback retry wrote an unexpected number of times: flag %d target %d", len(flag.updates), target.calls.Load())
	}
}

func TestReviewedCanaryFlagRecoversUnacknowledgedStepBeforeStartingBake(t *testing.T) {
	const bake = time.Minute
	f := setupReviewedFlagDeployment(t, "step",
		&pb.CanaryStep{Weight: 10, Pause: durationpb.New(bake)}, &pb.CanaryStep{Weight: 100, Pause: durationpb.New(0)})
	f.flag.loseResponse = true
	plan, err := f.svc.CreatePlan(f.admin, &pb.CreatePlanRequest{
		EnvironmentId: f.env.GetId(), ReleaseId: f.release.GetId(), Strategy: pb.Strategy_STRATEGY_CANARY,
	})
	must(t, err)
	_, err = f.svc.ApplyPlan(f.admin, &pb.ApplyPlanRequest{PlanId: plan.GetId(), PlanHash: plan.GetHash()})
	must(t, err)
	// Wait for initial execution to release the lease, then simulate a
	// restart with no active worker and a much later clock.
	ctx := t.Context()
	deadline := time.Now().Add(3 * time.Second)
	for f.target.calls.Load() == 0 || f.eng.WithTargetLease(ctx, reviewedFlagTarget, func() error { return nil }) != nil {
		if time.Now().After(deadline) {
			t.Fatal("initial canary execution did not release its lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.cancel()
	f.svc.Wait()
	read := func() rollout.Rollout {
		t.Helper()
		r, err := f.db.LoadRollout(ctx, plan.GetId())
		must(t, err)
		return r
	}
	checkWrites := func(want int) {
		t.Helper()
		f.flag.mu.Lock()
		defer f.flag.mu.Unlock()
		if len(f.flag.updates) != want {
			t.Fatalf("provider wrote %d times, want %d", len(f.flag.updates), want)
		}
	}
	r := read()
	if r.Phase != rollout.PhaseDeploying || r.StepIndex != 0 || len(r.StepperSnap) == 0 {
		t.Fatalf("unacknowledged flag step was advanced or not checkpointed: phase=%s step=%d", r.Phase, r.StepIndex)
	}
	checkWrites(1)
	now := time.Now().Add(2 * bake)
	restarted := engine.New(f.db, f.reg, engine.WithClock(func() time.Time { return now }),
		engine.WithReviewedFlagProviderBuilder(func(context.Context, *config.FeatureFlags) (featureflags.ReviewedProvider, error) {
			return f.flag, nil
		}))
	must(t, restarted.RecoverStoredDeployments(ctx))
	r = read()
	if r.Phase != rollout.PhaseDeploying || r.StepIndex != 1 || r.StepWeight != 10 {
		t.Fatalf("first bake did not start after replay: phase=%s step=%d weight=%d", r.Phase, r.StepIndex, r.StepWeight)
	}
	checkWrites(1)
	now = now.Add(bake)
	must(t, restarted.RecoverStoredDeployments(ctx))
	r = read()
	if r.Phase != rollout.PhaseVerifying || r.StepWeight != 100 || f.target.calls.Load() != 1 {
		t.Fatalf("canary did not finish without reapplying: phase=%s weight=%d target writes=%d", r.Phase, r.StepWeight, f.target.calls.Load())
	}
	checkWrites(2)
}
