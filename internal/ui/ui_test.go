package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type fakeBackend struct {
	rollouts     []rollout.Rollout
	drift        []engine.DriftItem
	diff         string
	resources    []targetv1.Resource
	frozen       bool
	freezeReason string
}

func (f *fakeBackend) List(context.Context, int) ([]rollout.Rollout, error) { return f.rollouts, nil }
func (f *fakeBackend) DriftReport(context.Context) ([]engine.DriftItem, error) {
	return f.drift, nil
}
func (f *fakeBackend) Diff(context.Context, string) (string, error) { return f.diff, nil }
func (f *fakeBackend) Resources(context.Context, string) ([]targetv1.Resource, error) {
	return f.resources, nil
}
func (f *fakeBackend) FreezeStatus(context.Context) (bool, string, error) {
	return f.frozen, f.freezeReason, nil
}

// privileged has every mutating permission; viewer has none. testPolicy binds
// both so RBAC enforcement can be exercised end-to-end.
var (
	privileged = rollout.Identity{Kind: "human", Name: "felix"}
	viewer     = rollout.Identity{Kind: "human", Name: "nobody"}
)

func testPolicy() *security.Policy {
	p := security.NewPolicy()
	p.DefineRole(security.Role{Name: "op", Grants: []security.Grant{
		{Perm: security.PermApprove}, {Perm: security.PermPromote}, {Perm: security.PermRollback},
		{Perm: security.PermFreeze}, {Perm: security.PermApply}, {Perm: security.PermStatus},
	}})
	p.DefineRole(security.Role{Name: "viewer", Grants: []security.Grant{{Perm: security.PermStatus}}})
	p.Bind("human:felix", "op")
	p.Bind("human:nobody", "viewer")
	return p
}

func srv(be Backend, opts ...Option) http.Handler {
	return New(be, opts...).Handler()
}

// do issues a request with no authenticated identity in context.
func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	return doAsCtx(h, method, path, body, context.Background())
}

// doAs issues a request as the given authenticated identity.
func doAs(h http.Handler, id rollout.Identity, path, body string) *httptest.ResponseRecorder {
	return doAsCtx(h, "POST", path, body, WithIdentity(context.Background(), id))
}

