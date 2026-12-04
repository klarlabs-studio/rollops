package grpcapi

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/grpcapi/rollopsv1"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	pt "go.klarlabs.de/rollops/pkg/target"
)

type recordingDeploymentTarget struct {
	fakeTarget
	applied     []pt.Manifest
	fingerprint string
}

func (f *recordingDeploymentTarget) Apply(_ context.Context, m pt.Manifest) (pt.Result, error) {
	f.applied = append(f.applied, m)
	return pt.Result{Changed: true}, nil
}

func (f *recordingDeploymentTarget) Observe(context.Context) (pt.Fingerprint, error) {
	return pt.Fingerprint{Value: f.fingerprint}, nil
}

func TestStoredDeploymentPlanThroughCLI(t *testing.T) {
	for _, mode := range []string{"local", "daemon"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, target, eng := deploymentEngine(t)
			svc := deploy.New(eng, db)
			principal := identity.Principal{ID: "felix", Type: identity.PrincipalHuman}
			env, rel, image := seedDeployment(t, db, principal)
			p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
				Actor: principal, Lifetime: time.Hour,
			}, func(context.Context, deploy.PolicyRequest) (policy.Decision, error) {
				return policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(target.applied) != 0 {
				t.Fatal("planning applied the target")
			}

			actor := rollout.Identity{Kind: "human", Name: "felix"}
			var ops cli.Operations = cli.EngineOps{Engine: eng, Actor: actor, Deployments: &svc}
			if mode == "daemon" {
				rpc := dialServer(t, serverFor(eng, &svc))
				denied := &Client{rpc: rpc, token: "t-bot"}
				if _, err := denied.ApplyStoredPlan(ctx, string(p.ID)); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("viewer apply = %v, want PermissionDenied", err)
				}
				_, err := rpc.Apply(withToken("t-felix"), &rollopsv1.ApplyRequest{Config: cfgYAML, PlanId: string(p.ID)})
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("mixed apply = %v, want InvalidArgument", err)
				}
				ops = &Client{rpc: rpc, token: "t-felix"}
			}
			var out bytes.Buffer
			app := &cli.App{Ops: ops, Out: &out, Actor: actor}
			for range 2 {
				if err := app.Run(ctx, []string{"apply", "--plan-id", string(p.ID)}); err != nil {
					t.Fatal(err)
				}
			}
			if len(target.applied) != 1 || !bytes.Contains(target.applied[0].Spec, []byte(image)) {
				t.Fatalf("target apply count = %d, want one apply of %s", len(target.applied), image)
			}
			if !strings.Contains(out.String(), "verifying") {
				t.Fatalf("apply output = %q, want verifying", &out)
			}
		})
	}
}

