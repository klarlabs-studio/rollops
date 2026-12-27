package grpcapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/ui"
)

func TestReviewedScheduleQueuesWithoutWritingTarget(t *testing.T) {
	ctx := t.Context()
	db, target, eng := deploymentEngine(t)
	actor := rollout.Identity{Kind: "human", Name: "admin"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, rel, _ := seedDeployment(t, db, principal)
	policy := security.DefaultRBACPolicy()
	api := newCatalogService(t, ctx, eng, db, policy)
	t.Cleanup(api.Wait)
	handler := api.HTTP(http.NotFoundHandler(), func(*http.Request) (rollout.Identity, bool) { return actor, true })
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
		return response
	}

	at := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
	response := call(http.MethodPost, "/v1/environments/"+string(env.ID)+"/deployments:plan",
		`{"releaseId":"`+string(rel.ID)+`","strategy":"STRATEGY_ROLLING","scheduledFor":"`+at.Format(time.RFC3339)+`"}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), at.Format(time.RFC3339)) {
		t.Fatalf("plan did not expose a reviewed time: %d %s", response.Code, response.Body)
	}
	var reviewed pb.Plan
	mustDeploy(t, protojson.Unmarshal(response.Body.Bytes(), &reviewed))
	if !reviewed.GetExpiresAt().AsTime().After(at) {
		t.Fatal("the reviewed plan expires before its scheduled start")
	}
	path := "/v1/deployment-plans/" + reviewed.GetId() + ":apply"
	bad := call(http.MethodPost, path, `{"planHash":"sha256:`+strings.Repeat("a", 64)+`"}`)
	if bad.Code != http.StatusConflict {
		t.Fatalf("apply accepted a different hash: %d %s", bad.Code, bad.Body)
	}
	body := `{"planHash":"` + reviewed.GetHash() + `","idempotencyKey":"test-schedule"}`
	var firstID string
	for range 2 {
		response = call(http.MethodPost, path, body)
		if response.Code != http.StatusAccepted {
			t.Fatalf("schedule returned %d %s", response.Code, response.Body)
		}
		var d pb.Deployment
		mustDeploy(t, protojson.Unmarshal(response.Body.Bytes(), &d))
		if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED || d.GetTrigger().GetType() != pb.TriggerType_TRIGGER_TYPE_SCHEDULE || d.GetStartedAt() != nil {
			t.Fatalf("unexpected scheduled deployment %v", &d)
		}
		if firstID != "" && d.GetId() != firstID {
			t.Fatal("retry created a second scheduled deployment")
		}
		firstID = d.GetId()
	}
	const targetRef = "checkout/dev/app"
	reader := rollout.Identity{Kind: "human", Name: "schedule-reader"}
	policy.DefineRole(security.Role{Name: "schedule-read", Grants: []security.Grant{{
		Perm: security.PermStatus, Scope: security.Scope{TargetRef: targetRef},
	}}})
	policy.Bind("human:"+reader.Name, "schedule-read")
	console := ui.New(eng, ui.WithCatalog(api), ui.WithPolicy(policy)).Handler()
	consoleCall := func(as rollout.Identity, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		console.ServeHTTP(w, httptest.NewRequestWithContext(ui.WithIdentity(ctx, as), method, path, strings.NewReader(body)))
		return w
	}
	dashboard := consoleCall(reader, http.MethodGet, "/ui/api/dashboard", "")
	if dashboard.Code != http.StatusOK || !strings.Contains(dashboard.Body.String(), firstID) ||
		!strings.Contains(dashboard.Body.String(), at.Format(time.RFC3339)) || strings.Contains(dashboard.Body.String(), `"canCancel":true`) {
		t.Fatalf("read-only console schedule missing or actionable: %d %s", dashboard.Code, dashboard.Body)
	}
	dashboard = consoleCall(rollout.Identity{Kind: "human", Name: "outsider"}, http.MethodGet, "/ui/api/dashboard", "")
	if dashboard.Code != http.StatusOK || strings.Contains(dashboard.Body.String(), firstID) || strings.Contains(dashboard.Body.String(), targetRef) {
		t.Fatalf("console leaked queued data to unrelated actor: %d %s", dashboard.Code, dashboard.Body)
	}
	response = call(http.MethodGet, "/v1/deployments/"+firstID, "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "DEPLOYMENT_STATUS_QUEUED") {
		t.Fatalf("queued status is invisible: %d %s", response.Code, response.Body)
	}
	id, err := identity.ParsePlanID(reviewed.GetId())
	mustDeploy(t, err)
	stored, err := db.Plans().Get(ctx, id)
	mustDeploy(t, err)
	stored.ScheduledFor = stored.ScheduledFor.Add(time.Second)
	if err := stored.VerifyHash(); !errors.Is(err, plan.ErrPlanTampered) {
		t.Fatalf("the reviewed start time was not hashed: %v", err)
	}
	who := catalog.WithCaller(ctx, actor)
	withdrawal, err := api.CreatePlan(who, &pb.CreatePlanRequest{
		EnvironmentId: string(env.ID), ReleaseId: string(rel.ID), Strategy: pb.Strategy_STRATEGY_ROLLING,
		ScheduledFor: timestamppb.New(at),
	})
	mustDeploy(t, err)
	withdrawn, err := api.ApplyPlan(who, &pb.ApplyPlanRequest{PlanId: withdrawal.GetId(), PlanHash: withdrawal.GetHash()})
	mustDeploy(t, err)
	historyRequest := &pb.ListDeploymentsRequest{EnvironmentId: string(env.ID), Page: &pb.PageRequest{PageSize: 1}}
	newest, err := api.ListDeployments(who, historyRequest)
	mustDeploy(t, err)
	if len(newest.GetDeployments()) != 1 || newest.GetDeployments()[0].GetId() != withdrawn.GetId() || newest.GetNextPageToken() == "" {
		t.Fatalf("expected the newest queued deployment first: %v", newest)
	}
	historyRequest.Page.PageToken = newest.GetNextPageToken()
	older, err := api.ListDeployments(who, historyRequest)
	mustDeploy(t, err)
	if len(older.GetDeployments()) != 1 || older.GetDeployments()[0].GetId() != firstID || older.GetNextPageToken() != "" {
		t.Fatalf("expected the older queued deployment next: %v", older)
	}
	cancellation := `{"id":"` + withdrawn.GetId() + `","reason":"release held"}`
	if denied := consoleCall(reader, http.MethodPost, "/ui/api/cancel", cancellation); denied.Code != http.StatusForbidden {
		t.Fatalf("read-only console actor cancelled a schedule: %d %s", denied.Code, denied.Body)
	}
	if allowed := consoleCall(actor, http.MethodPost, "/ui/api/cancel", cancellation); allowed.Code != http.StatusOK {
		t.Fatalf("console did not cancel the exact schedule: %d %s", allowed.Code, allowed.Body)
	}
	dashboard = consoleCall(actor, http.MethodGet, "/ui/api/dashboard", "")
	if dashboard.Code != http.StatusOK || strings.Contains(dashboard.Body.String(), withdrawn.GetId()) ||
		!strings.Contains(dashboard.Body.String(), firstID) || !strings.Contains(dashboard.Body.String(), `"canCancel":true`) {
		t.Fatalf("console did not remove the cancelled schedule: %d %s", dashboard.Code, dashboard.Body)
	}
	for range 2 {
		cancelled, err := api.CancelDeployment(who, &pb.CancelDeploymentRequest{DeploymentId: withdrawn.GetId(), Reason: "release held", IdempotencyKey: "cancel-schedule"})
		mustDeploy(t, err)
		if cancelled.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_CANCELLED || cancelled.GetStartedAt() != nil {
			t.Fatalf("unexpected cancellation %v", cancelled)
		}
	}
	mustDeploy(t, api.FireDueSchedules(ctx, reviewed.GetExpiresAt().AsTime()))
	response = call(http.MethodGet, "/v1/deployments/"+firstID, "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "DEPLOYMENT_STATUS_FAILED") {
		t.Fatalf("expired status is invisible: %d %s", response.Code, response.Body)
	}
	response = call(http.MethodGet, "/v1/deployments/"+firstID+"/events", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "deployment.queued") || !strings.Contains(response.Body.String(), "deployment.failed") {
		t.Fatalf("schedule timeline is incomplete: %d %s", response.Code, response.Body)
	}
	cancelled, err := api.GetDeployment(who, &pb.GetDeploymentRequest{Id: withdrawn.GetId()})
	mustDeploy(t, err)
	if cancelled.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_CANCELLED {
		t.Fatalf("scheduling tick changed cancelled deployment: %v", cancelled)
	}
	if len(target.applied) != 0 {
		t.Fatalf("scheduling wrote to the target %d times", len(target.applied))
	}
}

func TestReviewedScheduleRestartsAndRechecksAuthorization(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rollops.db")
	db, initialTarget, eng := deploymentEngineAt(t, path)
	actor := rollout.Identity{Kind: "ci", Name: "pipeline"}
	original := identity.Principal{ID: actor.Name, Type: identity.PrincipalService}
	env, rel, _ := seedDeployment(t, db, original)
	const role = "scheduled-deployer"
	policy := security.DefaultRBACPolicy()
	grants := []security.Grant{
		{Perm: security.PermPlan}, {Perm: security.PermApply}, {Perm: security.PermSchedule}, {Perm: security.PermStatus},
	}
	policy.DefineRole(security.Role{Name: role, Grants: grants})
	policy.Bind("ci:pipeline", role)
	api := newCatalogService(t, ctx, eng, db, policy)
	at := time.Now().Add(2 * time.Second)
	reviewed, err := api.CreatePlan(catalog.WithCaller(ctx, actor), &pb.CreatePlanRequest{
		EnvironmentId: string(env.ID), ReleaseId: string(rel.ID), Strategy: pb.Strategy_STRATEGY_ROLLING,
		ScheduledFor: timestamppb.New(at),
	})
	mustDeploy(t, err)
	req := &pb.ApplyPlanRequest{PlanId: reviewed.GetId(), PlanHash: reviewed.GetHash()}
	policy.DefineRole(security.Role{Name: role, Grants: grants[:2]})
	var forbidden security.ErrForbidden
	if _, err := api.ApplyPlan(catalog.WithCaller(ctx, actor), req); !errors.As(err, &forbidden) {
		t.Fatalf("queue accepted an actor without schedule permission: %v", err)
	}
	policy.DefineRole(security.Role{Name: role, Grants: grants})
	queued, err := api.ApplyPlan(catalog.WithCaller(ctx, actor), req)
	mustDeploy(t, err)
	api.Wait()
	if len(initialTarget.applied) != 0 || queued.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED {
		t.Fatalf("schedule did not remain queued: %v", queued)
	}
	mustDeploy(t, db.Close())

	freeze := security.NewFreeze()
	db, target, eng := deploymentEngineAt(t, path, engine.WithGuardrails(&security.Guardrails{Freeze: freeze}))
	api = newCatalogService(t, ctx, eng, db, policy)
	t.Cleanup(api.Wait)
	policy.DefineRole(security.Role{Name: role, Grants: grants[:2]})
	timer := time.NewTimer(time.Until(at) + 10*time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := api.FireDueSchedules(ctx, time.Now()); !errors.As(err, &forbidden) {
		t.Fatalf("fire missed revoked permission: %v", err)
	}
	policy.DefineRole(security.Role{Name: role, Grants: grants})
	freeze.Engage(rollout.Identity{Kind: "human", Name: "admin"}, "test freeze")
	if err := api.FireDueSchedules(ctx, time.Now()); !errors.Is(err, security.ErrFrozen) {
		t.Fatalf("fire missed freeze: %v", err)
	}
	freeze.Lift(rollout.Identity{Kind: "human", Name: "admin"})
	mustDeploy(t, api.FireDueSchedules(ctx, time.Now()))
	mustDeploy(t, api.FireDueSchedules(ctx, time.Now()))
	api.Wait()

	d, err := api.GetDeployment(catalog.WithCaller(ctx, actor), &pb.GetDeploymentRequest{Id: queued.GetId()})
	mustDeploy(t, err)
	if !d.GetCreatedAt().AsTime().Equal(queued.GetCreatedAt().AsTime()) ||
		!d.GetStartedAt().AsTime().After(queued.GetCreatedAt().AsTime()) {
		t.Fatalf("admission changed the queue time: before %v, after %v", queued, d)
	}
	if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_VERIFYING || d.GetTrigger().GetType() != pb.TriggerType_TRIGGER_TYPE_SCHEDULE || len(target.applied) != 1 {
		t.Fatalf("scheduled deployment did not use ordinary admission: %v, %d writes", d, len(target.applied))
	}
	history, err := api.ListDeployments(catalog.WithCaller(ctx, actor), &pb.ListDeploymentsRequest{EnvironmentId: string(env.ID)})
	mustDeploy(t, err)
	listed := history.GetDeployments()
	if len(listed) != 1 || listed[0].GetId() != d.GetId() ||
		!listed[0].GetCreatedAt().AsTime().Equal(d.GetCreatedAt().AsTime()) ||
		!listed[0].GetStartedAt().AsTime().Equal(d.GetStartedAt().AsTime()) {
		t.Fatalf("admitted schedule did not appear once with consistent timestamps: %v", history)
	}
	trail, err := api.ListDeploymentEvents(catalog.WithCaller(ctx, actor), &pb.ListDeploymentEventsRequest{DeploymentId: d.GetId()})
	mustDeploy(t, err)
	started := 0
	for _, e := range trail.GetEvents() {
		if e.GetType() == string(event.DeploymentStarted) {
			started++
			if e.GetPrincipal().GetId() != original.ID || e.GetPrincipal().GetType() != pb.PrincipalType_PRINCIPAL_TYPE_SERVICE {
				t.Fatalf("wrong scheduled actor %v", e.GetPrincipal())
			}
		}
	}
	if started != 1 {
		t.Fatalf("scheduled deployment started %d times", started)
	}
}
