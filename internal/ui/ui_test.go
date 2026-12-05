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
	rollouts         []rollout.Rollout
	drift            []engine.DriftItem
	diff             string
	resources        []targetv1.Resource
	approved         string
	approvedBy       rollout.Identity
	rejected         string
	promoted         string
	promotedForce    bool
	paused           string
	resumed          string
	aborted          string
	rolledBackTarget string
	frozen           bool
	freezeReason     string
}

func (f *fakeBackend) List(context.Context, int) ([]rollout.Rollout, error) { return f.rollouts, nil }
func (f *fakeBackend) DriftReport(context.Context) ([]engine.DriftItem, error) {
	return f.drift, nil
}
func (f *fakeBackend) Diff(context.Context, string) (string, error) { return f.diff, nil }
func (f *fakeBackend) Resources(context.Context, string) ([]targetv1.Resource, error) {
	return f.resources, nil
}
func (f *fakeBackend) RollbackLastBy(_ context.Context, ref string, _ bool, _ rollout.Identity) (rollout.Rollout, error) {
	f.rolledBackTarget = ref
	return rollout.Rollout{TargetRef: ref, Phase: rollout.PhaseRolledBack}, nil
}
func (f *fakeBackend) Approve(_ context.Context, id string, by rollout.Identity) (rollout.Rollout, error) {
	f.approved, f.approvedBy = id, by
	return rollout.Rollout{ID: id, Phase: rollout.PhaseVerifying}, nil
}
func (f *fakeBackend) Reject(_ context.Context, id string, _ rollout.Identity) (rollout.Rollout, error) {
	f.rejected = id
	return rollout.Rollout{ID: id, Phase: rollout.PhaseRolledBack}, nil
}
func (f *fakeBackend) Promote(_ context.Context, id string, _ rollout.Identity, force bool) (rollout.Rollout, error) {
	f.promoted, f.promotedForce = id, force
	return rollout.Rollout{ID: id, Phase: rollout.PhasePromoted}, nil
}
func (f *fakeBackend) Pause(_ context.Context, id string, _ rollout.Identity) (rollout.Rollout, error) {
	f.paused = id
	return rollout.Rollout{ID: id, Phase: rollout.PhasePaused}, nil
}
func (f *fakeBackend) Resume(_ context.Context, id string, _ rollout.Identity) (rollout.Rollout, error) {
	f.resumed = id
	return rollout.Rollout{ID: id, Phase: rollout.PhaseDeploying}, nil
}
func (f *fakeBackend) Abort(_ context.Context, id string, _ rollout.Identity) (rollout.Rollout, error) {
	f.aborted = id
	return rollout.Rollout{ID: id, Phase: rollout.PhaseRolledBack}, nil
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
	return New(be, rollout.Identity{Kind: "human", Name: "admin"}, opts...).Handler()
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
	for _, want := range []string{"Pause canary", "Resume deployment", "Abort canary"} {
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

func TestAPI_Actions(t *testing.T) {
	be := actionsBackend()
	h := srv(be, WithPolicy(testPolicy()))
	if rr := doAs(h, privileged, "/ui/api/approve", `{"id":"ro-7"}`); rr.Code != 200 || be.approved != "ro-7" {
		t.Errorf("approve = %d approved=%q", rr.Code, be.approved)
	}
	// The action is attributed to the real principal, not a static "admin".
	if be.approvedBy.Kind != privileged.Kind || be.approvedBy.Name != privileged.Name {
		t.Errorf("approve actor = %+v, want the authenticated identity %+v", be.approvedBy, privileged)
	}
	if rr := doAs(h, privileged, "/ui/api/reject", `{"id":"ro-8"}`); rr.Code != 200 || be.rejected != "ro-8" {
		t.Errorf("reject = %d rejected=%q", rr.Code, be.rejected)
	}
	if rr := doAs(h, privileged, "/ui/api/promote", `{"id":"ro-9"}`); rr.Code != 200 || be.promoted != "ro-9" {
		t.Errorf("promote = %d promoted=%q", rr.Code, be.promoted)
	}
	if be.promotedForce {
		t.Error("console promote must not pass force")
	}
	if rr := doAs(h, privileged, "/ui/api/pause", `{"id":"ro-10"}`); rr.Code != 200 || be.paused != "ro-10" {
		t.Errorf("pause = %d paused=%q", rr.Code, be.paused)
	}
	if rr := doAs(h, privileged, "/ui/api/resume", `{"id":"ro-11"}`); rr.Code != 200 || be.resumed != "ro-11" {
		t.Errorf("resume = %d resumed=%q", rr.Code, be.resumed)
	}
	if rr := doAs(h, privileged, "/ui/api/abort", `{"id":"ro-12"}`); rr.Code != 200 || be.aborted != "ro-12" {
		t.Errorf("abort = %d aborted=%q", rr.Code, be.aborted)
	}
	if rr := doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api"}`); rr.Code != 200 || be.rolledBackTarget != "a/prod/api" {
		t.Errorf("rollback = %d target=%q", rr.Code, be.rolledBackTarget)
	}
	if rr := doAs(h, privileged, "/ui/api/approve", `{}`); rr.Code != http.StatusBadRequest {
		t.Errorf("approve without id = %d, want 400", rr.Code)
	}
}

// TestAPI_PromoteIgnoresForceInBody pins the existing rule: the console never
// force-promotes, even if a client sends force in the JSON body.
func TestAPI_PromoteIgnoresForceInBody(t *testing.T) {
	be := actionsBackend()
	h := srv(be, WithPolicy(testPolicy()))
	if rr := doAs(h, privileged, "/ui/api/promote", `{"id":"ro-9","force":true}`); rr.Code != 200 {
		t.Fatalf("promote = %d: %s", rr.Code, rr.Body)
	}
	if be.promotedForce {
		t.Fatal("POST /ui/api/promote must call Promote with force=false")
	}
}

// TestAPI_RBAC_DeniesUnprivileged proves a viewer (PermStatus only) is refused
// every mutating action, and that the backend is never touched.
func TestAPI_RBAC_DeniesUnprivileged(t *testing.T) {
	be := actionsBackend()
	h := srv(be, WithPolicy(testPolicy()))
	cases := []struct{ path, body string }{
		{"/ui/api/approve", `{"id":"ro-7"}`},
		{"/ui/api/reject", `{"id":"ro-8"}`},
		{"/ui/api/promote", `{"id":"ro-9"}`},
		{"/ui/api/pause", `{"id":"ro-10"}`},
		{"/ui/api/resume", `{"id":"ro-11"}`},
		{"/ui/api/abort", `{"id":"ro-12"}`},
		{"/ui/api/rollback", `{"target":"a/prod/api"}`},
		{"/ui/api/sync", `{}`},
	}
	for _, c := range cases {
		if rr := doAs(h, viewer, c.path, c.body); rr.Code != http.StatusForbidden {
			t.Errorf("%s as viewer = %d, want 403", c.path, rr.Code)
		}
	}
	if be.approved != "" || be.rejected != "" || be.promoted != "" || be.paused != "" || be.resumed != "" || be.aborted != "" || be.frozen || be.rolledBackTarget != "" {
		t.Errorf("unprivileged request reached the backend: %+v", be)
	}
}

// TestAPI_RBAC_RequiresIdentity proves a request with no authenticated identity
// in context is denied (401), never run as a static admin.
func TestAPI_RBAC_RequiresIdentity(t *testing.T) {
	be := actionsBackend()
	h := srv(be, WithPolicy(testPolicy()))
	for _, path := range []string{"/ui/api/approve", "/ui/api/reject", "/ui/api/promote", "/ui/api/pause", "/ui/api/resume", "/ui/api/abort", "/ui/api/freeze", "/ui/api/rollback", "/ui/api/sync"} {
		if rr := do(h, "POST", path, `{"id":"ro-7","target":"a/prod/api"}`); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s without identity = %d, want 401", path, rr.Code)
		}
	}
}

