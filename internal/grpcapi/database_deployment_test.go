package grpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
)

type databaseRunnerFunc func(context.Context, []string) error

func (run databaseRunnerFunc) Run(ctx context.Context, args []string) error { return run(ctx, args) }

func TestStoredDeploymentReviewsAndRunsNamedDatabaseHooks(t *testing.T) {
	for _, when := range []release.DatabaseTiming{release.DatabasePreDeploy, release.DatabasePostPromote} {
		t.Run(string(when), func(t *testing.T) {
			const registered = `{"expand":{"checkout/dev/app":["/usr/bin/migrate","private-up"]},"contract":{"checkout/dev/app":["/usr/bin/migrate","private-down"]}}`
			t.Setenv(config.DatabaseCommandsEnv, registered)
			var target *recordingDeploymentTarget
			var calls []string
			var failForward bool
			runner := databaseRunnerFunc(func(_ context.Context, args []string) error {
				calls = append(calls, args[1])
				wantWrites := 2
				if when == release.DatabasePreDeploy && args[1] == "private-up" {
					wantWrites = 1
				}
				if len(target.applied) != wantWrites {
					t.Fatalf("%s ran after %d target writes, want %d", args[1], len(target.applied), wantWrites)
				}
				if failForward && args[1] == "private-up" {
					return errors.New("private output")
				}
				return nil
			})
			db, observed, eng := deploymentEngine(t, engine.WithDatabaseRollbackRunner(runner))
			target = observed
			target.trackAppliedFingerprint = true
			ctx := t.Context()
			actor := rollout.Identity{Kind: "human", Name: "release-operator"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, initial, _ := seedDeployment(t, db, principal)
			svc := deploy.New(eng, db)
			authorize := func(config.Target) error { return nil }
			cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: initial.ID, Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour}
			baseline, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			_, err = svc.ApplyStoredPlan(ctx, baseline.ID, actor, authorize)
			mustDeploy(t, err)
			_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
			mustDeploy(t, err)

			next := registerNextDeploymentRelease(t, db, principal, initial)
			next.Database = release.DatabaseHooks{Forward: release.DatabaseCommand{Command: "expand"}, Reverse: release.DatabaseCommand{Command: "contract"}, When: when}
			next.ID = ""
			next.Version = "1.1.1"
			next, err = release.New(identity.NewGenerator(), identity.NewSystemClock(), principal, next)
			mustDeploy(t, err)
			mustDeploy(t, db.Releases().Create(ctx, next))
			cmd.ReleaseID = next.ID
			cmd.AutomaticRollback = true
			p, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			wire, err := json.Marshal(p)
			mustDeploy(t, err)
			if len(calls) != 0 || !strings.Contains(string(wire), "database.forward.digest") || strings.Contains(string(wire), "private-") {
				t.Fatal("plan executed a command, omitted the review, or surfaced command arguments")
			}
			t.Setenv(config.DatabaseCommandsEnv, strings.Replace(registered, "private-up", "changed", 1))
			if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize); !errors.Is(err, plan.ErrPlanStale) || len(calls) != 0 || len(target.applied) != 1 {
				t.Fatalf("stale plan applied: %v", err)
			}
			t.Setenv(config.DatabaseCommandsEnv, registered)
			_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
			mustDeploy(t, err)
			if when == release.DatabasePostPromote {
				if len(calls) != 0 {
					t.Fatal("post-promotion command ran during apply")
				}
				failForward = true
				r, err := eng.PromoteAdmitted(ctx, p.ID, actor, "")
				if err == nil || strings.Contains(err.Error(), "private") || r.Phase != rollout.PhaseVerifying {
					t.Fatalf("unconfirmed command reported promotion or leaked output: phase=%s err=%v", r.Phase, err)
				}
				target.unhealthy = true
				system := rollout.Identity{Kind: "system", Name: "rolling-rollback"}
				err = svc.AutoRollbackDeployment(ctx, p.ID, system, authorize)
				held, lookupErr := db.LoadRollout(ctx, string(p.ID))
				mustDeploy(t, lookupErr)
				if err != nil || held.Phase != rollout.PhaseVerifying || len(calls) != 1 || len(target.applied) != 2 {
					t.Fatalf("automatic verification interfered with a promotion in progress: phase=%s calls=%d err=%v", held.Phase, len(calls), err)
				}
				target.unhealthy = false
				failForward = false
			}
			r, err := eng.PromoteAdmitted(ctx, p.ID, actor, "")
			mustDeploy(t, err)
			if r.Phase != rollout.PhasePromoted || len(calls) == 0 || calls[len(calls)-1] != "private-up" {
				t.Fatalf("migration did not confirm promotion: phase=%s calls=%d", r.Phase, len(calls))
			}
			r, err = svc.RollbackDeployment(ctx, p.ID, actor, "restore reviewed release and database")
			mustDeploy(t, err)
			if r.Phase != rollout.PhaseRolledBack || len(target.applied) != 3 || calls[len(calls)-1] != "private-down" {
				t.Fatalf("rollback did not restore the workload and schema: phase=%s calls=%d", r.Phase, len(calls))
			}
		})
	}
}
