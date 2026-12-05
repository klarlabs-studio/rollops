package grpcapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

func TestReviewedAutomaticCanaryRollback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		optIn     bool
		allowed   bool
		unknown   bool
		worker    bool
		wantPhase rollout.Phase
	}{
		{name: "recover after definitive failure", optIn: true, allowed: true, wantPhase: rollout.PhaseRolledBack},
		{name: "execution worker handles definitive failure", optIn: true, allowed: true, worker: true, wantPhase: rollout.PhaseRolledBack},
		{name: "denied system caller", optIn: true, wantPhase: rollout.PhaseFailed},
		{name: "inconclusive health", optIn: true, allowed: true, unknown: true, wantPhase: rollout.PhasePaused},
		{name: "manual rollback only", allowed: true, wantPhase: rollout.PhaseFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, target, eng := deploymentEngine(t)
			target.trackAppliedFingerprint = true
			actor := rollout.Identity{Kind: "human", Name: "admin"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, rel, _ := seedDeployment(t, db, principal)
			env.Targets[0].CanarySteps = []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100}}
			_, err := db.Environments().Update(ctx, env)
			mustDeploy(t, err)
			next := registerNextDeploymentRelease(t, db, principal, rel)
			svc := deploy.New(eng, db)
			auth := func(config.Target) error { return nil }
			policy := security.DefaultRBACPolicy()
			api := catalog.New(ctx, eng, db, policy)
			handler := api.HTTP(http.NotFoundHandler(), func(*http.Request) (rollout.Identity, bool) { return actor, true })
			planBody := `{"environmentId":"` + string(env.ID) + `","releaseId":"` + string(next.ID) +
				`","strategy":"STRATEGY_CANARY","automaticRollback":true}`
			create := func(body string) *httptest.ResponseRecorder {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/environments/"+string(env.ID)+"/deployments:plan", strings.NewReader(body)))
				return response
			}
			if response := create(planBody); response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("plan without reviewed baseline returned %d %s", response.Code, response.Body)
			}
			baseline, err := svc.PlanDeployment(ctx, deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: rel.ID,
				Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour}, nil)
			mustDeploy(t, err)
			_, err = svc.ApplyStoredPlan(ctx, baseline.ID, actor, auth)
			mustDeploy(t, err)
			_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
			mustDeploy(t, err)
			baselineChecksum := target.fingerprint
			if !tc.optIn {
				planBody = strings.ReplaceAll(planBody, "true", "false")
			}
			response := create(planBody)
			if response.Code != http.StatusOK {
				t.Fatalf("plan returned %d %s", response.Code, response.Body)
			}
			var proposal pb.Plan
			mustDeploy(t, protojson.Unmarshal(response.Body.Bytes(), &proposal))
			if proposal.GetRollback().GetAutomatic() != tc.optIn || proposal.GetRollback().GetToRelease() != string(rel.ID) {
				t.Fatalf("invalid reviewed rollback %v", proposal.GetRollback())
			}
			if tc.allowed {
				policy.DefineRole(security.Role{Name: "canary-undo", Grants: []security.Grant{{
					Perm: security.PermRollback, Scope: security.Scope{TargetRef: "checkout/dev/app"},
				}}})
				policy.Bind("system:canary-rollback", "canary-undo")
			}
			target.afterApply = func() {
				target.healthUnknown = tc.unknown && target.fingerprint != baselineChecksum
				target.unhealthy = !tc.unknown && target.fingerprint != baselineChecksum
			}
			id, err := identity.ParsePlanID(proposal.GetId())
			mustDeploy(t, err)
			if tc.worker {
				_, err = api.ApplyPlan(catalog.WithCaller(ctx, actor), &pb.ApplyPlanRequest{PlanId: string(id), PlanHash: proposal.GetHash()})
				mustDeploy(t, err)
				api.Wait()
			} else {
				_, err = svc.ApplyStoredPlan(ctx, id, actor, auth)
				if (err != nil) == tc.unknown {
					t.Fatalf("unexpected canary apply error %v", err)
				}
				api.RecoverAutomaticRollbacks(ctx)
				api.RecoverAutomaticRollbacks(ctx)
			}
			r, err := eng.Status(ctx, string(id))
			mustDeploy(t, err)
			if r.Phase != tc.wantPhase {
				t.Fatalf("phase = %s, want %s", r.Phase, tc.wantPhase)
			}
			wantWrites := 2
			if tc.wantPhase == rollout.PhaseRolledBack {
				wantWrites = 3
				deploymentID, err := identity.DeploymentIDForPlan(id)
				mustDeploy(t, err)
				tail, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
				mustDeploy(t, err)
				if target.fingerprint != baselineChecksum || tail.Type != event.RollbackCompleted ||
					tail.Principal.ID != "canary-rollback" || tail.Principal.Type != identity.PrincipalSystem {
					t.Fatalf("unexpected verified restore %s %+v", target.fingerprint, tail)
				}
			}
			if len(target.applied) != wantWrites {
				t.Fatalf("writes = %d, want %d", len(target.applied), wantWrites)
			}
		})
	}
}
