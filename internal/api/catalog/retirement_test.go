package catalog_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type retirementTarget struct {
	targetv1.Target
	reads, writes atomic.Int32
}

func (f *retirementTarget) ReviewRetirement(context.Context, targetv1.DesiredState) (targetv1.RetirementReview, error) {
	f.reads.Add(1)
	return targetv1.RetirementReview{Present: []targetv1.ReviewedRetirementResource{{
		Object: targetv1.RetirementResource{Kind: "Deployment", Name: "app"}, UID: "uid", ResourceVersion: "1",
	}}}, nil
}

func (f *retirementTarget) Retire(context.Context, targetv1.RetirementRequest) error {
	f.writes.Add(1)
	return nil
}

func TestCatalogRetirementRequiresScopedAuthorityAndReview(t *testing.T) {
	dir := t.TempDir()
	registry := dir + "/clusters.yaml"
	must(t, os.WriteFile(registry, []byte("clusters:\n  - name: west\n    context: west\n    namespaceUIDs:\n      checkout: namespace-uid\n"), 0600))
	t.Setenv(config.ClusterRegistryEnv, registry)
	db, err := sqlite.Open(dir + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	driver := &retirementTarget{}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", func(config.Target) (*targetv1.Bound, error) {
		return targetv1.NewBound(driver, targetv1.Capabilities{Retirement: true}), nil
	})
	eng := engine.New(db, reg)
	const ref = "checkout/dev/app"
	rbac := security.DefaultRBACPolicy()
	for name, grants := range map[string][]security.Grant{
		"reviewer": {{Perm: security.PermApprove, Scope: security.Scope{TargetRef: ref}}},
		"deployer": {{Perm: security.PermApply, Scope: security.Scope{TargetRef: ref}}, {Perm: security.PermPlan, Scope: security.Scope{TargetRef: ref}}},
		"retirer":  {{Perm: security.PermRetire, Scope: security.Scope{TargetRef: ref}}},
		"outsider": {{Perm: security.PermRetire, Scope: security.Scope{TargetRef: "other/dev/app"}}},
	} {
		rbac.DefineRole(security.Role{Name: name, Grants: grants})
		rbac.Bind("human:"+name, name)
	}
	svc := catalogapi.New(t.Context(), eng, db, rbac)
	t.Cleanup(svc.Wait)
	as := func(name string) context.Context {
		return catalogapi.WithCaller(t.Context(), rollout.Identity{Kind: "human", Name: name})
	}
	admin := as("admin")
	deploymentID := seedCatalogRetirement(t, svc, db, admin, ref)
	req := &pb.CreateRetirementPlanRequest{DeploymentId: string(deploymentID), IdempotencyKey: "retire-app"}
	for _, name := range []string{"deployer", "outsider"} {
		var forbidden security.ErrForbidden
		if _, err := svc.CreateRetirementPlan(as(name), req); !errors.As(err, &forbidden) || driver.reads.Load() != 0 {
			t.Fatalf("%s could review retirement: %v", name, err)
		}
	}
	retirer := as("retirer")
	reviewed, err := svc.CreateRetirementPlan(retirer, req)
	must(t, err)
	replayed, err := svc.CreateRetirementPlan(retirer, req)
	must(t, err)
	if reviewed.GetId() != replayed.GetId() || driver.reads.Load() != 1 || driver.writes.Load() != 0 {
		t.Fatalf("planning or replay touched the target unexpectedly: reads=%d writes=%d", driver.reads.Load(), driver.writes.Load())
	}
	execute := &pb.ExecuteRetirementRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}
	if _, err := svc.ExecuteRetirement(retirer, execute); !errors.Is(err, policy.ErrRequirementUnmet) || driver.writes.Load() != 0 {
		t.Fatalf("unapproved retirement wrote to the target: %v", err)
	}
	granted := true
	_, err = svc.ReviewPlan(as("reviewer"), &pb.ReviewPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash(), Granted: &granted})
	must(t, err)
	for _, name := range []string{"deployer", "reviewer", "outsider"} {
		var forbidden security.ErrForbidden
		if _, err := svc.ExecuteRetirement(as(name), execute); !errors.As(err, &forbidden) || driver.writes.Load() != 0 {
			t.Fatalf("%s could execute retirement: %v", name, err)
		}
	}
	receipt, err := svc.ExecuteRetirement(retirer, execute)
	must(t, err)
	again, err := svc.ExecuteRetirement(retirer, execute)
	must(t, err)
	history, err := svc.GetRetirement(admin, &pb.GetRetirementRequest{PlanId: reviewed.GetId()})
	must(t, err)
	if receipt.GetCompletedAt() == nil || !receipt.GetCompletedAt().AsTime().Equal(again.GetCompletedAt().AsTime()) ||
		!receipt.GetCompletedAt().AsTime().Equal(history.GetCompletedAt().AsTime()) ||
		receipt.GetDeploymentId() != string(deploymentID) || driver.writes.Load() != 1 {
		t.Fatalf("execution or replay did not settle to one receipt: %v, %v, %v, writes=%d", receipt, again, history, driver.writes.Load())
	}

	restore := &pb.CreatePlanRequest{
		EnvironmentId: reviewed.GetEnvironmentId(), ReleaseId: reviewed.GetReleaseId(), Strategy: pb.Strategy_STRATEGY_ROLLING,
		ReactivatesRetirementPlanId: reviewed.GetId(),
	}
	var forbidden security.ErrForbidden
	if _, err := svc.CreatePlan(as("deployer"), restore); !errors.As(err, &forbidden) {
		t.Fatalf("operator without retirement permission could plan reactivation: %v", err)
	}

	saved, err := db.Plans().Get(t.Context(), identity.PlanID(reviewed.GetId()))
	must(t, err)
	saved.Operations = []plan.PlannedOperation{{
		ID: "apply", Target: "app", Kind: plan.OperationApply, Summary: "Reactivate workload",
		Diff: plan.Diff{Changes: []plan.Change{{Path: plan.ReactivatesRetirementPath, From: reviewed.GetId(), To: "active"}}},
	}}
	saved, err = plan.New(identity.NewGenerator(), identity.NewSystemClock(), identity.Principal{ID: "author", Type: identity.PrincipalHuman}, time.Hour, saved)
	must(t, err)
	must(t, db.Plans().Create(t.Context(), saved))
	view, err := svc.GetPlan(admin, &pb.GetPlanRequest{Id: string(saved.ID)})
	must(t, err)
	if view.GetReactivatesRetirementPlanId() != reviewed.GetId() {
		t.Fatalf("plan view omitted the reactivation reference: %v", view)
	}
	apply := &pb.ApplyPlanRequest{PlanId: string(saved.ID), PlanHash: saved.Hash.String()}
	for _, name := range []string{"deployer", "retirer", "outsider"} {
		if _, err := svc.ApplyPlan(as(name), apply); !errors.As(err, &forbidden) {
			t.Fatalf("%s could apply reactivation without both grants: %v", name, err)
		}
	}
}

