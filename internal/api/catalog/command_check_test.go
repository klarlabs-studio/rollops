package catalog_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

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

type probeCommandRunner struct {
	calls atomic.Int32
	exit  atomic.Int32
}

func (r *probeCommandRunner) Run(_ context.Context, args []string) (int, error) {
	r.calls.Add(1)
	if len(args) != 2 || args[0] != "/usr/bin/true" || args[1] != "private-argument" {
		return -1, fmt.Errorf("unexpected command")
	}
	return int(r.exit.Load()), nil
}

func TestNamedCommandUsesReviewedOperatorRegistration(t *testing.T) {
	const registry = "ROLLOPS_SMOKE_COMMANDS"
	const registration = `{"checkout-check":["/usr/bin/true","private-argument"]}`
	t.Setenv(registry, registration)
	runner := &probeCommandRunner{}
	runner.exit.Store(2)

	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	close(target.release)
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	eng := engine.New(db, reg, engine.WithSmokeRunner(runner))
	lifetime, cancel := context.WithCancel(t.Context())
	svc := catalogapi.New(lifetime, eng, db, security.DefaultRBACPolicy())
	t.Cleanup(func() { cancel(); svc.Wait() })
	ctx := catalogapi.WithCaller(lifetime, rollout.Identity{Kind: "human", Name: "admin"})

	project, err := svc.CreateProject(ctx, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	const ref = "checkout/dev/command-app"
	var input pb.CreateEnvironmentRequest
	must(t, protojson.Unmarshal([]byte(`{
		"name":"dev","kind":"ENVIRONMENT_KIND_DEVELOPMENT",
		"targets":[{"name":"app","driver":"kubernetes",
			"commandCheck":{"command":"checkout-check","expectExit":0,"timeout":"0.5s"}}]
	}`), &input))
	input.ProjectId = project.GetId()
	input.Targets[0].Config = map[string]*pb.Value{
		"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest),
	}
	env, err := svc.CreateEnvironment(ctx, &input)
	must(t, err)
	envBody, err := protojson.Marshal(env)
	must(t, err)
	if !strings.Contains(string(envBody), `"commandCheckConfigured":true`) || strings.Contains(string(envBody), "checkout-check") {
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
	if runner.calls.Load() != 0 || !strings.Contains(string(body), "verification.command.digest") ||
		strings.Contains(string(body), "private-argument") || strings.Contains(string(body), "checkout-check") {
		t.Fatalf("plan invoked the command or exposed its descriptor: %s", body)
	}
	apply := &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}
	t.Setenv(registry, `{"checkout-check":["/usr/bin/true","different"]}`)
	if _, err := svc.ApplyPlan(ctx, apply); !errors.Is(err, plan.ErrPlanStale) || target.calls.Load() != 0 {
		t.Fatalf("changed command accepted: %v, target calls %d", err, target.calls.Load())
	}
	t.Setenv(registry, registration)
	d, err := svc.ApplyPlan(ctx, apply)
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return svc.GetDeployment(ctx, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	t.Setenv(registry, `{"checkout-check":["/usr/bin/true","after-admission"]}`)
	verify := &pb.VerifyDeploymentRequest{DeploymentId: d.GetId()}
	unavailable, err := svc.VerifyDeployment(ctx, verify)
	must(t, err)
	if unavailable.GetRun().GetVerdict() != pb.Verdict_VERDICT_ERROR || runner.calls.Load() != 0 {
		t.Fatalf("verification invoked a command other than the one reviewed: %v, calls %d", unavailable, runner.calls.Load())
	}
	t.Setenv(registry, registration)
	failed, err := svc.VerifyDeployment(ctx, verify)
	must(t, err)
	if failed.GetRun().GetVerdict() != pb.Verdict_VERDICT_FAIL || runner.calls.Load() != 1 || strings.Contains(failed.String(), "private-argument") {
		t.Fatalf("verification did not safely report the unexpected exit: %v, calls %d", failed, runner.calls.Load())
	}
	promote := &pb.PromoteDeploymentRequest{DeploymentId: d.GetId()}
	if _, err := svc.PromoteDeployment(ctx, promote); !errors.Is(err, engine.ErrVerificationFailed) {
		t.Fatalf("promotion ignored the unexpected exit: %v", err)
	}
	runner.exit.Store(0)
	if promoted, err := svc.PromoteDeployment(ctx, promote); err != nil || promoted.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED {
		t.Fatalf("promotion with passing command: %v, %v", promoted, err)
	}
}
