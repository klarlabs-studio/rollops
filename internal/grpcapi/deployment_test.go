package grpcapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type recordingDeploymentTarget struct {
	applied                 []rollout.Manifest
	fingerprint             string
	trackAppliedFingerprint bool
	unhealthy               bool
	healthUnknown           bool
	afterApply              func()
}

func (f *recordingDeploymentTarget) Apply(_ context.Context, m rollout.Manifest) (targetv1.ApplyResult, error) {
	f.applied = append(f.applied, m)
	if f.trackAppliedFingerprint {
		f.fingerprint = m.Checksum
	}
	if f.afterApply != nil {
		f.afterApply()
	}
	return targetv1.ApplyResult{Changed: true}, nil
}

func (f *recordingDeploymentTarget) Observe(context.Context) (rollout.Fingerprint, error) {
	return rollout.Fingerprint{Value: f.fingerprint}, nil
}

func (f *recordingDeploymentTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	if f.healthUnknown {
		return targetv1.HealthStatus{State: targetv1.HealthUnknown}, nil
	}
	if f.unhealthy {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy}, nil
	}
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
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
			rbac := security.LocalRBACPolicy()
			rbac.Bind("human:felix", security.RoleAdmin)
			rbac.Bind("agent:viewer", security.RoleAgent)
			service := catalogapi.New(ctx, eng, db, rbac)
			ops := cli.InProcess(service, actor)
			if mode == "daemon" {
				addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{
					"t-felix": actor, "t-viewer": {Kind: "agent", Name: "viewer"},
				}))
				denied := dialCatalog(t, addr, "t-viewer")
				req := &pb.ApplyPlanRequest{PlanId: string(p.ID), PlanHash: p.Hash.String()}
				if _, err := denied.Catalog().ApplyPlan(ctx, req); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("viewer apply = %v, want PermissionDenied", err)
				}
				ops = cli.Remote(dialCatalog(t, addr, "t-felix").Catalog())
			}
			var out bytes.Buffer
			app := &cli.App{Typed: ops, Out: &out}
			for range 2 {
				mustDeploy(t, app.Run(ctx, []string{"deploy", "--plan-id", string(p.ID), "--plan-hash", p.Hash.String(), "--idempotency-key", "apply-reviewed"}))
			}
			service.Wait()
			if len(target.applied) != 1 || !bytes.Contains(target.applied[0].Spec, []byte(image)) {
				t.Fatalf("target apply count = %d, want one apply of %s", len(target.applied), image)
			}
			if !strings.Contains(out.String(), "verifying") {
				t.Fatalf("apply output = %q, want verifying", &out)
			}
			root, err := svc.Timeline(ctx, p.ID, port.Page{Limit: 1})
			mustDeploy(t, err)
			if len(root) != 1 || root[0].Type != event.DeploymentPlanCreated || root[0].Principal.ID != principal.ID {
				t.Fatalf("plan timeline root = %+v", root)
			}
			rest, err := svc.Timeline(ctx, p.ID, port.Page{After: root[0].Sequence})
			mustDeploy(t, err)
			if len(rest) != 2 || rest[0].Type != event.DeploymentStarted || rest[1].Type != event.DeploymentVerificationStarted {
				t.Fatalf("deployment timeline = %+v", rest)
			}
			if rest[0].AggregateType != event.AggregateDeployment || rest[0].Principal.ID != actor.Name ||
				rest[0].CorrelationID != root[0].ID || rest[0].CausationID != root[0].ID ||
				rest[1].CorrelationID != root[0].ID || rest[1].CausationID != rest[0].ID {
				t.Fatalf("uncorrelated deployment events = %+v", rest)
			}
			promoter := rollout.Identity{Kind: "human", Name: "release-operator"}
			promoted, err := eng.PromoteAdmitted(ctx, p.ID, promoter, "")
			mustDeploy(t, err)
			final, err := svc.Timeline(ctx, p.ID, port.Page{After: rest[1].Sequence})
			mustDeploy(t, err)
			if promoted.Phase != rollout.PhasePromoted || len(final) != 1 || final[0].Type != event.DeploymentPromoted ||
				final[0].Principal.ID != promoter.Name || final[0].CausationID != rest[1].ID || final[0].CorrelationID != root[0].ID {
				t.Fatalf("promotion = %s, events = %+v", promoted.Phase, final)
			}
			history, err := db.History(ctx, promoted.TargetRef)
			mustDeploy(t, err)
			if len(history) == 0 || history[0].Phase != rollout.PhasePromoted {
				t.Fatalf("legacy history = %+v", history)
			}

		})
	}
}

