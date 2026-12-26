package catalog_test

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/grpcapi"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	"go.klarlabs.de/rollops/internal/ui"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type blockedTarget struct {
	calls     atomic.Int32
	release   chan struct{}
	checksum  atomic.Value
	unhealthy atomic.Bool
}

func (f *blockedTarget) Apply(ctx context.Context, manifest rollout.Manifest) (targetv1.ApplyResult, error) {
	f.calls.Add(1)
	select {
	case <-f.release:
		f.checksum.Store(manifest.Checksum)
		return targetv1.ApplyResult{Changed: true}, nil
	case <-ctx.Done():
		return targetv1.ApplyResult{}, ctx.Err()
	}
}
func (f *blockedTarget) Observe(context.Context) (rollout.Fingerprint, error) {
	checksum, _ := f.checksum.Load().(string)
	return rollout.Fingerprint{Value: checksum}, nil
}
func (f *blockedTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	if f.unhealthy.Load() {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy}, nil
	}
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
}

// hangLimit bounds a single request, and a wait for a deployment phase, in
// these tests. It exists to end a run that hangs, not to time the engine:
// none of these calls waits on a timer (an unhealthy verdict returns at once,
// target locks are try-only), and on a quiet machine they take 20-60 ms
// under -race. Each still commits several SQLite writes, so a slow fsync on a
// busy CI runner, or a write waiting on the store's busy_timeout (up to 5 s),
// can stretch one past seconds: at the 3 s this used to be, a rollback on
// GitHub answered 504 instead of the 412 the test checks for.
const hangLimit = 60 * time.Second