func seedCatalogRetirement(t *testing.T, svc *catalogapi.Service, db *sqlite.Store, ctx context.Context, ref string) identity.DeploymentID {
	t.Helper()
	p, err := svc.CreateProject(ctx, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	env, err := svc.CreateEnvironment(ctx, &pb.CreateEnvironmentRequest{
		ProjectId: p.GetId(), Name: "dev", Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT,
		Targets: []*pb.TargetSpec{{Name: "app", Driver: "kubernetes", Config: map[string]*pb.Value{
			"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "cluster": literal("west"),
		}}},
	})
	must(t, err)
	manifest := []byte("reviewed manifest")
	checksum := digest.Of(manifest).String()
	a, err := svc.RegisterArtifact(ctx, &pb.RegisterArtifactRequest{ProjectId: p.GetId(), Kind: pb.ArtifactKind_ARTIFACT_KIND_MANIFEST_BUNDLE,
		Digest: checksum, Size: int64(len(manifest)), Locator: "file:bundle.yaml"})
	must(t, err)
	rel, err := svc.CreateRelease(ctx, &pb.CreateReleaseRequest{ProjectId: p.GetId(), Version: "1.0.0",
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
		Artifacts: []*pb.ReleaseArtifact{{ArtifactId: a.GetId(), Role: "app"}},
	})
	must(t, err)
	prior, err := plan.New(identity.NewGenerator(), identity.NewSystemClock(), identity.Principal{ID: "admin", Type: identity.PrincipalHuman},
		time.Hour, plan.DeploymentPlan{
			ProjectID: identity.ProjectID(p.GetId()), EnvironmentID: identity.EnvironmentID(env.GetId()),
			ReleaseID: identity.ReleaseID(rel.GetId()), BaseRevision: 1, Strategy: deployment.StrategyDirect,
			Policy: policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}},
			Operations: []plan.PlannedOperation{{
				ID: "apply", Target: "app", Kind: plan.OperationApply, Summary: "Deploy bundle",
				Diff: plan.Diff{Changes: []plan.Change{{Path: "manifest.checksum", To: checksum}}},
			}},
		})
	must(t, err)
	must(t, db.Plans().Create(ctx, prior))
	must(t, db.SaveRollout(ctx, rollout.Rollout{ID: string(prior.ID), Phase: rollout.PhasePromoted, Strategy: rollout.StrategyDirect,
		TargetRef: ref, CreatedAt: prior.CreatedAt, Desired: rollout.Manifest{
			Kind: "kubernetes", ManifestArtifact: true, Checksum: checksum, Rendered: manifest,
			Spec: []byte(`{"cluster":"west","clusterNamespaceUID":"namespace-uid","namespace":"checkout","releaseManifest":true,"resource":"deployment/app"}`),
		},
	}))
	id, err := identity.DeploymentIDForPlan(prior.ID)
	must(t, err)
	return id
}