func TestStoredImageDeploymentUsesReleaseOperation(t *testing.T) {
	ctx := t.Context()
	db, target, eng := deploymentEngine(t)
	svc := deploy.New(eng, db)
	principal := identity.Principal{ID: "felix", Type: identity.PrincipalHuman}
	env, rel, _ := seedDeployment(t, db, principal)
	p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
		Actor: principal, Lifetime: time.Hour,
	}, nil)
	mustDeploy(t, err)
	if operation := p.Operations[0].ID; operation != "release-image" {
		t.Fatalf("operation = %q, want release-image", operation)
	}

	// Simulate a reviewed plan saved by a prior build with the earlier image operation ID.
	p.Operations[0].ID = "legacy-image"
	ids, clock := identity.NewGenerator(), identity.NewSystemClock()
	saved, err := plan.New(ids, clock, principal, time.Hour, p)
	mustDeploy(t, err)
	mustDeploy(t, db.Plans().Create(ctx, saved))
	_, err = svc.ApplyStoredPlan(ctx, saved.ID, rollout.Identity{Kind: "human", Name: principal.ID},
		func(config.Target) error { return nil })
	mustDeploy(t, err)
	loaded, err := db.Plans().Get(ctx, saved.ID)
	mustDeploy(t, err)
	if len(target.applied) != 1 || loaded.Hash != saved.Hash || loaded.Operations[0].ID != saved.Operations[0].ID {
		t.Fatalf("saved plan changed or was not applied: writes = %d, plan = %+v", len(target.applied), loaded)
	}
}

// A release can drift while continuing to advertise the reviewed fingerprint.
type driftDeploymentTarget struct {
	*recordingDeploymentTarget
	drifted bool
	failure error
}

func (f *driftDeploymentTarget) Diff(context.Context, rollout.Manifest) (string, error) {
	if f.drifted {
		return "private provider details", f.failure
	}
	return "", f.failure
}

