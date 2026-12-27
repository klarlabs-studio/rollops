package catalog_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// #417 part 2: relinquishing through the catalogue. Its own RPCs, the
// retirement permission, a person's approval, no target call, and a receipt
// that says which ending it was.
func TestCatalogRelinquishmentEndsManagementWithoutTouchingTheTarget(t *testing.T) {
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
		return targetv1.NewBound(driver, targetv1.Capabilities{}), nil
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
	deploymentID := seedCatalogRetirement(t, svc, db, as("admin"), ref)

	req := &pb.CreateRelinquishmentPlanRequest{DeploymentId: string(deploymentID), IdempotencyKey: "let-go"}
	for _, name := range []string{"deployer", "outsider"} {
		var forbidden security.ErrForbidden
		if _, err := svc.CreateRelinquishmentPlan(as(name), req); !errors.As(err, &forbidden) {
			t.Fatalf("%s could plan a relinquishment: %v", name, err)
		}
	}
	retirer := as("retirer")
	reviewed, err := svc.CreateRelinquishmentPlan(retirer, req)
	must(t, err)
	replayed, err := svc.CreateRelinquishmentPlan(retirer, req)
	must(t, err)
	if reviewed.GetId() != replayed.GetId() || len(reviewed.GetOperations()) != 1 || reviewed.GetOperations()[0].GetKind() != "relinquish" {
		t.Fatalf("relinquishment plan = %v (replay %s)", reviewed, replayed.GetId())
	}
	execute := &pb.ExecuteRelinquishmentRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}
	if _, err := svc.ExecuteRelinquishment(retirer, execute); !errors.Is(err, policy.ErrRequirementUnmet) {
		t.Fatalf("an unapproved relinquishment = %v", err)
	}
	if _, err := svc.ExecuteRetirement(retirer, &pb.ExecuteRetirementRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}); err == nil {
		t.Fatal("a relinquishment plan executed as a retirement")
	}
	granted := true
	_, err = svc.ReviewPlan(as("reviewer"), &pb.ReviewPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash(), Granted: &granted})
	must(t, err)
	for _, name := range []string{"deployer", "reviewer", "outsider"} {
		var forbidden security.ErrForbidden
		if _, err := svc.ExecuteRelinquishment(as(name), execute); !errors.As(err, &forbidden) {
			t.Fatalf("%s could execute a relinquishment: %v", name, err)
		}
	}
	receipt, err := svc.ExecuteRelinquishment(retirer, execute)
	must(t, err)
	history, err := svc.GetRetirement(as("admin"), &pb.GetRetirementRequest{PlanId: reviewed.GetId()})
	must(t, err)
	if receipt.GetCompletedAt() == nil || receipt.GetEnding() != "relinquish" || history.GetEnding() != "relinquish" {
		t.Fatalf("receipt = %v, history = %v, want completed and naming the relinquishment", receipt, history)
	}
	if driver.reads.Load() != 0 || driver.writes.Load() != 0 {
		t.Fatalf("relinquishing asked the target: reads=%d writes=%d", driver.reads.Load(), driver.writes.Load())
	}

	// The fence says which ending it is, through the API too.
	err = eng.CheckTargetDeployable(t.Context(), ref)
	code, message := catalogapi.ErrorDetails(err)
	if !errors.Is(err, engine.ErrTargetRetired) || code != "CONFLICT" ||
		!strings.Contains(message, "relinquished") || !strings.Contains(message, reviewed.GetId()) {
		t.Fatalf("fence = %v (%s: %s), want a conflict saying the target was relinquished by %s", err, code, message, reviewed.GetId())
	}
}
