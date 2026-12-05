package grpcapi

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

func TestRecoverStoredRollbackAfterInterruption(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupt   bool
		failedFirst bool
		wantPhase   rollout.Phase
		wantEvent   event.Type
	}{
		{name: "interrupted restore is verified", interrupt: true, wantPhase: rollout.PhaseRolledBack, wantEvent: event.RollbackCompleted},
		{name: "interrupted retry is verified", interrupt: true, failedFirst: true, wantPhase: rollout.PhaseRolledBack, wantEvent: event.RollbackCompleted},
		{name: "failed verification waits for explicit retry", wantPhase: rollout.PhaseRollingBack, wantEvent: event.RollbackFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "deploy.db")
			db, target, eng := deploymentEngineAt(t, path)
			target.trackAppliedFingerprint = true
			actor := rollout.Identity{Kind: "human", Name: "release-operator"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, baseline, _ := seedDeployment(t, db, principal)
			svc := deploy.New(eng, db)
			cmd := deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: baseline.ID, Strategy: deployment.StrategyRolling,
				Actor: principal, Lifetime: time.Hour,
			}
			authorize := func(config.Target) error { return nil }
			p, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
			mustDeploy(t, err)
			_, err = eng.PromoteAdmitted(ctx, p.ID, actor, "")
			mustDeploy(t, err)
			baselineChecksum := target.fingerprint

			cmd.ReleaseID = registerNextDeploymentRelease(t, db, principal, baseline).ID
			next, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			_, err = svc.ApplyStoredPlan(ctx, next.ID, actor, authorize)
			mustDeploy(t, err)

			const reason = "restore the reviewed baseline"
			wantWrites := 3
			if tc.failedFirst {
				newChecksum := target.fingerprint
				target.unhealthy = true
				if _, err := svc.RollbackDeployment(ctx, next.ID, actor, "first attempt"); !errors.Is(err, engine.ErrVerificationFailed) {
					t.Fatalf("first restore returned %v", err)
				}
				target.fingerprint, target.unhealthy = newChecksum, false
				wantWrites++
			}

			request, cancel := context.WithCancel(ctx)
			defer cancel()
			wantErr := engine.ErrVerificationFailed
			if tc.interrupt {
				target.afterApply = cancel
				wantErr = context.Canceled
			} else {
				target.unhealthy = true
			}
			if _, err := svc.RollbackDeployment(request, next.ID, actor, reason); !errors.Is(err, wantErr) {
				t.Fatalf("interrupted restore returned %v, want %v", err, wantErr)
			}
			if target.fingerprint != baselineChecksum || len(target.applied) != wantWrites {
				t.Fatalf("restore wrote %d times, fingerprint %s", len(target.applied), target.fingerprint)
			}
			mustDeploy(t, db.Close())

			db, restartedTarget, restartedEngine := deploymentEngineAt(t, path)
			restartedTarget.trackAppliedFingerprint = true
			restartedTarget.fingerprint = baselineChecksum
			restarted := deploy.New(restartedEngine, db)
			mustDeploy(t, restarted.RecoverStoredRollbacks(ctx))
			mustDeploy(t, restarted.RecoverStoredRollbacks(ctx))
			got, err := restartedEngine.Status(ctx, string(next.ID))
			mustDeploy(t, err)
			if got.Phase != tc.wantPhase || len(restartedTarget.applied) != 0 {
				t.Fatalf("recovered restore phase %s, writes %d", got.Phase, len(restartedTarget.applied))
			}
			id, err := identity.DeploymentIDForPlan(next.ID)
			mustDeploy(t, err)
			tail, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(id))
			mustDeploy(t, err)
			if tail.Type != tc.wantEvent || tail.Principal.ID != principal.ID || tail.Metadata["reason"] != reason {
				t.Fatalf("unexpected rollback event after restart: %+v", tail)
			}
		})
	}
}