func TestStoredDeploymentPlanReviewsDriftBeforeRepair(t *testing.T) {
	for _, tc := range []struct {
		name         string
		driftAtPlan  bool
		driftAtApply bool
	}{
		{name: "drift appears", driftAtApply: true},
		{name: "drift resolves", driftAtPlan: true},
		{name: "reviewed repair", driftAtPlan: true, driftAtApply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, recorder, _ := deploymentEngine(t)
			target := &driftDeploymentTarget{recordingDeploymentTarget: recorder}
			recorder.trackAppliedFingerprint = true
			reg := itarget.NewRegistry()
			reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
			eng := engine.New(db, reg)
			principal := identity.Principal{ID: "felix", Type: identity.PrincipalHuman}
			actor := rollout.Identity{Kind: "human", Name: principal.ID}
			env, rel, _ := seedDeployment(t, db, principal)
			cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
				Actor: principal, Lifetime: time.Hour}
			authorize := func(config.Target) error { return nil }
			svc := deploy.New(eng, db)
			baseline, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			_, err = svc.ApplyStoredPlan(ctx, baseline.ID, actor, authorize)
			mustDeploy(t, err)
			_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
			mustDeploy(t, err)
			target.drifted = tc.driftAtPlan
			target.failure = errors.New("private provider details")
			if _, err := svc.PlanDeployment(ctx, cmd, nil); !errors.Is(err, engine.ErrTargetUnavailable) ||
				strings.Contains(err.Error(), target.failure.Error()) {
				t.Fatalf("inconclusive drift plan = %v", err)
			}
			target.failure = nil
			proposal, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			changes := proposal.Operations[0].Diff.Changes
			last := changes[len(changes)-1]
			if repair := last == (plan.Change{Path: "manifest.drifted", From: "true", To: "false"}); repair != tc.driftAtPlan {
				t.Fatalf("plan changes = %+v, want reviewed repair = %v", changes, tc.driftAtPlan)
			}
			target.drifted = tc.driftAtApply
			target.failure = errors.New("private provider details")
			if _, err := svc.ApplyStoredPlan(ctx, proposal.ID, actor, authorize); !errors.Is(err, engine.ErrTargetUnavailable) ||
				strings.Contains(err.Error(), target.failure.Error()) || len(recorder.applied) != 1 {
				t.Fatalf("inconclusive drift admission = %v, writes = %d", err, len(recorder.applied))
			}
			target.failure = nil
			_, err = svc.ApplyStoredPlan(ctx, proposal.ID, actor, authorize)
			if tc.driftAtApply != tc.driftAtPlan {
				if !errors.Is(err, engine.ErrPlanChanged) || len(recorder.applied) != 1 {
					t.Fatalf("changed live drift applied without review: %v, writes = %d", err, len(recorder.applied))
				}
				return
			}
			mustDeploy(t, err)
			if len(recorder.applied) != 2 {
				t.Fatalf("reviewed repair did not apply: writes = %d", len(recorder.applied))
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
		{name: "freeze", freeze: true, want: security.ErrFrozen, wantCode: codes.PermissionDenied},
		{name: "policy denied", decision: policy.Decision{Reasons: []policy.Reason{{Code: "denied"}}},
			want: deploy.ErrPolicyRefused, wantCode: codes.PermissionDenied},
		{name: "pending approval", decision: policy.Decision{Allowed: true, Requirements: []policy.Requirement{{Type: policy.RequireApproval, Count: 1}}},
			want: deploy.ErrPolicyRefused, wantCode: codes.FailedPrecondition},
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
			if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, func(config.Target) error { return nil }); !errors.Is(err, tc.want) {
				t.Fatalf("local apply = %v, want %v", err, tc.want)
			}
			rbac := security.LocalRBACPolicy()
			rbac.Bind("human:felix", security.RoleAdmin)
			service := catalogapi.New(ctx, eng, db, rbac)
			addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{"t-felix": actor}))
			remote := dialCatalog(t, addr, "t-felix")
			if _, err := remote.Catalog().ApplyPlan(ctx, &pb.ApplyPlanRequest{PlanId: string(p.ID), PlanHash: p.Hash.String()}); status.Code(err) != tc.wantCode {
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

func TestStoredDeploymentStartsTimelineForPreEventPlan(t *testing.T) {
	ctx := t.Context()
	db, _, eng := deploymentEngine(t)
	svc := deploy.New(eng, db)
	principal := identity.Principal{ID: "builder", Type: identity.PrincipalService}
	env, rel, _ := seedDeployment(t, db, principal)
	template, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
		Actor: principal, Lifetime: time.Hour,
	}, func(context.Context, deploy.PolicyRequest) (policy.Decision, error) {
		return policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}}, nil
	})
	mustDeploy(t, err)
	p, err := plan.New(identity.NewGenerator(), identity.NewSystemClock(), principal, time.Hour, template)
	mustDeploy(t, err)
	mustDeploy(t, db.Plans().Create(ctx, p))

	empty, err := svc.Timeline(ctx, p.ID, port.Page{})
	mustDeploy(t, err)
	if len(empty) != 0 {
		t.Fatalf("pre-event plan already has a timeline: %+v", empty)
	}
	_, err = svc.ApplyStoredPlan(ctx, p.ID, rollout.Identity{Kind: "ci", Name: principal.ID}, func(config.Target) error { return nil })
	mustDeploy(t, err)
	got, err := svc.Timeline(ctx, p.ID, port.Page{})
	mustDeploy(t, err)
	if len(got) != 2 || got[0].Type != event.DeploymentStarted || got[0].Principal.Type != identity.PrincipalService ||
		got[0].CorrelationID != got[0].ID || got[0].CausationID != "" || got[1].CorrelationID != got[0].ID || got[1].CausationID != got[0].ID {
		t.Fatalf("pre-event plan timeline after apply = %+v", got)
	}
}

