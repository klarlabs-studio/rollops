package grpcapi

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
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
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestPlanApprovalsPersistAndReplay(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "approval.db")
	db, target, eng := deploymentEngineAt(t, path)
	svc := deploy.New(eng, db)
	builder := identity.Principal{ID: "builder", Type: identity.PrincipalService}
	env, rel, _ := seedDeployment(t, db, builder)
	create := func() plan.DeploymentPlan {
		t.Helper()
		p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
			EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
			Actor: builder, Lifetime: time.Hour,
		}, func(context.Context, deploy.PolicyRequest) (policy.Decision, error) {
			return policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow},
				Requirements: []policy.Requirement{{Type: policy.RequireApproval, Count: 2}}}, nil
		})
		mustDeploy(t, err)
		return p
	}
	p, other := create(), create()
	authorize := func(config.Target) error { return nil }
	req := deploy.ApprovalCommand{
		PlanID: p.ID, Hash: p.Hash, Decision: policy.ApprovalGranted,
		Actor: identity.Principal{ID: "reviewer", Type: identity.PrincipalHuman},
	}
	wrong := req
	wrong.Hash = digest.Of([]byte("superseded plan"))
	if _, err := svc.RecordApproval(ctx, wrong, authorize); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("approve mismatched hash = %v", err)
	}
	first, err := svc.RecordApproval(ctx, req, authorize)
	mustDeploy(t, err)
	replay, err := svc.RecordApproval(ctx, req, authorize)
	mustDeploy(t, err)
	if replay.ID != first.ID || len(target.applied) != 0 {
		t.Fatalf("approval replay = %s, want %s and no target writes", replay.ID, first.ID)
	}
	conflict := req
	conflict.Decision, conflict.Reason = policy.ApprovalDenied, "rejected"
	if _, err := svc.RecordApproval(ctx, conflict, authorize); !errors.Is(err, deploy.ErrApprovalConflict) {
		t.Fatalf("changed decision on replay = %v", err)
	}
	mustDeploy(t, db.Close())

	db, target, eng = deploymentEngineAt(t, path)
	svc = deploy.New(eng, db)
	actor := rollout.Identity{Kind: "ci", Name: builder.ID}
	if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize); !errors.Is(err, policy.ErrRequirementUnmet) {
		t.Fatalf("apply with one approver = %v", err)
	}
	second := req
	second.Actor.ID = "other reviewer"
	_, err = svc.RecordApproval(ctx, second, authorize)
	mustDeploy(t, err)
	if _, err := svc.ApplyStoredPlan(ctx, other.ID, actor, authorize); !errors.Is(err, policy.ErrRequirementUnmet) {
		t.Fatalf("apply another plan = %v", err)
	}
	for range 2 {
		r, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
		mustDeploy(t, err)
		if r.Phase != rollout.PhaseVerifying {
			t.Fatalf("phase = %s, want verifying", r.Phase)
		}
	}
	replay, err = svc.RecordApproval(ctx, req, authorize)
	mustDeploy(t, err)
	if replay.ID != first.ID {
		t.Fatalf("approval replay after apply = %s, want %s", replay.ID, first.ID)
	}
	events, err := svc.Timeline(ctx, p.ID, port.Page{})
	mustDeploy(t, err)
	count := 0
	for _, e := range events {
		if e.Type == event.DeploymentApproved {
			count++
		}
	}
	if count != 2 || len(target.applied) != 1 {
		t.Fatalf("timeline approvals = %d, target applies = %d", count, len(target.applied))
	}
	env.Labels = map[string]string{"revision": "new"}
	_, err = db.Environments().Update(ctx, env)
	mustDeploy(t, err)
	req.PlanID, req.Hash = other.ID, other.Hash
	if _, err := svc.RecordApproval(ctx, req, authorize); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("approve after environment revision changed = %v", err)
	}
}

