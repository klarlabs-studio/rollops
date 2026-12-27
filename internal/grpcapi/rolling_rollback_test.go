package grpcapi

import (
	"slices"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

func TestReviewedAutomaticRollingRollback(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		optIn, authorized, healthy, unknown, drifted bool
		immediate, failDuringApply, retryObservation bool
		wantPhase                                    rollout.Phase
	}{
		{name: "restore after definitive failure", optIn: true, authorized: true, wantPhase: rollout.PhaseRolledBack},
		{name: "handle definitive health failure during apply", optIn: true, authorized: true, immediate: true, failDuringApply: true, wantPhase: rollout.PhaseRolledBack},
		{name: "recover a definitive health failure recorded during apply", optIn: true, authorized: true, failDuringApply: true, wantPhase: rollout.PhaseRolledBack},
		{name: "recover after an inconclusive observation", optIn: true, authorized: true, unknown: true, retryObservation: true, wantPhase: rollout.PhaseRolledBack},
		{name: "deny unscoped system caller", optIn: true, wantPhase: rollout.PhaseVerifying},
		{name: "wait on inconclusive health", optIn: true, authorized: true, unknown: true, wantPhase: rollout.PhaseVerifying},
		{name: "await promotion on success", optIn: true, authorized: true, healthy: true, wantPhase: rollout.PhaseVerifying},
		{name: "preserve unrelated live state", optIn: true, authorized: true, drifted: true, wantPhase: rollout.PhaseVerifying},
		{name: "require the reviewed opt-in", authorized: true, wantPhase: rollout.PhaseVerifying},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, target, eng := deploymentEngine(t)
			target.trackAppliedFingerprint = true
			actor := rollout.Identity{Kind: "human", Name: "admin"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, release, _ := seedDeployment(t, db, principal)
			next := registerNextDeploymentRelease(t, db, principal, release)
			service := deploy.New(eng, db)
			auth := func(config.Target) error { return nil }

			command := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: release.ID,
				Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour}
			baseline, err := service.PlanDeployment(ctx, command, nil)
			mustDeploy(t, err)
			_, err = service.ApplyStoredPlan(ctx, baseline.ID, actor, auth)
			mustDeploy(t, err)
			_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
			mustDeploy(t, err)
			baselineFingerprint := target.fingerprint

			command.ReleaseID, command.AutomaticRollback = next.ID, tc.optIn
			proposal, err := service.PlanDeployment(ctx, command, nil)
			mustDeploy(t, err)
			target.afterApply = func() {
				if target.fingerprint == baselineFingerprint {
					target.unhealthy, target.healthUnknown = false, false
					return
				}
				target.unhealthy = tc.failDuringApply
			}
			policy := security.DefaultRBACPolicy()
			if tc.authorized {
				policy.DefineRole(security.Role{Name: "rolling-undo", Grants: []security.Grant{{
					Perm: security.PermRollback, Scope: security.Scope{TargetRef: "checkout/dev/app"},
				}}})
				policy.Bind("system:rolling-rollback", "rolling-undo")
			}
			api := newCatalogService(t, ctx, eng, db, policy)
			if tc.immediate {
				_, err := api.ApplyPlan(catalog.WithCaller(ctx, actor), &pb.ApplyPlanRequest{PlanId: string(proposal.ID), PlanHash: proposal.Hash.String()})
				mustDeploy(t, err)
				api.Wait()
			} else {
				result, err := service.ApplyStoredPlan(ctx, proposal.ID, actor, auth)
				if tc.failDuringApply {
					if err == nil || result == nil || result.Phase != rollout.PhaseFailed {
						t.Fatalf("expected a recorded target health failure, got %+v and %v", result, err)
					}
				} else {
					mustDeploy(t, err)
					target.unhealthy = !tc.healthy && !tc.unknown
					target.healthUnknown = tc.unknown
					if tc.drifted {
						target.fingerprint = "another-live-release"
					}
				}
				if tc.retryObservation {
					api.RecoverAutomaticRollbacks(ctx)
					pending, err := eng.Status(ctx, string(proposal.ID))
					mustDeploy(t, err)
					if pending.Phase != rollout.PhaseVerifying || len(target.applied) != 2 {
						t.Fatalf("inconclusive observation changed deployment: %s (%d writes)", pending.Phase, len(target.applied))
					}
					target.healthUnknown, target.unhealthy = false, true
				}
			}
			api.RecoverAutomaticRollbacks(ctx)
			result, err := eng.Status(ctx, string(proposal.ID))
			mustDeploy(t, err)
			if result.Phase != tc.wantPhase {
				t.Fatalf("phase = %s, want %s", result.Phase, tc.wantPhase)
			}
			wantWrites := 2
			if tc.wantPhase == rollout.PhaseRolledBack {
				wantWrites = 3
				deploymentID, err := identity.DeploymentIDForPlan(proposal.ID)
				mustDeploy(t, err)
				timeline, err := db.Events().ForAggregate(ctx, event.AggregateDeployment, string(deploymentID), port.Page{Limit: 20})
				mustDeploy(t, err)
				failure := slices.IndexFunc(timeline, func(e event.Event) bool {
					return e.Type == event.DeploymentFailed && e.Metadata[event.FailureCauseKey] == event.FailureCauseRollingVerification
				})
				if failure < 0 || failure+2 != len(timeline)-1 || timeline[failure+1].Type != event.RollbackStarted {
					t.Fatalf("expected verification failure, restore intent, and completed restore: %+v", timeline)
				}
				tail := timeline[len(timeline)-1]
				if target.fingerprint != baselineFingerprint || tail.Type != event.RollbackCompleted ||
					tail.Principal.ID != "rolling-rollback" || tail.Principal.Type != identity.PrincipalSystem {
					t.Fatalf("unexpected verified restore %s %+v", target.fingerprint, tail)
				}
			}
			if len(target.applied) != wantWrites {
				t.Fatalf("writes = %d, want %d", len(target.applied), wantWrites)
			}
		})
	}
}