func TestStoredDeploymentEventFailureRollsBackState(t *testing.T) {
	for _, kind := range []event.Type{event.DeploymentPlanCreated, event.DeploymentStarted, event.DeploymentApproved} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "migration.db")
			db, target, eng := deploymentEngineAt(t, path)
			maintenance, err := sql.Open("sqlite", path)
			mustDeploy(t, err)
			defer func() { _ = maintenance.Close() }()
			_, err = maintenance.ExecContext(ctx, `CREATE TRIGGER reject_event BEFORE INSERT ON events
				WHEN new.type = '`+string(kind)+`'
				BEGIN SELECT RAISE(ABORT, 'event write failed'); END`)
			mustDeploy(t, err)

			svc := deploy.New(eng, db)
			principal := identity.Principal{ID: "felix", Type: identity.PrincipalHuman}
			env, rel, _ := seedDeployment(t, db, principal)
			p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
				Actor: principal, Lifetime: time.Hour,
			}, func(context.Context, deploy.PolicyRequest) (policy.Decision, error) {
				return policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}}, nil
			})
			switch kind {
			case event.DeploymentPlanCreated:
				if err == nil || !strings.Contains(err.Error(), "event write failed") {
					t.Fatalf("plan mutation error = %v", err)
				}
				var count int
				mustDeploy(t, maintenance.QueryRowContext(ctx, "SELECT count(*) FROM plans").Scan(&count))
				entries, err := db.Events().Timeline(ctx, port.Page{})
				mustDeploy(t, err)
				if count != 0 || len(entries) != 0 {
					t.Fatalf("failed plan left %d plans and %d events", count, len(entries))
				}
			case event.DeploymentApproved:
				mustDeploy(t, err)
				_, err = svc.RecordApproval(ctx, deploy.ApprovalCommand{
					PlanID: p.ID, Hash: p.Hash, Decision: policy.ApprovalGranted,
					Actor: identity.Principal{ID: "reviewer", Type: identity.PrincipalHuman},
				}, func(config.Target) error { return nil })
				if err == nil || !strings.Contains(err.Error(), "event write failed") {
					t.Fatalf("approval mutation error = %v", err)
				}
				approvals, err := db.Approvals().ListForPlan(ctx, p.ID)
				mustDeploy(t, err)
				if len(approvals) != 0 {
					t.Fatal("event write failure left a durable approval")
				}
			case event.DeploymentStarted:
				mustDeploy(t, err)
				_, err = svc.ApplyStoredPlan(ctx, p.ID, rollout.Identity{Kind: "human", Name: "felix"}, func(config.Target) error { return nil })
				if err == nil || !strings.Contains(err.Error(), "event write failed") {
					t.Fatalf("apply mutation error = %v", err)
				}
				if _, err := db.LoadRollout(ctx, string(p.ID)); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("failed apply left a rollout: %v", err)
				}
				history, err := db.History(ctx, "checkout/dev/app")
				mustDeploy(t, err)
				entries, err := svc.Timeline(ctx, p.ID, port.Page{})
				mustDeploy(t, err)
				if len(history) != 0 || len(entries) != 1 || entries[0].Type != event.DeploymentPlanCreated {
					t.Fatalf("failed apply left %d history rows and %d timeline events", len(history), len(entries))
				}
			}
			if len(target.applied) != 0 {
				t.Fatal("target applied after durable transition failed")
			}
		})
	}
}

func deploymentEngine(t *testing.T, opts ...engine.Option) (*sqlite.Store, *recordingDeploymentTarget, *engine.Engine) {
	t.Helper()
	return deploymentEngineAt(t, filepath.Join(t.TempDir(), "deploy.db"), opts...)
}

func deploymentEngineAt(t *testing.T, path string, opts ...engine.Option) (*sqlite.Store, *recordingDeploymentTarget, *engine.Engine) {
	t.Helper()
	db, err := sqlite.Open(path)
	mustDeploy(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &recordingDeploymentTarget{}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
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