func TestStoredApprovalThroughLocalAndDaemonCLI(t *testing.T) {
	for _, daemon := range []bool{false, true} {
		name := "local"
		if daemon {
			name = "daemon"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, target, eng := deploymentEngine(t, engine.WithGuardrails(&security.Guardrails{
				Floor: security.PolicyFloor{CriticalTargets: map[string]struct{}{"checkout/dev/app": {}}},
			}))
			svc := deploy.New(eng, db)
			builder := identity.Principal{ID: "builder", Type: identity.PrincipalService}
			env, rel, _ := seedDeployment(t, db, builder)
			var additional func(context.Context, deploy.PolicyRequest) (policy.Decision, error)
			if daemon {
				additional = func(context.Context, deploy.PolicyRequest) (policy.Decision, error) {
					return policy.Decision{Allowed: true, Requirements: []policy.Requirement{
						{Type: policy.RequireApproval, Role: "op", Count: 1},
					}}, nil
				}
			}
			p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling,
				Actor: builder, Lifetime: time.Hour,
			}, additional)
			mustDeploy(t, err)
			if p.Policy.Satisfied() || p.Policy.Risk.Score == 0 {
				t.Fatalf("plan policy omitted guardrails or risk: %+v", p.Policy)
			}
			actor := rollout.Identity{Kind: "human", Name: "felix"}
			rbac := security.LocalRBACPolicy()
			rbac.Bind("human:felix", security.RoleAdmin)
			rbac.DefineRole(security.Role{Name: "op", Grants: []security.Grant{{Perm: security.PermApprove}}})
			rbac.Bind("human:felix", "op")
			rbac.Bind("agent:viewer", security.RoleAgent)
			service := newCatalogService(t, ctx, eng, db, rbac)
			ops := cli.InProcess(service, actor)
			wrongHash := digest.Of([]byte("previous revision")).String()
			granted := true
			review := &pb.ReviewPlanRequest{PlanId: string(p.ID), PlanHash: wrongHash, Granted: &granted}
			if daemon {
				addr := listenCatalog(t, NewGRPCServer(service, api.TokenAuth{
					"t-felix": actor, "t-viewer": {Kind: "agent", Name: "viewer"},
				}))
				denied := dialCatalog(t, addr, "t-viewer")
				if _, err := denied.Catalog().ReviewPlan(ctx, review); status.Code(err) != codes.PermissionDenied {
					t.Fatalf("viewer approval = %v, want PermissionDenied", err)
				}
				remote := dialCatalog(t, addr, "t-felix").Catalog()
				if _, err := remote.ReviewPlan(ctx, review); status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("stale approval = %v, want FailedPrecondition", err)
				}
				ops = cli.Remote(remote)
			} else if _, err := service.ReviewPlan(catalogapi.WithCaller(ctx, actor), review); !errors.Is(err, plan.ErrPlanStale) {
				t.Fatalf("stale approval = %v, want plan.ErrPlanStale", err)
			}
			var output bytes.Buffer
			cliApp := &cli.App{Typed: ops, Out: &output}
			mustDeploy(t, cliApp.Run(ctx, []string{"review", string(p.ID), "--plan-hash", p.Hash.String(), "--decision", "grant", "--output", "json"}))
			var approved pb.Approval
			mustDeploy(t, protojson.Unmarshal(output.Bytes(), &approved))
			a, err := db.Approvals().ListForPlan(ctx, p.ID)
			mustDeploy(t, err)
			if len(a) != 1 || string(a[0].ID) != approved.GetId() || len(target.applied) != 0 {
				t.Fatalf("stored approvals = %+v, output = %q, writes = %d", a, output.String(), len(target.applied))
			}
			mustDeploy(t, cliApp.Run(ctx, []string{"deploy", "--plan-id", string(p.ID), "--plan-hash", p.Hash.String()}))
			service.Wait()
			if len(target.applied) != 1 {
				t.Fatalf("target writes after approval = %d", len(target.applied))
			}
		})
	}
}
