package catalog_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

func TestNamedRiskConditionRequiresReviewAndPinsRegistry(t *testing.T) {
	const ref = "checkout/dev/app"
	const registered = `{"checkout-sensitive":"environment != \"private-risk-signal\""}`
	t.Setenv(config.RiskConditionsEnv, registered)
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	eng := engine.New(db, reg)
	rbac := security.DefaultRBACPolicy()
	rbac.DefineRole(security.Role{Name: "checkout-reviewer", Grants: []security.Grant{
		{Perm: security.PermApprove, Scope: security.Scope{TargetRef: ref}},
	}})
	rbac.Bind("human:reviewer", "checkout-reviewer")
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, rbac)
	t.Cleanup(func() { cancel(); svc.Wait() })
	admin := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})
	reviewer := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "reviewer"})
	project, err := svc.CreateProject(admin, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	envReq := &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: "dev", IdempotencyKey: "create-dev",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT, Targets: []*pb.TargetSpec{{
			Name: "app", Driver: "kubernetes", ApprovalRiskThreshold: .99, ApprovalRiskCondition: "checkout-sensitive",
			Config: map[string]*pb.Value{"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest)},
		}}}
	env, err := svc.CreateEnvironment(admin, envReq)
	must(t, err)
	envReq.Targets[0].ApprovalRiskCondition = "different-condition"
	if _, err := svc.CreateEnvironment(admin, envReq); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("changed condition did not conflict with the original idempotency key: %v", err)
	}
	stored, err := svc.GetEnvironment(admin, &pb.GetEnvironmentRequest{Id: env.GetId()})
	must(t, err)
	if got := stored.GetTargets()[0].GetApprovalRiskCondition(); got != "checkout-sensitive" {
		t.Fatalf("stored risk condition = %q", got)
	}
	image := digest.Of([]byte("test image")).String()
	artifact, err := svc.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	rel, err := svc.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: artifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	})
	must(t, err)
	planReq := &pb.CreatePlanRequest{EnvironmentId: env.GetId(), ReleaseId: rel.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING}
	p, err := svc.CreatePlan(admin, planReq)
	must(t, err)
	body, err := protojson.Marshal(p)
	must(t, err)
	if len(p.GetPolicy().GetRequirements()) != 1 || p.GetPolicy().GetRisk().GetScore() >= .99 ||
		!strings.Contains(string(body), "policy.risk-condition.digest") || strings.Contains(string(body), "private-risk-signal") {
		t.Fatalf("expected a redacted plan with approval required by the rule: %s", body)
	}
	apply := &pb.ApplyPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash()}
	if _, err := svc.ApplyPlan(admin, apply); !errors.Is(err, policy.ErrRequirementUnmet) && !errors.Is(err, engine.ErrStoredPlanApproval) {
		t.Fatalf("sensitive plan applied without review: %v", err)
	}
	granted := true
	_, err = svc.ReviewPlan(reviewer, &pb.ReviewPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash(), Granted: &granted})
	must(t, err)
	t.Setenv(config.RiskConditionsEnv, `{"checkout-sensitive":"true"}`)
	if _, err := svc.ApplyPlan(admin, apply); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed operator registration accepted: %v, target calls %d", err, target.calls.Load())
	}
	t.Setenv(config.RiskConditionsEnv, `{"checkout-sensitive":"private_invalid_rule"}`)
	if _, err := svc.CreatePlan(admin, planReq); err == nil || strings.Contains(err.Error(), "private_invalid_rule") {
		t.Fatalf("malformed condition was accepted or exposed: %v", err)
	}
	t.Setenv(config.RiskConditionsEnv, registered)
	d, err := svc.ApplyPlan(admin, apply)
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return svc.GetDeployment(admin, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	if got := target.calls.Load(); got != 1 {
		t.Fatalf("reviewed plan made %d target writes", got)
	}
}