func doAsCtx(h http.Handler, method, path, body string, ctx context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestSPA_ServesIndexAndAssets(t *testing.T) {
	h := srv(&fakeBackend{})
	if rr := do(h, "GET", "/ui", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), `id="app"`) {
		t.Fatalf("index = %d, body lacks app root", rr.Code)
	}
	if rr := do(h, "GET", "/ui", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), ".filter") {
		t.Fatalf("index = %d, body lacks dashboard filter styling", rr.Code)
	}
	if rr := do(h, "GET", "/ui", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), `rel="icon"`) {
		t.Fatalf("index = %d, body lacks embedded favicon", rr.Code)
	}
	// app.js is the esbuild bundle (Vue + Zod + app). Identifiers are minified,
	// so assert on a stable template literal that survives minification.
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Filter targets") {
		t.Errorf("app.js bundle not served (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Attention") {
		t.Errorf("app.js bundle lacks attention queue (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Operational risk") {
		t.Errorf("app.js bundle lacks Argo-like application list (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Desired from Git") {
		t.Errorf("app.js bundle lacks desired/live/runtime detail split (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Execute approved retirement") {
		t.Errorf("app.js bundle lacks retirement controls (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Execute approved relinquishment") ||
		!strings.Contains(rr.Body.String(), "nothing on the target was changed") {
		t.Errorf("app.js bundle lacks relinquishment controls (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Timeline") {
		t.Errorf("app.js bundle lacks rollout timeline (%d)", rr.Code)
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || strings.Contains(rr.Body.String(), "decisionkit") {
		t.Error("app.js must not label the blast-radius score as decisionkit")
	}
	if rr := do(h, "GET", "/ui/app.js", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "blast-radius") {
		t.Error("app.js bundle lacks blast-radius risk label")
	}
	bundle := do(h, "GET", "/ui/app.js", "").Body.String()
	for _, want := range []string{"Pause canary", "Resume deployment", "Cancel deployment"} {
		if !strings.Contains(bundle, want) {
			t.Errorf("app.js bundle lacks in-flight deployment control %q", want)
		}
	}
}

func TestSPA_SecurityHeaders(t *testing.T) {
	rr := do(srv(&fakeBackend{}), "GET", "/ui", "")
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP = %q", csp)
	}
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff: %q", rr.Header().Get("X-Content-Type-Options"))
	}
}

func TestAPI_Dashboard(t *testing.T) {
	be := &fakeBackend{
		rollouts: []rollout.Rollout{{ID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhasePromoted, Strategy: rollout.StrategyCanary, Initiator: rollout.Identity{Kind: "ci", Name: "rec"}}},
		drift:    []engine.DriftItem{{RolloutID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhasePromoted, Desired: "abc", Observed: "abc", Drifted: false}},
	}
	rr := doAsCtx(srv(be, WithPolicy(testPolicy())), "GET", "/ui/api/dashboard", "",
		WithIdentity(t.Context(), viewer))
	var d dashboardJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d.Counts["promoted"] != 1 || len(d.Rollouts) != 1 || d.Rollouts[0].By != "ci/rec" {
		t.Errorf("dashboard = %+v", d)
	}
	if len(d.Drift) != 1 || d.Drift[0].Target != "a/prod/api" {
		t.Errorf("drift = %+v", d.Drift)
	}
}

func TestAPI_DashboardCarriesRiskActorAndTime(t *testing.T) {
	at := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	be := &fakeBackend{
		rollouts: []rollout.Rollout{{
			ID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhaseAwaitingApproval,
			Strategy: rollout.StrategyBlueGreen, RiskScore: 0.81,
			Initiator: rollout.Identity{Kind: "agent", Name: "release-bot"}, UpdatedAt: at,
		}},
	}
	rr := doAsCtx(srv(be, WithPolicy(testPolicy())), "GET", "/ui/api/dashboard", "",
		WithIdentity(t.Context(), viewer))
	var d dashboardJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r := d.Rollouts[0]
	if r.Risk != 0.81 || r.ByKind != "agent" || r.At != "2026-06-10T12:00:00Z" {
		t.Errorf("rollout = %+v", r)
	}
}

// A paused canary says on the dashboard why it holds and until when, the
// same line the deployment status shows (ADR-0011 item 2).
func TestAPI_DashboardShowsTheCanaryHold(t *testing.T) {
	since := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	snap := []byte(`{"plan":{"Strategy":"canary","Steps":[{"Weight":50},{"Weight":100}],"InconclusiveTimeout":1800000000000},"unclear_since":"2026-06-10T12:00:00Z"}`)
	be := &fakeBackend{rollouts: []rollout.Rollout{{
		ID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhasePaused, Strategy: rollout.StrategyCanary,
		StepperSnap: snap, UpdatedAt: since,
	}}}
	rr := doAsCtx(srv(be, WithPolicy(testPolicy())), "GET", "/ui/api/dashboard", "", WithIdentity(t.Context(), viewer))
	var d dashboardJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := d.Rollouts[0].Hold, "checks inconclusive; fails at 2026-06-10T12:30:00Z unless they clear or it is resumed"; got != want {
		t.Fatalf("hold = %q, want %q", got, want)
	}
}

func TestAPI_TargetDetail(t *testing.T) {
	const ref = "a/prod/api"
	policy := testPolicy()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	original := rollout.Rollout{ID: "ro-1", TargetRef: ref, Phase: rollout.PhasePromoted,
		Strategy: rollout.StrategyCanary, Initiator: rollout.Identity{Kind: "human", Name: "original-actor"},
		Note: "private history details", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := db.SaveRollout(t.Context(), original); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(db, target.Builtin())
	service := catalog.New(t.Context(), eng, db, policy)
	t.Cleanup(service.Wait)
	be := &fakeBackend{
		rollouts: []rollout.Rollout{{ID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhasePromoted, Strategy: rollout.StrategyCanary}},
		drift:    []engine.DriftItem{{RolloutID: "ro-1", TargetRef: "a/prod/api", Drifted: true}},
		diff:     "- old\n+ new",
		resources: []targetv1.Resource{
			{Kind: "Deployment", Name: "api", Namespace: "prod", Status: "ready 2/2"},
			{Kind: "Pod", Name: "api-x", Namespace: "prod", Status: "Running", Parent: "api"},
		},
	}
	h := srv(be, WithPolicy(policy), WithCatalog(service))
	path := "/ui/api/target?ref=" + ref
	for _, tc := range []struct {
		name  string
		actor rollout.Identity
		want  int
	}{
		{"anonymous", rollout.Identity{}, http.StatusUnauthorized},
		{"unscoped", rollout.Identity{Kind: "human", Name: "unscoped"}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := doAsCtx(h, "GET", path, "", WithIdentity(t.Context(), tc.actor))
			if rr.Code != tc.want || strings.Contains(rr.Body.String(), original.Note) {
				t.Fatalf("target detail = %d %s", rr.Code, rr.Body)
			}
		})
	}
	rr := doAsCtx(h, "GET", path, "", WithIdentity(t.Context(), viewer))
	if rr.Code != 200 {
		t.Fatalf("target = %d", rr.Code)
	}
	var tj targetJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &tj); err != nil {
		t.Fatal(err)
	}
	if tj.Rollout.Phase != "promoted" || tj.Diff != "- old\n+ new" {
		t.Errorf("detail = %+v", tj)
	}
	if !tj.Drifted {
		t.Errorf("sync status should reflect drift report, got drifted=%v", tj.Drifted)
	}
	if len(tj.Resources) != 2 || tj.Resources[1].Parent != "api" {
		t.Errorf("resource tree = %+v", tj.Resources)
	}
	if len(tj.History) != 1 || tj.History[0].By != "human/original-actor" ||
		strings.Contains(rr.Body.String(), original.Note) {
		t.Errorf("history = %+v", tj.History)
	}
}

func TestAPI_TargetNotFound(t *testing.T) {
	h := srv(&fakeBackend{}, WithPolicy(testPolicy()))
	if rr := doAsCtx(h, "GET", "/ui/api/target?ref=missing", "", WithIdentity(t.Context(), viewer)); rr.Code != http.StatusNotFound {
		t.Errorf("missing target = %d, want 404", rr.Code)
	}
}

func actionsBackend() *fakeBackend {
	return &fakeBackend{rollouts: []rollout.Rollout{
		{ID: "ro-7", TargetRef: "a/prod/api"},
		{ID: "ro-8", TargetRef: "a/prod/api"},
		{ID: "ro-9", TargetRef: "a/prod/api"},
		{ID: "ro-10", TargetRef: "a/prod/api"},
		{ID: "ro-11", TargetRef: "a/prod/api"},
		{ID: "ro-12", TargetRef: "a/prod/api"},
	}}
}

func TestAPI_SyncRequiresApplyPermission(t *testing.T) {
	called := false
	sync := WithSync(func(context.Context) error { called = true; return nil })
	for _, h := range []http.Handler{srv(&fakeBackend{}, sync), srv(&fakeBackend{}, sync, WithPolicy(testPolicy()))} {
		if rr := doAs(h, viewer, "/ui/api/sync", "{}"); rr.Code != http.StatusForbidden || called {
			t.Fatalf("unprivileged sync = %d, handler called = %v", rr.Code, called)
		}
	}
}

// TestAPI_RBAC_RequiresIdentity proves a request with no authenticated identity
// in context is denied (401), never run as a static admin.
func TestAPI_RBAC_RequiresIdentity(t *testing.T) {
	be := actionsBackend()
	h := srv(be, WithPolicy(testPolicy()))
	for _, path := range []string{"/ui/api/promote", "/ui/api/pause", "/ui/api/resume", "/ui/api/freeze", "/ui/api/rollback", "/ui/api/sync"} {
		if rr := do(h, "POST", path, `{"id":"ro-7","target":"a/prod/api"}`); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s without identity = %d, want 401", path, rr.Code)
		}
	}
}

func TestAPI_Sync(t *testing.T) {
	pol := testPolicy()
	if rr := doAs(srv(&fakeBackend{}, WithPolicy(pol)), privileged, "/ui/api/sync", "{}"); rr.Code != http.StatusNotImplemented {
		t.Errorf("sync without wiring = %d, want 501", rr.Code)
	}
	called := false
	h := srv(&fakeBackend{}, WithPolicy(pol), WithSync(func(context.Context) error { called = true; return nil }))
	if rr := doAs(h, privileged, "/ui/api/sync", "{}"); rr.Code != 200 || !called {
		t.Errorf("sync = %d called=%v", rr.Code, called)
	}
	// canSync reflected in dashboard.
	rr := doAsCtx(h, "GET", "/ui/api/dashboard", "", WithIdentity(t.Context(), viewer))
	var d dashboardJSON
	_ = json.Unmarshal(rr.Body.Bytes(), &d)
	if !d.CanSync {
		t.Error("dashboard canSync should be true when sync wired")
	}
}

type consoleCatalog struct {
	*catalog.Service
	request *pb.RollbackDeploymentRequest
	err     error
}

func (c *consoleCatalog) RollbackDeployment(_ context.Context, req *pb.RollbackDeploymentRequest) (*pb.Deployment, error) {
	c.request = req
	return new(pb.Deployment), c.err
}

func TestFreezeUsesCatalog(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy := testPolicy()
	eng := engine.New(db, target.Builtin(), engine.WithGuardrails(&security.Guardrails{Freeze: security.NewFreeze()}))
	service := catalog.New(t.Context(), eng, db, policy)
	t.Cleanup(service.Wait)
	h := srv(eng, WithPolicy(policy), WithCatalog(service))
	const path = "/ui/api/freeze"
	if rr := doAs(h, viewer, path, `{"active":true,"reason":"incident"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("viewer freeze = %d: %s", rr.Code, rr.Body)
	}
	if rr := doAs(h, privileged, path, `{}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("freeze without active = %d: %s", rr.Code, rr.Body)
	}
	if rr := doAs(h, privileged, path, `{"active":true,"reason":"incident"}`); rr.Code != http.StatusOK {
		t.Fatalf("operator freeze = %d: %s", rr.Code, rr.Body)
	}
	if state, err := db.LoadFreeze(t.Context()); err != nil || !state.Active || state.Reason != "incident" ||
		state.By.Kind != privileged.Kind || state.By.Name != privileged.Name {
		t.Fatalf("persisted freeze = %+v, %v", state, err)
	}
	if rr := doAs(h, privileged, path, `{"active":false}`); rr.Code != http.StatusOK {
		t.Fatalf("operator unfreeze = %d: %s", rr.Code, rr.Body)
	}
	if state, err := db.LoadFreeze(t.Context()); err != nil || state.Active {
		t.Fatalf("persisted unfreeze = %+v, %v", state, err)
	}
}

func TestRetirementUsesCatalog(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy := testPolicy()
	be := &fakeBackend{}
	eng := engine.New(db, target.Builtin())
	service := catalog.New(t.Context(), eng, db, policy)
	t.Cleanup(service.Wait)
	h := srv(be, WithPolicy(policy), WithCatalog(service))

	for _, tc := range []struct {
		name, method, path, body string
		actor                    rollout.Identity
		want                     int
	}{
		{"anonymous", "POST", "/ui/api/deployments/invalid/retirement-plan", "{}", rollout.Identity{}, http.StatusUnauthorized},
		{"plan passes ID to catalog", "POST", "/ui/api/deployments/invalid/retirement-plan", "{}", privileged, http.StatusBadRequest},
		{"body cannot replace deployment", "POST", "/ui/api/deployments/invalid/retirement-plan", `{"deploymentId":"other"}`, privileged, http.StatusBadRequest},
		{"execution passes hash to catalog", "POST", "/ui/api/plans/pln_00000000-0000-7000-8000-000000000000/retirement", `{"planHash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, viewer, http.StatusNotFound},
		{"anonymous reactivation", "POST", "/ui/api/environments/invalid/reactivation-plan", "{}", rollout.Identity{}, http.StatusUnauthorized},
		{"reactivation requires completed retirement", "POST", "/ui/api/environments/invalid/reactivation-plan", "{}", privileged, http.StatusBadRequest},
		{"reactivation passes environment to catalog", "POST", "/ui/api/environments/invalid/reactivation-plan", `{"reactivatesRetirementPlanId":"pln_00000000-0000-7000-8000-000000000000"}`, privileged, http.StatusBadRequest},
		{"body cannot replace reactivation environment", "POST", "/ui/api/environments/invalid/reactivation-plan", `{"environmentId":"other","reactivatesRetirementPlanId":"pln_00000000-0000-7000-8000-000000000000"}`, privileged, http.StatusBadRequest},
		{"reactivate passes plan ID to catalog", "POST", "/ui/api/plans/pln_00000000-0000-7000-8000-000000000000/reactivate", `{"planHash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, viewer, http.StatusNotFound},
		{"receipt passes ID to catalog", "GET", "/ui/api/plans/invalid/retirement", "", viewer, http.StatusBadRequest},
		{"anonymous relinquishment", "POST", "/ui/api/deployments/invalid/relinquishment-plan", "{}", rollout.Identity{}, http.StatusUnauthorized},
		{"relinquishment plan passes ID to catalog", "POST", "/ui/api/deployments/invalid/relinquishment-plan", "{}", privileged, http.StatusBadRequest},
		{"body cannot replace relinquished deployment", "POST", "/ui/api/deployments/invalid/relinquishment-plan", `{"deploymentId":"other"}`, privileged, http.StatusBadRequest},
		{"relinquishment passes hash to catalog", "POST", "/ui/api/plans/pln_00000000-0000-7000-8000-000000000000/relinquishment", `{"planHash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, viewer, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithIdentity(t.Context(), tc.actor)
			got := doAsCtx(h, tc.method, tc.path, tc.body, ctx)
			if got.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", got.Code, tc.want, got.Body)
			}
		})
	}
}

func TestTypedRollbackUsesCatalog(t *testing.T) {
	id, err := identity.NewPlanID(identity.NewGenerator())
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := identity.DeploymentIDForPlan(id)
	if err != nil {
		t.Fatal(err)
	}
	const target = "a/prod/api"
	be := &fakeBackend{rollouts: []rollout.Rollout{{ID: string(id), TargetRef: target}}}
	api := &consoleCatalog{err: engine.ErrDeploymentState}
	h := srv(be, WithPolicy(testPolicy()), WithCatalog(api))
	resp := doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api","id":"`+string(deployment)+`"}`)
	if resp.Code != http.StatusConflict || api.request.GetDeploymentId() != string(deployment) {
		t.Fatalf("typed rollback status=%d, request=%v", resp.Code, api.request)
	}

	api.request = nil
	resp = doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api","id":"`+string(deployment)+`","force":true}`)
	if resp.Code != http.StatusBadRequest || api.request != nil {
		t.Fatalf("force rollback status=%d, request=%v", resp.Code, api.request)
	}
	resp = doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api","id":"dep_00000000-0000-0000-0000-000000000000"}`)
	if resp.Code != http.StatusConflict || api.request != nil {
		t.Fatalf("stale rollback status=%d, request=%v", resp.Code, api.request)
	}
}

func TestConsoleKeepsOriginalRolloutsReadOnly(t *testing.T) {
	h := srv(actionsBackend(), WithPolicy(testPolicy()))
	for _, tt := range []struct {
		action string
		body   string
		status int
	}{
		{"approve", `{"id":"ro-7"}`, http.StatusMethodNotAllowed},
		{"reject", `{"id":"ro-8"}`, http.StatusMethodNotAllowed},
		{"abort", `{"id":"ro-12"}`, http.StatusMethodNotAllowed},
		{"promote", `{"id":"ro-9"}`, http.StatusBadRequest},
		{"pause", `{"id":"ro-10"}`, http.StatusBadRequest},
		{"resume", `{"id":"ro-11"}`, http.StatusBadRequest},
		{"cancel", `{"id":"ro-12"}`, http.StatusBadRequest},
		{"rollback", `{"id":"ro-7","target":"a/prod/api"}`, http.StatusBadRequest},
	} {
		t.Run(tt.action, func(t *testing.T) {
			if rr := doAs(h, privileged, "/ui/api/"+tt.action, tt.body); rr.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.status, rr.Body)
			}
		})
	}
	rr := doAsCtx(h, "GET", "/ui/api/target?ref=a/prod/api", "", WithIdentity(t.Context(), viewer))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "ro-7") {
		t.Fatalf("saved rollout details = %d: %s", rr.Code, rr.Body)
	}
}

// #353: the dashboard said "drifted" for a promoted target nothing had
// observed yet. It now carries what is known: an unobserved target is not
// drifted, and one that stays unobserved is reported as such, for the
// attention queue, never as in sync.
func TestAPI_DashboardAndTargetCarryTheObservation(t *testing.T) {
	settled := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	be := &fakeBackend{
		rollouts: []rollout.Rollout{
			{ID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhasePromoted, Initiator: rollout.Identity{Kind: "ci", Name: "rec"}, UpdatedAt: settled},
			{ID: "ro-2", TargetRef: "a/prod/web", Phase: rollout.PhasePromoted, Initiator: rollout.Identity{Kind: "ci", Name: "rec"}, UpdatedAt: settled},
		},
		drift: []engine.DriftItem{
			{RolloutID: "ro-1", TargetRef: "a/prod/api", Phase: rollout.PhasePromoted, Desired: "abc", Observation: engine.ObservationMissing, SettledAt: settled},
			{RolloutID: "ro-2", TargetRef: "a/prod/web", Phase: rollout.PhasePromoted, Desired: "abc", Observed: "xyz", Drifted: true, Observation: engine.ObservationDrifted, SettledAt: settled, ObservedAt: settled.Add(time.Minute)},
		},
	}
	h := srv(be, WithPolicy(testPolicy()))
	rr := doAsCtx(h, "GET", "/ui/api/dashboard", "", WithIdentity(t.Context(), viewer))
	var d dashboardJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := map[string]driftJSON{}
	for _, item := range d.Drift {
		got[item.Target] = item
	}
	if api := got["a/prod/api"]; api.Drifted || api.Observation != "unobserved" || api.SettledAt != "2026-06-10T12:00:00Z" {
		t.Errorf("unobserved target = %+v, want drifted=false observation=unobserved settledAt=2026-06-10T12:00:00Z", api)
	}
	if web := got["a/prod/web"]; !web.Drifted || web.Observation != "drifted" || web.ObservedAt != "2026-06-10T12:01:00Z" {
		t.Errorf("drifted target = %+v, want drifted=true observation=drifted", web)
	}

	rr = doAsCtx(h, "GET", "/ui/api/target?ref=a/prod/api", "", WithIdentity(t.Context(), viewer))
	var target targetJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &target); err != nil {
		t.Fatalf("decode target: %v (%s)", err, rr.Body.String())
	}
	if target.Drifted || target.Observation != "unobserved" {
		t.Errorf("target detail drifted=%t observation=%q, want false and unobserved", target.Drifted, target.Observation)
	}
}
