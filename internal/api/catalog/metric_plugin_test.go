package catalog_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"go.klarlabs.de/rollops/internal/analysis"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

type catalogMetricQuery func(context.Context, string) (float64, error)

func (f catalogMetricQuery) Query(ctx context.Context, query string) (float64, error) {
	return f(ctx, query)
}

func TestMetricPluginPreventsUnverifiedV1Promotion(t *testing.T) {
	const query = "private_fixture_metric"
	var observations atomic.Int32
	var healthy atomic.Bool
	const ref = "checkout/dev/metrics-app"
	const executable = "/fixtures/metrics-plugin"
	pin := strings.Repeat("a", 64)
	provider := catalogMetricQuery(func(_ context.Context, request string) (float64, error) {
		if request != query {
			return 0, errors.New("unexpected query")
		}
		observations.Add(1)
		if healthy.Load() {
			return 0.1, nil
		}
		return 0.9, nil
	})

	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	eng := engine.New(db, reg, engine.WithMetricsProviderBuilder(func(_ context.Context, a *config.Analysis) (analysis.MetricsProvider, error) {
		if a.Plugin != executable || a.SHA256 != pin {
			return nil, errors.New("unexpected metric provider selection")
		}
		return provider, nil
	}))
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, security.DefaultRBACPolicy())
	t.Cleanup(func() { cancel(); svc.Wait() })
	ctx := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})

	project, err := svc.CreateProject(ctx, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	env, err := svc.CreateEnvironment(ctx, &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: "dev",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT,
		Targets: []*pb.TargetSpec{{Name: "app", Driver: "kubernetes", Config: map[string]*pb.Value{
			"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest),
		}, MetricPlugin: &pb.MetricPluginCheck{Provider: "checkout-metrics", Metrics: []*pb.PluginMetric{{Name: "signal", Query: query}}, Condition: "signal < 0.5"}}},
	})
	must(t, err)
	registration := func(sha string) string {
		return fmt.Sprintf(`{"checkout-metrics":{"path":%q,"sha256":%q,"environmentId":%q,"targetRef":%q}}`, executable, sha, env.GetId(), ref)
	}
	t.Setenv("ROLLOPS_METRIC_PROVIDERS", registration(pin))
	if !env.GetTargets()[0].GetMetricPluginConfigured() || strings.Contains(env.String(), query) {
		t.Fatalf("environment did not project the check safely: %v", env)
	}
	image := digest.Of([]byte("test image")).String()
	art, err := svc.RegisterArtifact(ctx, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	rel, err := svc.CreateRelease(ctx, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: art.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	})
	must(t, err)
	reviewed, err := svc.CreatePlan(ctx, &pb.CreatePlanRequest{EnvironmentId: env.GetId(), ReleaseId: rel.GetId(),
		Strategy: pb.Strategy_STRATEGY_ROLLING})
	must(t, err)
	body, err := protojson.Marshal(reviewed)
	must(t, err)
	if observations.Load() != 0 || !strings.Contains(string(body), "verification.metric-plugin.digest") ||
		strings.Contains(string(body), query) || strings.Contains(string(body), executable) {
		t.Fatalf("plan contacted the provider or exposed its descriptor: %s", body)
	}
	apply := &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}
	t.Setenv("ROLLOPS_METRIC_PROVIDERS", registration(strings.Repeat("b", 64)))
	if _, err := svc.ApplyPlan(ctx, apply); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed provider pin accepted: %v, target calls %d", err, target.calls.Load())
	}
	t.Setenv("ROLLOPS_METRIC_PROVIDERS", registration(pin))
	d, err := svc.ApplyPlan(ctx, apply)
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return svc.GetDeployment(ctx, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	t.Setenv("ROLLOPS_METRIC_PROVIDERS", "") // verification still uses the admitted snapshot
	verify := &pb.VerifyDeploymentRequest{DeploymentId: d.GetId()}
	failed, err := svc.VerifyDeployment(ctx, verify)
	must(t, err)
	if failed.GetRun().GetVerdict() != pb.Verdict_VERDICT_FAIL || observations.Load() != 1 {
		t.Fatalf("verification did not observe the failing sample: %v, requests %d", failed, observations.Load())
	}
	stored, err := svc.GetVerificationRun(ctx, &pb.GetVerificationRunRequest{Id: failed.GetRun().GetId()})
	must(t, err)
	if stored.GetVerdict() != pb.Verdict_VERDICT_FAIL || strings.Contains(stored.String(), query) {
		t.Fatalf("stored verification evidence: %v", stored)
	}
	promote := &pb.PromoteDeploymentRequest{DeploymentId: d.GetId()}
	if _, err := svc.PromoteDeployment(ctx, promote); !errors.Is(err, engine.ErrVerificationFailed) {
		t.Fatalf("promotion ignored a failing sample: %v", err)
	}
	healthy.Store(true)
	if promoted, err := svc.PromoteDeployment(ctx, promote); err != nil || promoted.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED {
		t.Fatalf("promotion with passing metrics: %v, %v", promoted, err)
	}
}
