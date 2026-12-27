package grpcapi

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	"go.klarlabs.de/rollops/internal/domain/verification"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
)

type smokeCommandFunc func(context.Context, []string) (int, error)

func (f smokeCommandFunc) Run(ctx context.Context, args []string) (int, error) {
	return f(ctx, args)
}

func TestReviewedAutomaticCanaryRollback(t *testing.T) {
	const probeUnavailable = -1
	for _, tc := range []struct {
		name       string
		optIn      bool
		allowed    bool
		unknown    bool
		metric     string
		httpStatus int
		tcpRefused bool
		command    bool
		worker     bool
		wantPhase  rollout.Phase
	}{
		{name: "recover after definitive failure", optIn: true, allowed: true, wantPhase: rollout.PhaseRolledBack},
		{name: "execution worker handles definitive failure", optIn: true, allowed: true, worker: true, wantPhase: rollout.PhaseRolledBack},
		{name: "denied system caller", optIn: true, wantPhase: rollout.PhaseFailed},
		{name: "inconclusive health", optIn: true, allowed: true, unknown: true, wantPhase: rollout.PhasePaused},
		{name: "manual rollback only", allowed: true, wantPhase: rollout.PhaseFailed},
		{name: "failing metrics restore the reviewed baseline", metric: "0.9", optIn: true, allowed: true, wantPhase: rollout.PhaseRolledBack},
		{name: "unavailable metrics pause the canary", metric: "unavailable", optIn: true, allowed: true, wantPhase: rollout.PhasePaused},
		{name: "passing metrics allow verification", metric: "0.1", optIn: true, allowed: true, wantPhase: rollout.PhaseVerifying},
		{name: "failing metrics with manual rollback", metric: "0.9", allowed: true, wantPhase: rollout.PhaseFailed},
		{name: "failing HTTP probe restores the reviewed baseline", httpStatus: http.StatusServiceUnavailable, optIn: true, allowed: true, wantPhase: rollout.PhaseRolledBack},
		{name: "passing HTTP probe allows verification", httpStatus: http.StatusNoContent, optIn: true, allowed: true, wantPhase: rollout.PhaseVerifying},
		{name: "unavailable HTTP probe pauses the canary", httpStatus: probeUnavailable, optIn: true, allowed: true, wantPhase: rollout.PhasePaused},
		{name: "refused TCP probe restores the reviewed baseline", tcpRefused: true, optIn: true, allowed: true, wantPhase: rollout.PhaseRolledBack},
		{name: "unexpected smoke exit restores the reviewed baseline", command: true, optIn: true, allowed: true, wantPhase: rollout.PhaseRolledBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			var observations atomic.Int32
			options := []engine.Option{engine.WithClock(func() time.Time { return now })}
			if tc.command {
				t.Setenv(config.SmokeCommandsEnv, `{"readiness":["/usr/bin/true"]}`)
				options = append(options, engine.WithSmokeRunner(smokeCommandFunc(func(_ context.Context, _ []string) (int, error) {
					if observations.Add(1) == 3 { // baseline, 25% step, then the final step fails
						return 7, nil
					}
					return 0, nil
				})))
			}
			db, target, eng := deploymentEngine(t, options...)
			if tc.metric != "" {
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					// Sample 1 is the baseline's verification, 2 the 25% step, 3 the final
					// step: the declared checks run at every step (#399).
					if sample := observations.Add(1); sample != 3 {
						_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"0.1"]}}`)
						return
					}
					if tc.metric == "unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"`+tc.metric+`"]}}`)
				}))
				t.Cleanup(provider.Close)
				t.Setenv("ROLLOPS_PROMETHEUS_URL", provider.URL)
			}
			if tc.httpStatus != 0 {
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if sample := observations.Add(1); sample != 3 {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if tc.httpStatus == probeUnavailable {
						<-r.Context().Done()
						return
					}
					w.WriteHeader(tc.httpStatus)
				}))
				t.Cleanup(provider.Close)
				t.Setenv(config.HTTPProbeEnv, `{"readiness":"`+provider.URL+`"}`)
			}
			var tcpListener net.Listener
			if tc.tcpRefused {
				var err error
				tcpListener, err = net.Listen("tcp4", "127.0.0.1:0")
				mustDeploy(t, err)
				t.Cleanup(func() { _ = tcpListener.Close() })
				t.Setenv(config.TCPProbeEnv, `{"readiness":"`+tcpListener.Addr().String()+`"}`)
			}
			checkConfigured := tc.metric != "" || tc.httpStatus != 0 || tc.tcpRefused || tc.command
			target.trackAppliedFingerprint = true
			actor := rollout.Identity{Kind: "human", Name: "admin"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			env, rel, _ := seedDeployment(t, db, principal)
			env.Targets[0].CanarySteps = []deployment.CanaryStep{{Weight: 25, Pause: time.Minute}, {Weight: 100}}
			if checkConfigured {
				env.Targets[0].CanarySteps[1].Pause = time.Minute
			}
			if tc.metric != "" {
				env.Targets[0].Prometheus = &verification.PrometheusCheck{
					Metrics: []verification.PrometheusMetric{{Name: "signal", Query: "canary_failure_fixture"}}, Condition: "signal < 0.5",
				}
			}
			if tc.httpStatus != 0 {
				env.Targets[0].HTTPProbe = &verification.HTTPProbe{Endpoint: "readiness", ExpectStatus: http.StatusNoContent, Timeout: 500 * time.Millisecond}
			}
			if tc.tcpRefused {
				env.Targets[0].TCPProbe = &verification.TCPProbe{Endpoint: "readiness", Timeout: 500 * time.Millisecond}
			}
			if tc.command {
				env.Targets[0].CommandCheck = &verification.CommandCheck{Command: "readiness"}
			}
			_, err := db.Environments().Update(ctx, env)
			mustDeploy(t, err)
			next := registerNextDeploymentRelease(t, db, principal, rel)
			svc := deploy.New(eng, db)
			auth := func(config.Target) error { return nil }
			policy := security.DefaultRBACPolicy()
			api := newCatalogService(t, ctx, eng, db, policy)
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
				target.unhealthy = !checkConfigured && !tc.unknown && target.fingerprint != baselineChecksum
			}
			id, err := identity.ParsePlanID(proposal.GetId())
			mustDeploy(t, err)
			deploymentID, err := identity.DeploymentIDForPlan(id)
			mustDeploy(t, err)
			if tc.worker {
				_, err = api.ApplyPlan(catalog.WithCaller(ctx, actor), &pb.ApplyPlanRequest{PlanId: string(id), PlanHash: proposal.GetHash()})
				mustDeploy(t, err)
				api.Wait()
			} else {
				_, err = svc.ApplyStoredPlan(ctx, id, actor, auth)
				if checkConfigured {
					mustDeploy(t, err)
					now = now.Add(time.Minute)
					mustDeploy(t, eng.RecoverStoredDeployments(ctx))
					if !tc.tcpRefused && observations.Load() != 2 {
						t.Fatalf("the 25%% step's checks did not run once at the end of its bake: %d observations", observations.Load())
					}
					if tc.tcpRefused {
						mustDeploy(t, tcpListener.Close())
					}
					now = now.Add(time.Minute)
					_ = eng.RecoverStoredDeployments(ctx) // an explicit failed sample records a durable failed phase
					if !tc.tcpRefused && observations.Load() != 3 {
						t.Errorf("the final bake did not obtain a verification verdict, observations = %d", observations.Load())
					}
					var expectedCause string
					switch {
					case tc.metric == "0.9":
						expectedCause = event.FailureCauseCanaryAnalysis
					case tc.httpStatus == http.StatusServiceUnavailable:
						expectedCause = event.FailureCauseCanaryHTTP
					case tc.tcpRefused:
						expectedCause = event.FailureCauseCanaryTCP
					case tc.command:
						expectedCause = event.FailureCauseCanaryCommand
					}
					if expectedCause != "" {
						failure, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
						mustDeploy(t, err)
						if failure.Type != event.DeploymentFailed || failure.Metadata[event.FailureCauseKey] != expectedCause {
							t.Errorf("unexpected failure evidence: %+v", failure)
						}
					}
					if tc.tcpRefused {
						restored, err := net.Listen("tcp4", tcpListener.Addr().String())
						mustDeploy(t, err)
						t.Cleanup(func() { _ = restored.Close() })
					}
				} else if (err != nil) == tc.unknown {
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
			if tc.metric == "unavailable" || tc.httpStatus == probeUnavailable {
				paused, err := db.Events().LatestForAggregate(ctx, event.AggregateDeployment, string(deploymentID))
				mustDeploy(t, err)
				pauseReason := "canary metrics are inconclusive"
				if tc.httpStatus == probeUnavailable {
					pauseReason = "canary HTTP probe is inconclusive"
				}
				if paused.Type != event.DeploymentPaused || paused.Metadata["reason"] != pauseReason {
					t.Fatalf("unexpected pause evidence: %+v", paused)
				}
				_, err = eng.ResumeAdmitted(ctx, id, actor, "provider restored")
				mustDeploy(t, err)
				mustDeploy(t, eng.RecoverStoredDeployments(ctx))
				if observations.Load() != 3 {
					t.Fatal("resuming skipped the renewed bake")
				}
				now = now.Add(time.Minute)
				mustDeploy(t, eng.RecoverStoredDeployments(ctx))
				r, err := eng.Status(ctx, string(id))
				mustDeploy(t, err)
				if r.Phase != rollout.PhaseVerifying || observations.Load() != 4 || len(target.applied) != wantWrites {
					t.Fatalf("resume = %s, observations %d, writes %d", r.Phase, observations.Load(), len(target.applied))
				}
			}
		})
	}
}
