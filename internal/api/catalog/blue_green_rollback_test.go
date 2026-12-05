package catalog_test

import (
	"strings"
	"testing"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/trafficrouting"
)

func TestBlueGreenDefinitiveCandidateFailureRestoresTheReviewedBaseline(t *testing.T) {
	svc, admin, db, reg, target, gateway, req, _ := setupCatalogGateway(t, nil)
	req.Strategy = pb.Strategy_STRATEGY_BLUE_GREEN
	p, err := svc.CreatePlan(admin, req)
	must(t, err)
	first, err := svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash()})
	must(t, err)
	svc.Wait()
	_, err = svc.PromoteDeployment(admin, &pb.PromoteDeploymentRequest{DeploymentId: first.GetId()})
	must(t, err)
	withGateway := engine.WithReviewedGatewayBuilder(func() trafficrouting.ReviewedGateway { return gateway })
	svc = catalogapi.New(t.Context(), engine.New(db, reg, withGateway), db, security.DefaultRBACPolicy())
	t.Cleanup(svc.Wait)
	stable := trafficrouting.GatewayWeights{Stable: 45}
	gateway.exposure.Generation++
	gateway.exposure.Weights = []trafficrouting.GatewayWeights{stable}
	image := digest.Of([]byte("candidate image")).String()
	a, err := svc.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: p.GetProjectId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	second, err := svc.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: p.GetProjectId(), Version: "1.1.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: a.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("b", 40)},
	})
	must(t, err)
	req.ReleaseId, req.AutomaticRollback = second.GetId(), true
	candidate, err := svc.CreatePlan(admin, req)
	must(t, err)
	target.unhealthy.Store(true)
	_, err = svc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: candidate.GetId(), PlanHash: candidate.GetHash()})
	must(t, err)
	svc.Wait()
	r, err := db.LoadRollout(t.Context(), candidate.GetId())
	must(t, err)
	if r.Phase != rollout.PhaseFailed || target.calls.Load() != 2 || gateway.writes != 1 {
		t.Fatalf("candidate was not held without rollback permission: phase=%s target=%d route=%d", r.Phase, target.calls.Load(), gateway.writes)
	}
	target.unhealthy.Store(false)
	policy := security.DefaultRBACPolicy()
	policy.DefineRole(security.Role{Name: "candidate-restore", Grants: []security.Grant{{Perm: security.PermRollback, Scope: security.Scope{Env: "dev", TargetRef: "checkout/dev/app"}}}})
	policy.Bind("system:blue-green-rollback", "candidate-restore")
	recovered := catalogapi.New(t.Context(), engine.New(db, reg, withGateway), db, policy)
	t.Cleanup(recovered.Wait)
	topology := gateway.topology
	gateway.topology.Topology = digest.Of([]byte("changed topology")).String()
	recovered.RecoverAutomaticRollbacks(t.Context())
	r, err = db.LoadRollout(t.Context(), candidate.GetId())
	must(t, err)
	if r.Phase != rollout.PhaseFailed || target.calls.Load() != 2 || gateway.writes != 1 {
		t.Fatalf("changed Gateway topology allowed automatic rollback: phase=%s target=%d route=%d", r.Phase, target.calls.Load(), gateway.writes)
	}
	gateway.topology = topology
	recovered.RecoverAutomaticRollbacks(t.Context())
	recovered.RecoverAutomaticRollbacks(t.Context())
	r, err = db.LoadRollout(t.Context(), candidate.GetId())
	must(t, err)
	if r.Phase != rollout.PhaseRolledBack || target.calls.Load() != 3 || gateway.writes != 1 || gateway.exposure.Weights[0] != stable {
		t.Fatalf("automatic rollback disturbed stable routing or failed to restore once: phase=%s target=%d route=%d", r.Phase, target.calls.Load(), gateway.writes)
	}
}
