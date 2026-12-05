package catalog_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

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

func TestTCPProbePreventsUnverifiedV1Promotion(t *testing.T) {
	provider, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	must(t, err)
	t.Cleanup(func() { _ = provider.Close() })
	address := provider.Addr().String()
	registry := `{"checkout-port":"` + address + `"}`
	t.Setenv(config.TCPProbeEnv, registry)

	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	eng := engine.New(db, reg)
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, security.DefaultRBACPolicy())
	t.Cleanup(func() { cancel(); svc.Wait() })
	ctx := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})

	project, err := svc.CreateProject(ctx, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	const ref = "checkout/dev/tcp-app"
	var input pb.CreateEnvironmentRequest
	must(t, protojson.Unmarshal([]byte(`{
		"name":"dev","kind":"ENVIRONMENT_KIND_DEVELOPMENT",
		"targets":[{"name":"app","driver":"kubernetes",
			"tcpProbe":{"endpoint":"checkout-port","timeout":"1s"}}]
	}`), &input))
	input.ProjectId = project.GetId()
	input.Targets[0].Config = map[string]*pb.Value{
		"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest),
	}
	env, err := svc.CreateEnvironment(ctx, &input)
	must(t, err)
	envBody, err := protojson.Marshal(env)
	must(t, err)
	if !strings.Contains(string(envBody), `"tcpProbeConfigured":true`) || strings.Contains(string(envBody), "checkout-port") {
		t.Fatalf("environment did not project the check safely: %s", envBody)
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
	if !strings.Contains(string(body), "verification.tcp.digest") || strings.Contains(string(body), address) {
		t.Fatalf("plan did not retain a safe probe fingerprint: %s", body)
	}
	must(t, provider.SetDeadline(time.Now().Add(20*time.Millisecond)))
	conn, err := provider.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("planning contacted the TCP endpoint")
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("unexpected accept result: %v", err)
	}

	apply := &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}
	t.Setenv(config.TCPProbeEnv, `{"checkout-port":"127.0.0.1:1"}`)
	if _, err := svc.ApplyPlan(ctx, apply); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed endpoint accepted: %v, target calls %d", err, target.calls.Load())
	}
	t.Setenv(config.TCPProbeEnv, registry)
	d, err := svc.ApplyPlan(ctx, apply)
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return svc.GetDeployment(ctx, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	t.Setenv(config.TCPProbeEnv, "")
	must(t, provider.Close())
	verify := &pb.VerifyDeploymentRequest{DeploymentId: d.GetId()}
	failed, err := svc.VerifyDeployment(ctx, verify)
	must(t, err)
	if failed.GetRun().GetVerdict() != pb.Verdict_VERDICT_FAIL || strings.Contains(failed.String(), address) {
		t.Fatalf("expected a safe, definitive refused-connection verdict: %v", failed)
	}
	promote := &pb.PromoteDeploymentRequest{DeploymentId: d.GetId()}
	if _, err := svc.PromoteDeployment(ctx, promote); !errors.Is(err, engine.ErrVerificationFailed) {
		t.Fatalf("promotion ignored the failed probe: %v", err)
	}
	reopened, err := net.Listen("tcp4", address)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	if promoted, err := svc.PromoteDeployment(ctx, promote); err != nil || promoted.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED {
		t.Fatalf("promotion with passing TCP probe: %v, %v", promoted, err)
	}
}