func TestDeploymentParity(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	target := &blockedTarget{release: make(chan struct{})}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return target, nil }))
	const ref = "checkout/dev/app"
	eng := engine.New(db, reg, engine.WithGuardrails(&security.Guardrails{
		Floor: security.PolicyFloor{CriticalTargets: map[string]struct{}{ref: {}}},
	}))
	auth := api.TokenAuth{
		"admin":      {Kind: "human", Name: "admin"},
		"reviewer":   {Kind: "human", Name: "reviewer"},
		"outsider":   {Kind: "human", Name: "outsider"},
		"dev-reader": {Kind: "human", Name: "dev-reader"},
	}
	policy := security.DefaultRBACPolicy()
	for caller, target := range map[string]string{"reviewer": ref, "outsider": "other/dev/app"} {
		policy.DefineRole(security.Role{Name: caller, Grants: []security.Grant{
			{Perm: security.PermApprove, Scope: security.Scope{TargetRef: target, Env: "dev"}},
		}})
		policy.Bind("human:"+caller, caller)
	}
	policy.DefineRole(security.Role{Name: "dev-reader", Grants: []security.Grant{
		{Perm: security.PermStatus, Scope: security.Scope{Env: "dev"}},
	}})
	policy.Bind("human:dev-reader", "dev-reader")
	policy.Bind("human:reviewer", "dev-reader")
	ctx, shutdown := context.WithCancel(t.Context())
	service := catalogapi.New(ctx, eng, db, policy)
	t.Cleanup(func() { shutdown(); service.Wait() })
	handler := api.Handler(service, auth)
	srv := grpcapi.NewGRPCServer(service, auth)
	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	rpc := pb.NewRollOpsClient(conn)
	as := func(token string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	admin := as("admin")

	httpCall := func(method, path, token, key string, payload, answer proto.Message, status int, code string) string {
		t.Helper()
		var body []byte
		if payload != nil {
			body, err = protojson.Marshal(payload)
			must(t, err)
		}
		reqCtx, cancel := context.WithTimeout(ctx, hangLimit)
		defer cancel()
		r := httptest.NewRequestWithContext(reqCtx, method, path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status || code != "" && !strings.Contains(w.Body.String(), `"code":"`+code+`"`) {
			t.Fatalf("%s %s => %d %s, expected %d %s", method, path, w.Code, w.Body, status, code)
		}
		if answer != nil {
			must(t, protojson.Unmarshal(w.Body.Bytes(), answer))
		}
		return w.Body.String()
	}
	console := ui.New(eng, ui.WithPolicy(policy), ui.WithCatalog(service)).Handler()
	consoleCall := func(action, token, body string, status int, writes int32) []byte {
		t.Helper()
		request := httptest.NewRequestWithContext(ui.WithIdentity(ctx, auth[token]), http.MethodPost, "/ui/api/"+action,
			strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		console.ServeHTTP(response, request)
		if response.Code != status || target.calls.Load() != writes {
			t.Fatalf("console %s by %s = %d %s, target writes = %d", action, token, response.Code, response.Body, target.calls.Load())
		}
		return response.Body.Bytes()
	}

	project, err := rpc.CreateProject(admin, &pb.CreateProjectRequest{Name: "checkout"})
	must(t, err)
	config := map[string]*pb.Value{
		"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(testManifest),
	}
	env := new(pb.Environment)
	historyTuning := &pb.RiskHistory{Lookback: 5, Weight: .3, MaxFailures: 1}
	envRequest := &pb.CreateEnvironmentRequest{
		Name: "dev", Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT,
		Targets:   []*pb.TargetSpec{{Name: "app", Driver: "kubernetes", Config: config, ApprovalRiskThreshold: .2, ApprovalRiskHistory: historyTuning}},
		Variables: map[string]*pb.Value{"DB": {Value: &pb.Value_Secret{Secret: "hidden-database-reference"}}},
	}
	envPath := "/v1/projects/" + project.GetId() + "/environments"
	wire := httpCall("POST", envPath, "admin", "env", envRequest, env, http.StatusOK, "")
	if env.GetTargets()[0].GetApprovalRiskThreshold() != .2 || !proto.Equal(env.GetTargets()[0].GetApprovalRiskHistory(), historyTuning) {
		t.Fatalf("created environment omitted risk settings: %s", wire)
	}
	for _, invalid := range []float64{-0.1, 1.1, math.NaN(), math.Inf(1)} {
		envRequest.Targets[0].ApprovalRiskThreshold = invalid
		httpCall("POST", envPath, "admin", "", envRequest, nil, http.StatusBadRequest, "INVALID_ARGUMENT")
	}
	envRequest.Targets[0].ApprovalRiskThreshold = .3
	httpCall("POST", envPath, "admin", "env", envRequest, nil, http.StatusConflict, "CONFLICT")
	envRequest.Targets[0].ApprovalRiskThreshold = .2
	for _, invalid := range []*pb.RiskHistory{{Lookback: -1}, {Weight: math.NaN()}, {Weight: 1.1}, {MaxFailures: -1}} {
		envRequest.Targets[0].ApprovalRiskHistory = invalid
		httpCall("POST", envPath, "admin", "", envRequest, nil, http.StatusBadRequest, "INVALID_ARGUMENT")
	}
	envRequest.Targets[0].ApprovalRiskHistory = &pb.RiskHistory{Lookback: 6, Weight: .3, MaxFailures: 1}
	httpCall("POST", envPath, "admin", "env", envRequest, nil, http.StatusConflict, "CONFLICT")
	storedEnv, err := rpc.GetEnvironment(admin, &pb.GetEnvironmentRequest{Id: env.GetId()})
	must(t, err)
	if got := storedEnv.GetTargets()[0].GetApprovalRiskHistory(); !proto.Equal(got, historyTuning) {
		t.Fatalf("stored risk history = %v, want %v", got, historyTuning)
	}
	if strings.Contains(wire, "hidden-database-reference") || strings.Contains(wire, "reviewed-image") {
		t.Fatalf("environment values surfaced: %s", wire)
	}
	image := digest.Of([]byte("test image")).String()
	art, err := rpc.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: image, Locator: "oci://example.com/checkout@" + image})
	must(t, err)
	rel, err := rpc.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: art.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	})
	must(t, err)

	// Both routes and gRPC use the same stored catalog and views.
	projectPath := "/v1/projects/" + project.GetId()
	for _, tc := range []struct {
		path    string
		id      string
		message proto.Message
	}{
		{projectPath, project.GetId(), new(pb.Project)},
		{"/v1/environments/" + env.GetId(), env.GetId(), new(pb.Environment)},
		{"/v1/artifacts/" + art.GetId(), art.GetId(), new(pb.Artifact)},
		{"/v1/releases/" + rel.GetId(), rel.GetId(), new(pb.Release)},
		{projectPath + "/environments", env.GetId(), new(pb.ListEnvironmentsResponse)},
		{projectPath + "/artifacts", art.GetId(), new(pb.ListArtifactsResponse)},
		{projectPath + "/releases", rel.GetId(), new(pb.ListReleasesResponse)},
	} {
		body := httpCall("GET", tc.path, "admin", "", nil, tc.message, http.StatusOK, "")
		if !strings.Contains(body, tc.id) {
			t.Errorf("%s is missing %q in %s", tc.path, tc.id, body)
		}
	}
	releaseReplay := &pb.CreateReleaseRequest{Version: "1.1.1", Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: art.GetId()}},
		Source: &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)}}
	anotherRelease := new(pb.Release)
	httpCall("POST", projectPath+"/releases", "admin", "release", releaseReplay, anotherRelease, http.StatusOK, "")
	releaseReplay.ProjectId, releaseReplay.IdempotencyKey = project.GetId(), "release"
	releaseReplay.Annotations = map[string]string{"note": "description edit"}
	repeated, err := rpc.CreateRelease(admin, releaseReplay)
	must(t, err)
	if !proto.Equal(repeated, anotherRelease) {
		t.Fatalf("release replay returned %v, want %v", repeated, anotherRelease)
	}

	p := new(pb.Plan)
	planInput := &pb.CreatePlanRequest{ReleaseId: rel.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING}
	now := time.Now().UTC()
	priorRollback := rollout.Rollout{ID: "previous-other", TargetRef: "other/dev/app", Phase: rollout.PhaseRolledBack,
		Strategy: rollout.StrategyRolling, Initiator: auth["admin"], CreatedAt: now, UpdatedAt: now}
	must(t, db.SaveRollout(ctx, priorRollback))
	before := new(pb.Plan)
	planPath := "/v1/environments/" + env.GetId() + "/deployments:plan"
	httpCall("POST", planPath, "admin", "", planInput, before, http.StatusOK, "")
	if score := before.GetPolicy().GetRisk().GetScore(); score >= .2 {
		t.Fatalf("an unrelated rollback shifted the risk score above the approval threshold: %v", score)
	}
	priorRollback.ID, priorRollback.TargetRef = "previous-checkout", ref
	must(t, db.SaveRollout(ctx, priorRollback))
	httpCall("POST", "/v1/environments/"+env.GetId()+"/deployments:plan", "admin", "plan", planInput, p, http.StatusOK, "")
	if p.GetCreatedBy().GetId() != "admin" || len(p.GetPolicy().GetRequirements()) != 1 || target.calls.Load() != 0 {
		t.Fatalf("plan = %v, target calls = %d", p, target.calls.Load())
	}
	risk := p.GetPolicy().GetRisk()
	if risk.GetScore() < .2 || !slices.ContainsFunc(risk.GetFactors(), func(factor *pb.RiskFactor) bool {
		return factor.GetCode() == "recent_rollbacks"
	}) {
		t.Fatalf("the plan omitted the target's prior rollback: %v", risk)
	}
	for _, code := range []string{"policy_floor", "rollout_risk"} {
		if !slices.ContainsFunc(p.GetPolicy().GetReasons(), func(reason *pb.Reason) bool { return reason.GetCode() == code }) {
			t.Fatalf("stored plan policy omitted %s: %v", code, p.GetPolicy())
		}
	}
	planInput.EnvironmentId, planInput.IdempotencyKey = env.GetId(), "plan"
	replayed, err := rpc.CreatePlan(admin, planInput)
	must(t, err)
	if replayed.GetId() != p.GetId() {
		t.Fatal("cross-transport plan replay changed ID")
	}

	httpCall("GET", "/v1/deployment-plans/"+p.GetId(), "admin", "", nil, new(pb.Plan), http.StatusOK, "")
	planTimelinePath := "/v1/deployment-plans/" + p.GetId() + "/events"
	planEvents := new(pb.ListDeploymentEventsResponse)
	httpCall("GET", planTimelinePath, "admin", "", nil, planEvents, http.StatusOK, "")
	if events := planEvents.GetEvents(); len(events) != 1 || events[0].GetType() != "deployment.plan.created" {
		t.Fatalf("unadmitted plan timeline = %v", events)
	}
	httpCall("GET", planTimelinePath, "outsider", "", nil, nil, http.StatusForbidden, "FORBIDDEN")
	rpcPlanEvents, err := rpc.ListDeploymentEvents(admin, &pb.ListDeploymentEventsRequest{PlanId: p.GetId()})
	must(t, err)
	if !proto.Equal(planEvents, rpcPlanEvents) {
		t.Fatalf("plan timeline differs across HTTP and gRPC: %v, %v", planEvents, rpcPlanEvents)
	}
	if _, err := rpc.ListDeploymentEvents(admin, &pb.ListDeploymentEventsRequest{PlanId: p.GetId(), DeploymentId: "another"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("ambiguous timeline target: %v", err)
	}
	_, err = rpc.CreatePlan(admin, &pb.CreatePlanRequest{
		EnvironmentId: env.GetId(), ReleaseId: rel.GetId(), Strategy: pb.Strategy_STRATEGY_CANARY,
	})
	if reason(err) != "CAPABILITY_UNSUPPORTED" {
		t.Fatalf("unsupported strategy: %v", err)
	}

	applyPath := "/v1/deployment-plans/" + p.GetId() + ":apply"
	req := &pb.ApplyPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash(), IdempotencyKey: "apply"}
	_, err = rpc.ApplyPlan(admin, req)
	if reason(err) != "APPROVAL_REQUIRED" {
		t.Fatalf("unapproved gRPC apply: %v", err)
	}
	httpCall("POST", applyPath, "admin", "apply", req, nil, http.StatusPreconditionFailed, "APPROVAL_REQUIRED")
	granted := true
	review := &pb.ReviewPlanRequest{PlanId: p.GetId(), PlanHash: p.GetHash(), Granted: &granted, IdempotencyKey: "review"}
	_, err = rpc.ReviewPlan(as("outsider"), review)
	if reason(err) != "FORBIDDEN" {
		t.Fatalf("out-of-scope review: %v", err)
	}
	httpCall("POST", "/v1/deployment-plans/"+p.GetId()+":review", "outsider", "review", review, nil, http.StatusForbidden, "FORBIDDEN")
	consolePlanPath := "/ui/api/plans/" + p.GetId()
	for _, tc := range []struct {
		token string
		want  int
	}{{"reviewer", http.StatusOK}, {"outsider", http.StatusForbidden}, {"", http.StatusUnauthorized}} {
		request := httptest.NewRequestWithContext(ui.WithIdentity(ctx, auth[tc.token]), http.MethodGet, consolePlanPath, nil)
		response := httptest.NewRecorder()
		console.ServeHTTP(response, request)
		if response.Code != tc.want {
			t.Fatalf("dashboard plan by %q = %d %s", tc.token, response.Code, response.Body)
		}
		if tc.want == http.StatusOK {
			view := new(pb.Plan)
			must(t, protojson.Unmarshal(response.Body.Bytes(), view))
			if !proto.Equal(p, view) {
				t.Fatal("dashboard plan differs from catalog plan")
			}
		}
	}
	reviewAction := "plans/" + p.GetId() + "/review"
	reviewBody := fmt.Sprintf(`{"planHash":%q,"granted":true,"idempotencyKey":"review"}`, p.GetHash())
	consoleCall(reviewAction, "dev-reader", reviewBody, http.StatusForbidden, 0)
	consoleCall(reviewAction, "admin", reviewBody, http.StatusForbidden, 0)
	consoleCall(reviewAction, "reviewer", fmt.Sprintf(`{"planHash":"sha256:%s","granted":true}`, strings.Repeat("0", 64)), http.StatusConflict, 0)
	rejectAction := "plans/" + before.GetId() + "/review"
	consoleCall(rejectAction, "reviewer", fmt.Sprintf(`{"planHash":%q,"granted":false}`, before.GetHash()), http.StatusBadRequest, 0)
	consoleCall(rejectAction, "reviewer", fmt.Sprintf(`{"planHash":%q,"granted":false,"reason":"inspect rollout first"}`, before.GetHash()), http.StatusOK, 0)
	rejected, err := rpc.ListDeploymentEvents(as("reviewer"), &pb.ListDeploymentEventsRequest{PlanId: before.GetId()})
	must(t, err)
	if events := rejected.GetEvents(); len(events) != 2 || events[1].GetType() != "deployment.approval.rejected" ||
		events[1].GetPrincipal().GetId() != "reviewer" {
		t.Fatalf("dashboard rejection missing from v1 event history: %v", rejected)
	}
	consoleCall(reviewAction, "reviewer", reviewBody, http.StatusOK, 0)
	a, err := rpc.ReviewPlan(as("reviewer"), review)
	must(t, err)
	if a.GetPrincipal().GetId() != "reviewer" {
		t.Fatalf("review attribution = %v", a)
	}

	d := new(pb.Deployment)
	httpCall("POST", applyPath, "admin", "apply", req, d, http.StatusAccepted, "")
	if d.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_APPLYING {
		t.Fatalf("admission returned %s while target is blocked", d.GetStatus())
	}
	g, err := rpc.ApplyPlan(admin, req)
	must(t, err)
	if g.GetId() != d.GetId() {
		t.Fatal("cross-transport apply replay changed ID")
	}
	close(target.release)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return rpc.GetDeployment(admin, &pb.GetDeploymentRequest{Id: d.GetId()})
	})
	if target.calls.Load() != 1 {
		t.Fatalf("target writes = %d", target.calls.Load())
	}

	historyReq := &pb.ListTargetHistoryRequest{TargetRef: ref}
	envHistory, err := rpc.ListTargetHistory(as("dev-reader"), historyReq)
	must(t, err)
	if len(envHistory.GetRecords()) == 0 {
		t.Fatal("environment reader could not see typed deployment transitions")
	}
	for _, row := range envHistory.GetRecords() {
		if row.GetDeploymentId() != d.GetId() || row.GetRolloutId() != "" {
			t.Fatalf("environment reader saw an unrelated transition: %v", row)
		}
	}
	adminHistory, err := rpc.ListTargetHistory(admin, historyReq)
	must(t, err)
	if !slices.ContainsFunc(adminHistory.GetRecords(), func(row *pb.TargetHistoryRecord) bool {
		return row.GetRolloutId() == "previous-checkout"
	}) {
		t.Fatalf("target reader could not see retained rollout: %v", adminHistory)
	}
	for _, tc := range []struct {
		token string
		want  int
	}{{"dev-reader", http.StatusOK}, {"outsider", http.StatusForbidden}} {
		request := httptest.NewRequestWithContext(ui.WithIdentity(ctx, auth[tc.token]), http.MethodGet,
			"/ui/api/target?ref="+ref, nil)
		response := httptest.NewRecorder()
		console.ServeHTTP(response, request)
		if response.Code != tc.want || strings.Contains(response.Body.String(), "previous-checkout") ||
			strings.Contains(response.Body.String(), `"id":"`+d.GetId()+`"`) != (tc.want == http.StatusOK) {
			t.Fatalf("target detail for %s = %d %s", tc.token, response.Code, response.Body)
		}
	}
	for _, tc := range []struct {
		token           string
		code            int
		typed, retained bool
	}{
		{"dev-reader", http.StatusOK, true, false},
		{"outsider", http.StatusOK, false, false},
		{"admin", http.StatusOK, true, true},
		{"", http.StatusUnauthorized, false, false},
	} {
		request := httptest.NewRequestWithContext(ui.WithIdentity(ctx, auth[tc.token]), http.MethodGet,
			"/ui/api/dashboard", nil)
		response := httptest.NewRecorder()
		console.ServeHTTP(response, request)
		body := response.Body.String()
		if response.Code != tc.code || strings.Contains(body, `"id":"`+d.GetId()+`"`) != tc.typed ||
			strings.Contains(body, "previous-checkout") != tc.retained ||
			strings.Contains(body, "other/dev/app") != tc.retained || strings.Contains(body, ref) != tc.typed {
			t.Fatalf("dashboard for %q = %d %s", tc.token, response.Code, body)
		}
	}

	// Give the retained target the same fleet prefix as the v1 deployment.
	priorRollback.ID, priorRollback.TargetRef = "previous-west", ref+"@west"
	must(t, db.SaveRollout(ctx, priorRollback))
	for _, tc := range []struct {
		name                    string
		wantTotal, wantDegraded int32
	}{{"admin", 2, 1}, {"dev-reader", 1, 0}} {
		t.Run("fleet/"+tc.name, func(t *testing.T) {
			req := &pb.GetFleetStatusRequest{Filter: ref, Page: &pb.PageRequest{PageSize: 1}}
			rpcPage, err := rpc.GetFleetStatus(as(tc.name), req)
			must(t, err)
			httpPage := new(pb.GetFleetStatusResponse)
			httpCall("GET", "/v1/target-groups?filter="+ref+"&page_size=1", tc.name, "", nil, httpPage, http.StatusOK, "")
			if !proto.Equal(rpcPage, httpPage) || rpcPage.GetTotal() != tc.wantTotal || rpcPage.GetDegraded() != tc.wantDegraded ||
				len(rpcPage.GetMembers()) != 1 || rpcPage.GetMembers()[0].GetDeploymentId() != d.GetId() {
				t.Fatalf("fleet gRPC=%v HTTP=%v", rpcPage, httpPage)
			}
			if tc.wantTotal == 1 {
				if rpcPage.GetNextPageToken() != "" {
					t.Fatal("scope exposed the existence of another member")
				}
				return
			}
			req.Page.PageToken = rpcPage.GetNextPageToken()
			next, err := rpc.GetFleetStatus(as(tc.name), req)
			must(t, err)
			if req.Page.PageToken == "" || len(next.GetMembers()) != 1 || next.GetMembers()[0].GetRolloutId() != "previous-west" {
				t.Fatalf("retained fleet member was lost: %v", next)
			}
		})
	}
	httpCall("GET", "/v1/target-groups?filter="+ref, "outsider", "", nil, nil, http.StatusForbidden, "FORBIDDEN")

	// Drift reports the watch's recorded checks using the same view across transports.
	if _, err := db.SaveWatchObservation(ctx, rollout.WatchObservation{
		TargetRef: priorRollback.TargetRef, Drifted: true, Expected: "e0e0", Observed: "0c0c", StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	httpCall("GET", "/v1/target-drift", "dev-reader", "", nil, nil, http.StatusForbidden, "FORBIDDEN")
	driftRequest := &pb.ListTargetDriftRequest{Page: &pb.PageRequest{PageSize: 1}}
	driftPage, err := rpc.ListTargetDrift(admin, driftRequest)
	must(t, err)
	httpDrift := new(pb.ListTargetDriftResponse)
	httpCall("GET", "/v1/target-drift?page_size=1", "admin", "", nil, httpDrift, http.StatusOK, "")
	if !proto.Equal(driftPage, httpDrift) || len(driftPage.GetTargets()) != 1 ||
		driftPage.GetTargets()[0].GetDeploymentId() != d.GetId() || driftPage.GetTargets()[0].GetDrifted() ||
		driftPage.GetNextPageToken() == "" {
		t.Fatalf("drift gRPC=%v HTTP=%v", driftPage, httpDrift)
	}
	driftRequest.Page.PageToken = driftPage.GetNextPageToken()
	driftNext, err := rpc.ListTargetDrift(admin, driftRequest)
	must(t, err)
	if len(driftNext.GetTargets()) != 1 || driftNext.GetTargets()[0].GetRolloutId() != priorRollback.ID ||
		!driftNext.GetTargets()[0].GetDrifted() || driftNext.GetTargets()[0].GetObservation() != "drifted" {
		t.Fatalf("drift after page token = %v", driftNext)
	}

	all := new(pb.ListDeploymentsResponse)
	httpCall("GET", "/v1/environments/"+env.GetId()+"/deployments", "admin", "", nil, all, http.StatusOK, "")
	if len(all.GetDeployments()) != 1 || all.GetDeployments()[0].GetId() != d.GetId() {
		t.Fatalf("deployment list = %v", all)
	}

	report := new(pb.VerifyDeploymentResponse)
	path := "/v1/deployments/" + d.GetId()
	verifyAction := "deployments/" + d.GetId() + "/verify"
	consoleCall(verifyAction, "", "", http.StatusUnauthorized, 1)
	consoleCall(verifyAction, "dev-reader", "{}", http.StatusForbidden, 1)
	consoleCall(verifyAction, "outsider", "{}", http.StatusForbidden, 1)
	consoleCall(verifyAction, "admin", `{"deploymentId":"`+d.GetId()+`"}`, http.StatusBadRequest, 1)
	consoleReport := new(pb.VerifyDeploymentResponse)
	must(t, protojson.Unmarshal(consoleCall(verifyAction, "admin", `{"idempotencyKey":"verify"}`, http.StatusOK, 1), consoleReport))
	httpCall("POST", path+":verify", "admin", "verify", nil, report, http.StatusOK, "")
	if !proto.Equal(consoleReport, report) {
		t.Fatalf("dashboard verification differs from HTTP replay: %v, %v", consoleReport, report)
	}
	if report.GetRun().GetVerdict() != pb.Verdict_VERDICT_PASS {
		t.Fatalf("verification: %v", report)
	}
	v, err := rpc.VerifyDeployment(admin, &pb.VerifyDeploymentRequest{DeploymentId: d.GetId(), IdempotencyKey: "verify"})
	must(t, err)
	if v.GetRun().GetId() != report.GetRun().GetId() {
		t.Fatal("cross-transport verification replay changed ID")
	}
	stored, err := rpc.GetVerificationRun(admin, &pb.GetVerificationRunRequest{Id: v.GetRun().GetId()})
	must(t, err)
	if !proto.Equal(stored, v.GetRun()) {
		t.Fatalf("stored evidence: %v", stored)
	}

	httpCall("GET", "/v1/verification-runs/"+v.GetRun().GetId(), "admin", "", nil, new(pb.VerificationRun), http.StatusOK, "")
	httpCall("GET", path+"/events?page_token=invalid", "admin", "", nil, nil, http.StatusBadRequest, "INVALID_ARGUMENT")

	events := new(pb.ListDeploymentEventsResponse)
	httpCall("GET", path+"/events?page_size=1", "admin", "", nil, events, http.StatusOK, "")
	page2, err := rpc.ListDeploymentEvents(admin, &pb.ListDeploymentEventsRequest{
		DeploymentId: d.GetId(), Page: &pb.PageRequest{PageSize: 10, PageToken: events.GetNextPageToken()},
	})
	must(t, err)
	if len(events.GetEvents()) != 1 || len(page2.GetEvents()) != 4 ||
		page2.GetEvents()[3].GetAggregateId() != stored.GetId() {
		t.Fatalf("timeline pagination: %v, %v", events, page2)
	}

	consoleCall("promote", "outsider", `{"id":"`+d.GetId()+`"}`, http.StatusForbidden, 1)
	promoted, err := rpc.PromoteDeployment(admin, &pb.PromoteDeploymentRequest{DeploymentId: d.GetId(), IdempotencyKey: "promote", Reason: "tests passed"})
	must(t, err)
	if promoted.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED {
		t.Fatalf("promotion: %v", promoted)
	}
	consoleCall("promote", "admin", `{"id":"`+d.GetId()+`"}`, http.StatusOK, 1)
	httpCall("POST", path+":promote", "admin", "promote", &pb.PromoteDeploymentRequest{Reason: "different"}, nil, http.StatusConflict, "CONFLICT")
	_, err = rpc.CancelDeployment(admin, &pb.CancelDeploymentRequest{DeploymentId: d.GetId(), Reason: "already complete"})
	if reason(err) != "CONFLICT" {
		t.Fatalf("cancelling complete deployment: %v", err)
	}

	promotedEvents, err := rpc.ListDeploymentEvents(admin, &pb.ListDeploymentEventsRequest{DeploymentId: d.GetId()})
	must(t, err)
	tail := promotedEvents.GetEvents()[len(promotedEvents.GetEvents())-1]
	if tail.GetMetadata()["reason"] != "tests passed" {
		t.Fatalf("promotion reason missing from timeline: %v", tail)
	}

	different := proto.CloneOf(req)
	different.PlanHash = digest.Of([]byte("altered")).String()
	httpCall("POST", applyPath, "admin", "apply", different, nil, http.StatusConflict, "PLAN_STALE")

	newImage := digest.Of([]byte("next test image")).String()
	nextArtifact, err := rpc.RegisterArtifact(admin, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: newImage, Locator: "oci://example.com/checkout@" + newImage})
	must(t, err)
	nextRelease, err := rpc.CreateRelease(admin, &pb.CreateReleaseRequest{ProjectId: project.GetId(), Version: "1.1.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: nextArtifact.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("b", 40)}})
	must(t, err)
	next, err := rpc.CreatePlan(admin, &pb.CreatePlanRequest{
		EnvironmentId: env.GetId(), ReleaseId: nextRelease.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING,
	})
	must(t, err)
	_, err = rpc.ReviewPlan(as("reviewer"), &pb.ReviewPlanRequest{PlanId: next.GetId(), PlanHash: next.GetHash(), Granted: &granted})
	must(t, err)
	originalChecksum := target.checksum.Load()
	replacement, err := rpc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: next.GetId(), PlanHash: next.GetHash()})
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return rpc.GetDeployment(admin, &pb.GetDeploymentRequest{Id: replacement.GetId()})
	})
	if target.checksum.Load() == originalChecksum {
		t.Fatal("new release did not change desired state")
	}
	httpCall("POST", path+":verify", "admin", "", nil, nil, http.StatusConflict, "CONFLICT")
	consoleCall("rollback", "outsider", `{"target":"`+ref+`","id":"`+replacement.GetId()+`"}`, http.StatusForbidden, 2)
	rollbackPath := "/v1/deployments/" + replacement.GetId() + ":rollback"
	rollbackRequest := &pb.RollbackDeploymentRequest{Reason: "restore verified release"}
	replacementChecksum := target.checksum.Load()
	unexpectedChecksum := digest.Of([]byte("unrelated out-of-band release")).String()
	target.checksum.Store(unexpectedChecksum)
	httpCall("POST", rollbackPath, "admin", "rollback", rollbackRequest, nil, http.StatusConflict, "CONFLICT")
	if target.calls.Load() != 2 || target.checksum.Load() != unexpectedChecksum {
		t.Fatal("rollback wrote over an unrelated release")
	}
	target.checksum.Store(replacementChecksum)
	target.unhealthy.Store(true)
	failedVerification := new(pb.VerifyDeploymentResponse)
	must(t, protojson.Unmarshal(consoleCall("deployments/"+replacement.GetId()+"/verify", "admin", "{}", http.StatusOK, 2), failedVerification))
	if failedVerification.GetRun().GetVerdict() != pb.Verdict_VERDICT_FAIL || failedVerification.GetRun().GetDeploymentId() != replacement.GetId() {
		t.Fatalf("dashboard verification did not report the failed deployment: %v", failedVerification)
	}
	httpCall("POST", rollbackPath, "admin", "rollback", rollbackRequest, nil, http.StatusPreconditionFailed, "VERIFICATION_FAILED")
	pendingRestore, err := rpc.GetDeployment(admin, &pb.GetDeploymentRequest{Id: replacement.GetId()})
	must(t, err)
	if pendingRestore.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLING_BACK ||
		target.checksum.Load() != originalChecksum || target.calls.Load() != 3 {
		t.Fatalf("unverified restore = %v, target writes = %d", pendingRestore, target.calls.Load())
	}
	target.unhealthy.Store(false)
	target.checksum.Store(unexpectedChecksum)
	httpCall("POST", rollbackPath, "admin", "rollback", rollbackRequest, nil, http.StatusConflict, "CONFLICT")
	if target.calls.Load() != 3 || target.checksum.Load() != unexpectedChecksum {
		t.Fatal("resumed rollback wrote over an unrelated release")
	}
	target.checksum.Store(originalChecksum)
	rolledBack := new(pb.Deployment)
	httpCall("POST", rollbackPath, "admin", "rollback", rollbackRequest, rolledBack, http.StatusOK, "")
	if rolledBack.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLED_BACK ||
		target.checksum.Load() != originalChecksum || target.calls.Load() != 3 {
		t.Fatalf("rollback = %v, target writes = %d", rolledBack, target.calls.Load())
	}
	restoreEvents, err := rpc.ListDeploymentEvents(admin, &pb.ListDeploymentEventsRequest{DeploymentId: replacement.GetId()})
	must(t, err)
	var restoreTimeline []string
	for _, entry := range restoreEvents.GetEvents() {
		if strings.HasPrefix(entry.GetType(), "rollback.") {
			if entry.GetMetadata()["reason"] != rollbackRequest.GetReason() {
				t.Fatalf("rollback reason missing from %v", entry)
			}
			restoreTimeline = append(restoreTimeline, entry.GetType())
		}
	}
	if got := strings.Join(restoreTimeline, ","); got != "rollback.started,rollback.failed,rollback.started,rollback.completed" {
		t.Fatalf("rollback timeline = %s", got)
	}
	consoleCall("rollback", "admin", `{"target":"`+ref+`","id":"`+d.GetId()+`"}`, http.StatusConflict, 3)
	consoleCall("rollback", "admin", `{"target":"`+ref+`","id":"`+replacement.GetId()+`","force":true}`, http.StatusBadRequest, 3)
	consoleCall("rollback", "admin", `{"target":"`+ref+`","id":"`+replacement.GetId()+`"}`, http.StatusOK, 3)

	cancelPlan, err := rpc.CreatePlan(admin, &pb.CreatePlanRequest{
		EnvironmentId: env.GetId(), ReleaseId: nextRelease.GetId(), Strategy: pb.Strategy_STRATEGY_ROLLING,
	})
	must(t, err)
	cancelReview := &pb.ReviewPlanRequest{PlanId: cancelPlan.GetId(), PlanHash: cancelPlan.GetHash(), Granted: &granted, IdempotencyKey: "cancel-review"}
	savedReview, err := rpc.ReviewPlan(as("reviewer"), cancelReview)
	must(t, err)
	replayedReview := new(pb.Approval)
	httpCall("POST", "/v1/deployment-plans/"+cancelPlan.GetId()+":review", "reviewer", "cancel-review", cancelReview, replayedReview, http.StatusOK, "")
	if !proto.Equal(replayedReview, savedReview) {
		t.Fatalf("review replay = %v, want %v", replayedReview, savedReview)
	}
	forCancel, err := rpc.ApplyPlan(admin, &pb.ApplyPlanRequest{PlanId: cancelPlan.GetId(), PlanHash: cancelPlan.GetHash()})
	must(t, err)
	waitForVerifying(t, eng, ref, func() (*pb.Deployment, error) {
		return rpc.GetDeployment(admin, &pb.GetDeploymentRequest{Id: forCancel.GetId()})
	})
	cancelBody := `{"id":"` + forCancel.GetId() + `","reason":"stop before promotion"}`
	consoleCall("cancel", "admin", `{"id":"`+forCancel.GetId()+`","reason":"  "}`, http.StatusBadRequest, 4)
	consoleCall("cancel", "outsider", cancelBody, http.StatusForbidden, 4)
	consoleCall("cancel", "admin", cancelBody, http.StatusOK, 4)
	cancelled, err := rpc.CancelDeployment(admin, &pb.CancelDeploymentRequest{
		DeploymentId: forCancel.GetId(), Reason: "stop before promotion", IdempotencyKey: "cancel",
	})
	must(t, err)
	if cancelled.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_CANCELLED || target.calls.Load() != 4 {
		t.Fatalf("cancel = %v, target writes = %d", cancelled, target.calls.Load())
	}
	cancelEvents, err := rpc.ListDeploymentEvents(admin, &pb.ListDeploymentEventsRequest{DeploymentId: forCancel.GetId()})
	must(t, err)
	if tail := cancelEvents.GetEvents()[len(cancelEvents.GetEvents())-1]; tail.GetMetadata()["reason"] != "stop before promotion" {
		t.Fatalf("cancellation reason missing from timeline: %v", tail)
	}
}

func waitForVerifying(t *testing.T, eng *engine.Engine, ref string, lookup func() (*pb.Deployment, error)) {
	t.Helper()
	const want = pb.DeploymentStatus_DEPLOYMENT_STATUS_VERIFYING
	deadline := time.Now().Add(hangLimit)
	var got pb.DeploymentStatus
	for time.Now().Before(deadline) {
		d, err := lookup()
		must(t, err)
		got = d.GetStatus()
		if got == want && eng.WithTargetLease(t.Context(), ref, func() error { return nil }) == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("last deployment phase: %s, want %s", got, want)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func literal(value string) *pb.Value {
	return &pb.Value{Value: &pb.Value_Literal{Literal: value}}
}

const testManifest = `apiVersion: apps/v1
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
          image: example.com/checkout:reviewed-image
`