// TestAPI_RBAC_FailsClosedWithoutPolicy proves that when no policy is wired the
// console denies mutating actions rather than acting as an unchecked admin.
func TestAPI_RBAC_FailsClosedWithoutPolicy(t *testing.T) {
	be := actionsBackend()
	h := srv(be) // no WithPolicy
	if rr := doAs(h, privileged, "/ui/api/approve", `{"id":"ro-7"}`); rr.Code != http.StatusForbidden {
		t.Errorf("approve with no policy = %d, want 403 (fail closed)", rr.Code)
	}
	if be.approved != "" {
		t.Errorf("fail-closed handler still reached the backend: approved=%q", be.approved)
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
	resp := doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api"}`)
	if resp.Code != http.StatusConflict || api.request.GetDeploymentId() != string(deployment) || be.rolledBackTarget != "" {
		t.Fatalf("typed rollback status=%d, request=%v, target-based rollback=%q", resp.Code, api.request, be.rolledBackTarget)
	}

	api.request = nil
	resp = doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api","force":true}`)
	if resp.Code != http.StatusBadRequest || api.request != nil || be.rolledBackTarget != "" {
		t.Fatalf("force rollback status=%d, request=%v, target-based rollback=%q", resp.Code, api.request, be.rolledBackTarget)
	}
	resp = doAs(h, privileged, "/ui/api/rollback", `{"target":"a/prod/api","id":"ro-stale"}`)
	if resp.Code != http.StatusConflict || api.request != nil || be.rolledBackTarget != "" {
		t.Fatalf("stale rollback status=%d, request=%v, target-based rollback=%q", resp.Code, api.request, be.rolledBackTarget)
	}
}
