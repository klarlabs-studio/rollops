package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

func TestKubernetesTargetOptionsAreReviewedAndBound(t *testing.T) {
	const uid = "94699a4f-2ad4-43c6-bc87-87ff28360ab6"
	path := t.TempDir() + "/clusters.yaml"
	t.Setenv(config.ClusterRegistryEnv, path)
	register := func(identity string) {
		t.Helper()
		must(t, os.WriteFile(path, []byte("clusters:\n  - name: west\n    context: west-private-context\n    kubeconfig: /private/test/credentials\n    namespaceUIDs:\n      checkout: "+identity+"\n"), 0600))
	}
	register(uid)
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(tgt config.Target) (testtarget.Double, error) {
		if tgt.Spec["cluster"] != "west" || tgt.Spec["clusterNamespaceUID"] != uid ||
			tgt.Spec["kubeconfig"] != nil || tgt.Spec["context"] != nil {
			t.Error("driver did not receive only the named cluster and reviewed namespace identity")
		}
		if got := tgt.Spec["healthCondition"]; got != "Available" {
			t.Errorf("driver received condition %v", got)
		}
		got, err := json.Marshal(tgt.Spec["ignoreDifferences"])
		if err != nil || string(got) != `["/spec/replicas"]` {
			t.Errorf("driver received drift exclusions %s, err=%v", got, err)
		}
		return target, nil
	}))
	eng := engine.New(db, reg)
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, security.DefaultRBACPolicy())
	t.Cleanup(func() { cancel(); svc.Wait() })
	ctx := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})

	project, err := svc.CreateProject(ctx, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	const ref = "checkout/dev/app"
	env, err := svc.CreateEnvironment(ctx, &pb.CreateEnvironmentRequest{
		ProjectId: project.GetId(), Name: "dev", Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT,
		Targets: []*pb.TargetSpec{{Name: "app", Driver: "kubernetes", Config: map[string]*pb.Value{
			"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"),
			"manifest": literal(testManifest), "healthCondition": literal("Available"), "cluster": literal("west"),
			"ignoreDifferences": literal(`["/spec/replicas"]`),
		}}},
	})
	must(t, err)
	image := digest.Of([]byte("test image")).String()
	art, err := svc.RegisterArtifact(ctx, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	rel, err := svc.CreateRelease(ctx, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: art.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	})
	must(t, err)
	request := &pb.CreatePlanRequest{EnvironmentId: env.GetId(), ReleaseId: rel.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING}
	reviewed, err := svc.CreatePlan(ctx, request)
	must(t, err)
	body, err := protojson.Marshal(reviewed)
	must(t, err)
	if !strings.Contains(string(body), "verification.kubernetes.condition") || !strings.Contains(string(body), "Available") ||
		!strings.Contains(string(body), "target.kubernetes.ignoreDifferences") ||
		!strings.Contains(string(body), "/spec/replicas") ||
		!strings.Contains(string(body), "target.kubernetes.cluster") || !strings.Contains(string(body), "west/"+uid) ||
		strings.Contains(string(body), "west-private-context") || strings.Contains(string(body), "/private/test/credentials") || target.calls.Load() != 0 {
		t.Fatalf("plan omitted the target options or wrote to the target: %s", body)
	}
	envID, err := identity.ParseEnvironmentID(env.GetId())
	must(t, err)
	stored, err := db.Environments().Get(ctx, envID)
	must(t, err)
	stored.Targets[0].Config["healthCondition"] = value.Literal("Progressing")
	_, err = db.Environments().Update(ctx, stored)
	must(t, err)
	if _, err := svc.ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed health condition accepted: %v, target calls %d", err, target.calls.Load())
	}
	stored, err = db.Environments().Get(ctx, envID)
	must(t, err)
	stored.Targets[0].Config["healthCondition"] = value.Literal("Available")
	stored.Targets[0].Config["ignoreDifferences"] = value.Literal(`["/spec/template/spec/containers/0/resources"]`)
	_, err = db.Environments().Update(ctx, stored)
	must(t, err)
	if _, err := svc.ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed exclusions accepted: %v, target calls %d", err, target.calls.Load())
	}
	stored, err = db.Environments().Get(ctx, envID)
	must(t, err)
	stored.Targets[0].Config["ignoreDifferences"] = value.Literal(`["/spec/replicas"]`)
	_, err = db.Environments().Update(ctx, stored)
	must(t, err)
	pinned, err := svc.CreatePlan(ctx, request)
	must(t, err)
	register("changed-namespace-id")
	if _, err := svc.ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: pinned.GetId(), PlanHash: pinned.GetHash()}); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed registry namespace accepted: %v, target calls %d", err, target.calls.Load())
	}
	register(uid)
	fresh, err := svc.CreatePlan(ctx, request)
	must(t, err)
	d, err := svc.ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: fresh.GetId(), PlanHash: fresh.GetHash()})
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return svc.GetDeployment(ctx, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	promoted, err := svc.PromoteDeployment(ctx, &pb.PromoteDeploymentRequest{DeploymentId: d.GetId()})
	must(t, err)
	if promoted.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED || target.calls.Load() != 1 {
		t.Fatalf("deployment did not promote through the reviewed binding: %v, target calls %d", promoted, target.calls.Load())
	}
}