func TestStoredDeploymentPlanRefusals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision policy.Decision
		expire   bool
		revise   bool
		drift    bool
		freeze   bool
		want     error
		wantCode codes.Code
	}{
		{name: "expired", expire: true, want: plan.ErrPlanExpired, wantCode: codes.FailedPrecondition},
		{name: "environment revision changed", revise: true, want: plan.ErrPlanStale, wantCode: codes.FailedPrecondition},
		{name: "target changed", drift: true, want: engine.ErrPlanChanged, wantCode: codes.FailedPrecondition},
		{name: "freeze", freeze: true, want: security.ErrFrozen, wantCode: codes.FailedPrecondition},
		{name: "policy denied", decision: policy.Decision{Reasons: []policy.Reason{{Code: "denied"}}},
			want: deploy.ErrPolicyRefused, wantCode: codes.PermissionDenied},
		{name: "pending approval", decision: policy.Decision{Allowed: true, Requirements: []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}},
			want: deploy.ErrPolicyRefused, wantCode: codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			freeze := security.NewFreeze()
			db, target, eng := deploymentEngine(t, engine.WithGuardrails(&security.Guardrails{Freeze: freeze}))
			svc := deploy.New(eng, db)
			principal := identity.Principal{ID: "felix", Type: identity.PrincipalHuman}
			actor := rollout.Identity{Kind: "human", Name: "felix"}
			env, rel, _ := seedDeployment(t, db, principal)
			target.fingerprint = "external marker"
			lifetime := time.Hour
			if tc.expire {
				lifetime = time.Nanosecond
			}
			decision := tc.decision
			if len(decision.Requirements) == 0 && len(decision.Reasons) == 0 {
				decision.Allowed = true
			}
			decision.Risk.Level = policy.RiskLow
			p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
				Actor: principal, Lifetime: lifetime,
			}, func(context.Context, deploy.PolicyRequest) (policy.Decision, error) { return decision, nil })
			mustDeploy(t, err)
			if p.Operations[0].Diff.Changes[0].From == target.fingerprint {
				t.Fatal("plan persisted a raw provider marker")
			}
			if tc.revise {
				env.Labels = map[string]string{"new": "revision"}
				_, err := db.Environments().Update(ctx, env)
				mustDeploy(t, err)
			}
			if tc.drift {
				target.fingerprint = "another marker"
			}
			if tc.freeze {
				freeze.Engage(actor, "maintenance")
			}
			local := cli.EngineOps{Engine: eng, Actor: actor, Deployments: &svc}
			if _, err := local.ApplyStoredPlan(ctx, string(p.ID)); !errors.Is(err, tc.want) {
				t.Fatalf("local apply = %v, want %v", err, tc.want)
			}
			remote := &Client{rpc: dialServer(t, serverFor(eng, &svc)), token: "t-felix"}
			if _, err := remote.ApplyStoredPlan(ctx, string(p.ID)); status.Code(err) != tc.wantCode {
				t.Fatalf("daemon apply = %v, want %s", err, tc.wantCode)
			}
			if _, err := db.LoadRollout(ctx, string(p.ID)); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("rollout written after refusal: %v", err)
			}
			if len(target.applied) != 0 {
				t.Fatal("target applied after refusal")
			}
		})
	}
}

func deploymentEngine(t *testing.T, opts ...engine.Option) (*sqlite.Store, *recordingDeploymentTarget, *engine.Engine) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "deploy.db"))
	mustDeploy(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &recordingDeploymentTarget{}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", func(config.Target) (pt.Target, error) { return target, nil })
	return db, target, engine.New(db, reg, opts...)
}

func seedDeployment(t *testing.T, db *sqlite.Store, actor identity.Principal) (environment.Environment, release.Release, string) {
	t.Helper()
	ctx := t.Context()
	ids, clock := identity.NewSequenceGenerator(), identity.NewSystemClock()
	prj, err := project.New(ids, clock, project.Project{Name: "checkout"})
	mustDeploy(t, err)
	_, err = db.Projects().Create(ctx, prj)
	mustDeploy(t, err)

	env, err := environment.New(ids, environment.Environment{
		ProjectID: prj.ID, Name: "dev", Kind: environment.KindDevelopment,
		Targets: []environment.TargetBinding{{
			Name: "app", Driver: "kubernetes",
			Config: map[string]value.Ref{
				"ref":       value.Literal("checkout/dev/app"),
				"namespace": value.Literal("checkout"),
				"resource":  value.Literal("deployment/app"),
				"manifest": value.Literal(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: checkout
spec:
  selector:
    matchLabels: {app: checkout}
  template:
    metadata:
      labels: {app: checkout}
    spec:
      containers:
        - name: app
          image: example.com/checkout:reviewed
`),
			},
		}},
	})
	mustDeploy(t, err)
	env.Revision, err = db.Environments().Create(ctx, env)
	mustDeploy(t, err)

	d := digest.Of([]byte("immutable image"))
	image := "example.com/checkout@" + d.String()
	a, err := artifact.New(ids, clock, artifact.Artifact{
		ProjectID: prj.ID, Kind: artifact.KindOCIImage, Digest: d, Locator: image,
	})
	mustDeploy(t, err)
	mustDeploy(t, db.Artifacts().Create(ctx, a))
	rel, err := release.New(ids, clock, actor, release.Release{
		ProjectID: prj.ID, Version: "1.0.0",
		Source:    provenance.SourceRevision{Provider: provenance.ProviderGit, Repository: "https://example.com/checkout", Revision: "0123456789012345678901234567890123456789"},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	mustDeploy(t, err)
	mustDeploy(t, db.Releases().Create(ctx, rel))
	return env, rel, image
}

func mustDeploy(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
