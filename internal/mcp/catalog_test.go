package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	mcpserver "go.klarlabs.de/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	"go.klarlabs.de/rollops/internal/version"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type fakeTarget struct{}

func (*fakeTarget) Apply(context.Context, rollout.Manifest) (targetv1.ApplyResult, error) {
	return targetv1.ApplyResult{Changed: true}, nil
}

func (*fakeTarget) Observe(context.Context) (rollout.Fingerprint, error) {
	return rollout.Fingerprint{}, nil
}

func (*fakeTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
}

func TestTypedTools(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	mcpRequire(t, err)
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return &fakeTarget{}, nil }))
	const ref = "catalog/dev/api"
	policy := security.LocalRBACPolicy()
	policy.Bind("human:admin", security.RoleAdmin)
	policy.Bind("agent:reader", security.RoleAgent)
	policy.Bind("agent:deployer", security.RoleAgent)
	policy.DefineRole(security.Role{Name: "scoped-operator", Grants: []security.Grant{
		{Perm: security.PermApply, Scope: security.Scope{TargetRef: ref}},
		{Perm: security.PermPromote, Scope: security.Scope{TargetRef: ref}},
		{Perm: security.PermRollback, Scope: security.Scope{TargetRef: ref}},
		{Perm: security.PermManageCatalog},
	}})
	policy.Bind("agent:deployer", "scoped-operator")
	policy.DefineRole(security.Role{Name: "freeze-operator", Grants: []security.Grant{{Perm: security.PermFreeze}}})
	policy.Bind("agent:responder", "freeze-operator")
	policy.DefineRole(security.Role{Name: "original-target-reader", Grants: []security.Grant{{
		Perm: security.PermStatus, Scope: security.Scope{TargetRef: ref},
	}}})
	policy.Bind("agent:historian", "original-target-reader")
	policy.DefineRole(security.Role{Name: "review", Grants: []security.Grant{
		{Perm: security.PermApprove, Scope: security.Scope{TargetRef: ref}},
	}})
	policy.Bind("human:reviewer", "review")
	eng := engine.New(db, reg, engine.WithGuardrails(&security.Guardrails{
		Floor:  security.PolicyFloor{CriticalTargets: map[string]struct{}{ref: {}}},
		Freeze: security.NewFreeze(),
	}))
	lifetime, cancel := context.WithCancel(t.Context())
	service := catalogapi.New(lifetime, eng, db, policy)
	t.Cleanup(func() { cancel(); service.Wait() })
	srv := NewServer(service)
	if info := srv.Info(); info.Name != "rollops" || info.Version != version.Version {
		t.Errorf("MCP server info is %q %q, want rollops %s", info.Name, info.Version, version.Version)
	}
	for _, name := range []string{
		"rollouts.history", "rollouts.status", "rollouts.drift", "rollouts.list", "rollouts.freeze", "rollouts.fleet",
		"rollouts.plan", "rollouts.apply", "rollouts.approve", "rollouts.reject", "rollouts.verify",
		"rollouts.promote", "rollouts.rollback", "rollouts.pause", "rollouts.resume", "rollouts.abort",
	} {
		if _, ok := srv.GetTool(name); ok {
			t.Errorf("%s is still registered alongside the v1 tools", name)
		}
	}
	for _, name := range []string{
		"list_projects", "list_environments", "inspect_environment", "list_artifacts", "list_releases", "create_release", "plan_deployment", "explain_plan",
		"apply_plan", "review_plan", "plan_retirement", "execute_retirement", "get_retirement", "plan_relinquishment", "execute_relinquishment", "get_deployment", "list_deployments", "verify_deployment", "promote_deployment", "rollback_deployment", "cancel_deployment", "pause_deployment", "resume_deployment", "get_timeline", "set_freeze", "list_target_history", "get_fleet_status", "list_target_drift", "list_recent_target_activity",
	} {
		tool, ok := srv.GetTool("rollops." + name)
		if !ok || tool.OutputSchema() == nil {
			t.Errorf("%s is missing from the typed tool catalog", name)
		}
	}
	for name, arguments := range map[string]json.RawMessage{
		"rollops.inspect_environment":         json.RawMessage(`{"environment_id":"untrusted"}`),
		"rollops.list_target_history":         json.RawMessage(`{"target_ref":"untrusted"}`),
		"rollops.list_target_drift":           json.RawMessage(`{}`),
		"rollops.list_recent_target_activity": json.RawMessage(`{}`),
		"rollops.get_deployment":              json.RawMessage(`{"deployment_id":"untrusted"}`),
	} {
		tool, ok := srv.GetTool(name)
		if !ok {
			t.Fatalf("tool %s was not discovered", name)
		}
		result, err := tool.Execute(t.Context(), arguments)
		mcpRequire(t, err)
		structured, ok := result.(mcpserver.StructuredResult)
		if !ok || !structured.IsError || structured.StructuredContent["error"] != (toolFailure{Code: "UNAUTHORIZED", Message: "authentication is required"}) {
			t.Fatalf("unauthenticated %s handler returned %+v", name, result)
		}
	}
	admin := rollout.Identity{Kind: "human", Name: "admin"}
	deployer := rollout.Identity{Kind: "agent", Name: "deployer"}
	readOnly := rollout.Identity{Kind: "agent", Name: "reader"}
	adminAPI := catalogapi.WithCaller(t.Context(), admin)
	project, err := service.CreateProject(adminAPI, &pb.CreateProjectRequest{Name: "catalog"})
	mcpRequire(t, err)
	literal := func(v string) *pb.Value { return &pb.Value{Value: &pb.Value_Literal{Literal: v}} }
	env, err := service.CreateEnvironment(adminAPI, &pb.CreateEnvironmentRequest{
		ProjectId: project.GetId(), Name: "dev", Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT,
		Targets: []*pb.TargetSpec{{Name: "api", Driver: "kubernetes", Config: map[string]*pb.Value{
			"ref": literal(ref), "namespace": literal("catalog"), "resource": literal("deployment/api"), "manifest": literal(typedManifest),
		}}},
		Variables: map[string]*pb.Value{"DB": {Value: &pb.Value_Secret{Secret: "private-db-reference"}}},
	})
	mcpRequire(t, err)
	img := digest.Of([]byte("image")).String()
	art, err := service.RegisterArtifact(adminAPI, &pb.RegisterArtifactRequest{ProjectId: project.GetId(),
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: img, Locator: "oci://example.com/catalog@" + img})
	mcpRequire(t, err)

	responder := rollout.Identity{Kind: "agent", Name: "responder"}
	auth := api.TokenAuth{"deployer": deployer, "reader": readOnly, "responder": responder,
		"historian": {Kind: "agent", Name: "historian"}, "admin": admin,
		"reviewer": {Kind: "human", Name: "reviewer"}}
	addr := freeAddr(t)
	go func() { _ = mcpserver.ServeHTTP(lifetime, srv, addr, AuthServeOptions(auth)...) }()
	waitReady(t, addr)

	testCall := func(token, name string, args map[string]any, status int, code string) map[string]any {
		t.Helper()
		statusCode, body := callMCP(t, addr, token, name, args)
		if statusCode != status {
			t.Fatalf("%s returned %d, want %d: %s", name, statusCode, status, body)
		}
		if status != http.StatusOK {
			return nil
		}
		var response struct {
			Result struct {
				IsError    bool                `json:"isError"`
				Structured map[string]any      `json:"structuredContent"`
				Content    []mcpserver.Content `json:"content"`
			} `json:"result"`
		}
		mcpRequire(t, json.Unmarshal(body, &response))
		result := response.Result
		if result.Structured == nil || result.IsError != (code != "") || len(result.Content) != 1 {
			t.Fatalf("%s returned an unexpected tool result: %s", name, body)
		}
		if code != "" {
			got, _ := result.Structured["error"].(map[string]any)
			if got["code"] != code {
				t.Fatalf("%s returned %v, want %s", name, got, code)
			}
			return result.Structured
		}
		data, _ := result.Structured["data"].(map[string]any)
		if data == nil {
			t.Fatalf("%s returned no data: %s", name, body)
		}
		return data
	}

	now := time.Now().UTC()
	original := rollout.Rollout{ID: "original", TargetRef: ref, Phase: rollout.PhasePromoted,
		Strategy: rollout.StrategyRolling, Initiator: admin, CreatedAt: now, UpdatedAt: now, Note: "private-rollout-note"}
	mcpRequire(t, db.SaveRollout(t.Context(), original))
	testCall("historian", "list_target_history", map[string]any{"target_ref": "another/prefix"}, http.StatusOK, "FORBIDDEN")
	page := testCall("historian", "list_target_history", map[string]any{"target_ref": ref, "page_size": 1}, http.StatusOK, "")
	originalRows, _ := page["records"].([]any)
	if len(originalRows) != 1 {
		t.Fatalf("target history page = %v", page)
	}
	originalRow, _ := originalRows[0].(map[string]any)
	if originalRow["rollout_id"] != original.ID || originalRow["phase"] != string(original.Phase) {
		t.Fatalf("target history row = %v", originalRow)
	}

	exact := testCall("historian", "list_target_history", map[string]any{"rollout_id": original.ID}, http.StatusOK, "")
	if !reflect.DeepEqual(exact, page) {
		t.Fatalf("history by rollout ID differs from target history: %v", exact)
	}
	testCall("historian", "list_target_history", map[string]any{"rollout_id": original.ID, "target_ref": "another/prefix"}, http.StatusOK, "NOT_FOUND")
	testCall("historian", "list_target_history", map[string]any{"rollout_id": "missing"}, http.StatusOK, "NOT_FOUND")

	// The watch records its check with provider-safe digests only (#353).
	_, err = db.SaveWatchObservation(t.Context(), rollout.WatchObservation{
		TargetRef: ref, Drifted: true, Expected: strings.TrimPrefix(digest.Of([]byte("declared")).String(), "sha256:"),
		Observed: strings.TrimPrefix(digest.Of([]byte("private-observed-marker")).String(), "sha256:"), StartedAt: time.Now(),
	})
	mcpRequire(t, err)
	testCall("historian", "list_target_drift", map[string]any{}, http.StatusOK, "FORBIDDEN")
	drift := testCall("admin", "list_target_drift", map[string]any{"page_size": 1}, http.StatusOK, "")
	rows, _ := drift["targets"].([]any)
	if len(rows) != 1 {
		t.Fatalf("target drift report = %v", drift)
	}
	row, _ := rows[0].(map[string]any)
	if row["target_ref"] != ref || row["rollout_id"] != original.ID || row["drifted"] != true ||
		row["observed_fingerprint_digest"] != digest.Of([]byte("private-observed-marker")).String() {
		t.Fatalf("target drift row = %v", row)
	}
	if strings.Contains(fmt.Sprint(row), "private-observed-marker") {
		t.Fatalf("target drift exposed the raw observation: %v", row)
	}

	testCall("historian", "get_fleet_status", map[string]any{"filter": "another/prefix"}, http.StatusOK, "FORBIDDEN")
	fleetReport := testCall("historian", "get_fleet_status", map[string]any{"filter": ref}, http.StatusOK, "")
	members, _ := fleetReport["members"].([]any)
	if len(members) != 1 || fleetReport["promoted"] != float64(1) {
		t.Fatalf("fleet report = %v", fleetReport)
	}
	member, _ := members[0].(map[string]any)
	if member["rollout_id"] != original.ID || member["target_ref"] != ref {
		t.Fatalf("fleet member = %v", member)
	}
	freezeArgs := map[string]any{"active": true, "reason": "incident response"}
	testCall("", "set_freeze", freezeArgs, http.StatusForbidden, "")
	testCall("reader", "set_freeze", freezeArgs, http.StatusOK, "FORBIDDEN")
	status, body := callMCP(t, addr, "responder", "set_freeze", map[string]any{})
	if status != http.StatusOK || !strings.Contains(string(body), "active: required field is missing") {
		t.Fatalf("freeze without an explicit state returned HTTP %d: %s", status, body)
	}
	frozen := testCall("responder", "set_freeze", freezeArgs, http.StatusOK, "")
	state, err := db.LoadFreeze(t.Context())
	mcpRequire(t, err)
	if frozen["active"] != true || !state.Active || state.By.Kind != responder.Kind || state.By.Name != responder.Name || state.Reason != "incident response" {
		t.Fatalf("freeze state = %v, stored state = %+v", frozen, state)
	}
	lifted := testCall("responder", "set_freeze", map[string]any{"active": false}, http.StatusOK, "")
	if lifted["active"] != false {
		t.Fatalf("lifted freeze state = %v", lifted)
	}

	projectPage := map[string]any{"page_size": 1}
	testCall("", "list_projects", projectPage, http.StatusForbidden, "")
	projects := testCall("reader", "list_projects", projectPage, http.StatusOK, "")
	if items, ok := projects["projects"].([]any); !ok || len(items) != 1 || items[0].(map[string]any)["id"] != project.GetId() {
		t.Fatalf("project discovery = %v", projects)
	}
	envPage := map[string]any{"project_id": project.GetId(), "page_size": 1}
	environments := testCall("reader", "list_environments", envPage, http.StatusOK, "")
	if items, ok := environments["environments"].([]any); !ok || len(items) != 1 || items[0].(map[string]any)["id"] != env.GetId() {
		t.Fatalf("environment discovery = %v", environments)
	}
	environmentWire, err := json.Marshal(environments)
	mcpRequire(t, err)
	if bytes.Contains(environmentWire, []byte("private-db-reference")) {
		t.Fatalf("environment discovery exposed a secret reference: %s", environmentWire)
	}
	envPage["page_token"] = "invalid"
	testCall("reader", "list_environments", envPage, http.StatusOK, "INVALID_ARGUMENT")

	envArgs := map[string]any{"environment_id": env.GetId()}
	testCall("", "inspect_environment", envArgs, http.StatusForbidden, "")
	inspected := testCall("reader", "inspect_environment", envArgs, http.StatusOK, "")
	wire, err := json.Marshal(inspected)
	mcpRequire(t, err)
	if inspected["id"] != env.GetId() || bytes.Contains(wire, []byte("private-db-reference")) || bytes.Contains(wire, []byte("example.com/catalog")) {
		t.Fatalf("unexpected environment projection: %s", wire)
	}
	// ADR-0011 item 2: an agent sees how long an unclear canary may hold.
	canary, err := service.CreateEnvironment(adminAPI, &pb.CreateEnvironmentRequest{
		ProjectId: project.GetId(), Name: "canary", Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_STAGING,
		Targets: []*pb.TargetSpec{{Name: "api", Driver: "kubernetes", Config: map[string]*pb.Value{
			"ref": literal(ref + "-canary"), "namespace": literal("catalog"),
		}, CanarySteps: []*pb.CanaryStep{{Weight: 50, Pause: durationpb.New(time.Minute)}, {Weight: 100}},
			CanaryInconclusiveTimeout: durationpb.New(45 * time.Minute)}},
	})
	mcpRequire(t, err)
	canaryView := testCall("reader", "inspect_environment", map[string]any{"environment_id": canary.GetId()}, http.StatusOK, "")
	if wire, _ := json.Marshal(canaryView); !bytes.Contains(wire, []byte(`"canary_inconclusive_timeout":"2700s"`)) {
		t.Fatalf("inspect_environment does not show the canary limit: %s", wire)
	}
	artifacts := testCall("reader", "list_artifacts", map[string]any{"project_id": project.GetId(), "page_size": 1}, http.StatusOK, "")
	if items, ok := artifacts["artifacts"].([]any); !ok || len(items) != 1 || items[0].(map[string]any)["id"] != art.GetId() {
		t.Fatalf("artifact discovery = %v", artifacts)
	}
	releaseArgs := map[string]any{
		"project_id": project.GetId(), "version": "1.2.3", "idempotency_key": "release",
		"source":    map[string]string{"provider": "git", "repository": "catalog", "revision": strings.Repeat("a", 40)},
		"artifacts": []map[string]string{{"artifact_id": art.GetId(), "role": "app"}},
	}
	testCall("reader", "create_release", releaseArgs, http.StatusOK, "FORBIDDEN")
	created := testCall("deployer", "create_release", releaseArgs, http.StatusOK, "")
	releaseJSON, err := json.Marshal(releaseArgs)
	mcpRequire(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/projects/"+project.GetId()+"/releases", bytes.NewReader(releaseJSON))
	req.Header.Set("Authorization", "Bearer deployer")
	rec := httptest.NewRecorder()
	api.Handler(service, auth).ServeHTTP(rec, req)
	httpRelease := new(pb.Release)
	mcpRequire(t, protojson.Unmarshal(rec.Body.Bytes(), httpRelease))
	if rec.Code != http.StatusOK || httpRelease.GetId() != created["id"] {
		t.Fatalf("HTTP replay returned %d %s, expected MCP release %v", rec.Code, rec.Body, created["id"])
	}
	testCall("reader", "list_releases", map[string]any{"project_id": project.GetId(), "page_size": 1}, http.StatusOK, "")
	planArgs := map[string]any{"environment_id": env.GetId(), "release_id": created["id"], "strategy": "STRATEGY_DIRECT", "idempotency_key": "plan"}
	planned := testCall("deployer", "plan_deployment", planArgs, http.StatusOK, "")
	planID, hash := planned["id"].(string), planned["hash"].(string)
	explained := testCall("reader", "explain_plan", map[string]any{"plan_id": planID}, http.StatusOK, "")
	if explained["hash"] != hash || explained["approval_required"] != true || explained["strategy"] != "STRATEGY_DIRECT" {
		t.Fatalf("explanation = %v", explained)
	}
	planTimeline := testCall("reader", "get_timeline", map[string]any{"plan_id": planID}, http.StatusOK, "")
	if events, ok := planTimeline["events"].([]any); !ok || len(events) != 1 {
		t.Fatalf("plan timeline before admission = %v", planTimeline)
	}
	testCall("reader", "get_timeline", map[string]any{"plan_id": planID, "deployment_id": "another"}, http.StatusOK, "INVALID_ARGUMENT")
	testCall("deployer", "execute_retirement", map[string]any{"plan_id": planID, "plan_hash": hash}, http.StatusOK, "FORBIDDEN")
	testCall("reader", "get_retirement", map[string]any{"plan_id": planID}, http.StatusOK, "NOT_FOUND")
	apply := map[string]any{"plan_id": planID, "plan_hash": hash, "idempotency_key": "apply"}
	testCall("reader", "apply_plan", apply, http.StatusOK, "FORBIDDEN")
	pending := testCall("deployer", "apply_plan", apply, http.StatusOK, "APPROVAL_REQUIRED")
	if actions, ok := pending["next_actions"].([]any); !ok || len(actions) != 1 || actions[0] != "request_plan_review" {
		t.Fatalf("approval guidance = %v", pending)
	}
	apply["plan_hash"] = digest.Of([]byte("different plan")).String()
	testCall("deployer", "apply_plan", apply, http.StatusOK, "PLAN_STALE")
	apply["plan_hash"] = hash
	review := map[string]any{"plan_id": planID, "plan_hash": hash, "granted": true, "idempotency_key": "review"}
	testCall("deployer", "review_plan", review, http.StatusOK, "FORBIDDEN")
	review["plan_hash"] = digest.Of([]byte("different plan")).String()
	testCall("reviewer", "review_plan", review, http.StatusOK, "PLAN_STALE")
	review["plan_hash"] = hash
	granted := testCall("reviewer", "review_plan", review, http.StatusOK, "")
	again := testCall("reviewer", "review_plan", review, http.StatusOK, "")
	if granted["granted"] != true || granted["id"] == "" || !reflect.DeepEqual(granted, again) {
		t.Fatalf("plan review did not replay the same recorded decision: %v, %v", granted, again)
	}
	admitted := testCall("deployer", "apply_plan", apply, http.StatusOK, "")
	actor, ok := admitted["actor"].(map[string]any)
	if !ok || actor["id"] != "deployer" || actor["type"] != "PRINCIPAL_TYPE_AGENT" {
		t.Fatalf("deployment actor = %v", admitted["actor"])
	}
	deploymentArgs := map[string]any{"deployment_id": admitted["id"]}
	testCall("deployer", "plan_retirement", deploymentArgs, http.StatusOK, "FORBIDDEN")
	testCall("deployer", "plan_relinquishment", deploymentArgs, http.StatusOK, "FORBIDDEN")
	testCall("deployer", "execute_relinquishment", map[string]any{"plan_id": planID, "plan_hash": hash}, http.StatusOK, "FORBIDDEN")
	for deadline := time.Now().Add(3 * time.Second); ; {
		current := testCall("reader", "get_deployment", deploymentArgs, http.StatusOK, "")
		if current["status"] == "DEPLOYMENT_STATUS_VERIFYING" && eng.WithTargetLease(t.Context(), ref, func() error { return nil }) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deployment never reached verification: %v", current)
		}
		time.Sleep(10 * time.Millisecond)
	}
	testCall("reader", "verify_deployment", deploymentArgs, http.StatusOK, "FORBIDDEN")
	report := testCall("deployer", "verify_deployment", deploymentArgs, http.StatusOK, "")
	run, ok := report["run"].(map[string]any)
	if !ok || run["verdict"] != "VERDICT_PASS" {
		t.Fatalf("verification evidence = %v", report)
	}
	timeline := testCall("reader", "get_timeline", map[string]any{"deployment_id": admitted["id"], "page_size": 1}, http.StatusOK, "")
	if timeline["next_page_token"] == "" {
		t.Fatalf("timeline has no continuation: %v", timeline)
	}
	promoted := testCall("deployer", "promote_deployment", deploymentArgs, http.StatusOK, "")
	if promoted["status"] != "DEPLOYMENT_STATUS_SUCCEEDED" {
		t.Fatalf("promotion = %v", promoted)
	}
	testCall("historian", "list_recent_target_activity", map[string]any{}, http.StatusOK, "FORBIDDEN")
	activity := testCall("admin", "list_recent_target_activity", map[string]any{"page_size": 1}, http.StatusOK, "")
	activityRows, _ := activity["records"].([]any)
	nextPage, _ := activity["next_page_token"].(string)
	if len(activityRows) != 1 || activityRows[0].(map[string]any)["deployment_id"] != admitted["id"] || nextPage == "" {
		t.Fatalf("recent deployment activity = %v", activity)
	}
	activityRequest := httptest.NewRequest(http.MethodGet, "/v1/recent-target-activity?page_size=1", nil)
	activityRequest.Header.Set("Authorization", "Bearer admin")
	activityResponse := httptest.NewRecorder()
	api.Handler(service, auth).ServeHTTP(activityResponse, activityRequest)
	var httpActivity map[string]any
	mcpRequire(t, json.Unmarshal(activityResponse.Body.Bytes(), &httpActivity))
	if activityResponse.Code != http.StatusOK || !reflect.DeepEqual(httpActivity, activity) {
		t.Fatalf("HTTP recent activity = %d %v, want MCP response %v", activityResponse.Code, httpActivity, activity)
	}
	retained := testCall("admin", "list_recent_target_activity", map[string]any{"page_size": 1, "page_token": nextPage}, http.StatusOK, "")
	retainedRows, _ := retained["records"].([]any)
	if len(retainedRows) != 1 || retainedRows[0].(map[string]any)["rollout_id"] != original.ID ||
		strings.Contains(fmt.Sprint(retained), original.Note) {
		t.Fatalf("retained activity = %v", retained)
	}
	testCall("deployer", "cancel_deployment", deploymentArgs, http.StatusOK, "INVALID_ARGUMENT")
	testCall("deployer", "cancel_deployment", map[string]any{"deployment_id": admitted["id"], "reason": "already complete"}, http.StatusOK, "CONFLICT")
	testCall("reader", "pause_deployment", deploymentArgs, http.StatusOK, "FORBIDDEN")
	testCall("deployer", "pause_deployment", deploymentArgs, http.StatusOK, "CONFLICT")
	testCall("deployer", "resume_deployment", deploymentArgs, http.StatusOK, "CONFLICT")
	testCall("deployer", "rollback_deployment", deploymentArgs, http.StatusOK, "CONFLICT")
	listArgs := map[string]any{"environment_id": env.GetId(), "page_size": 1}
	testCall("", "list_deployments", listArgs, http.StatusForbidden, "")
	listed := testCall("reader", "list_deployments", listArgs, http.StatusOK, "")
	deployments, ok := listed["deployments"].([]any)
	if !ok || len(deployments) != 1 {
		t.Fatalf("deployment list = %v", listed)
	}
	first, ok := deployments[0].(map[string]any)
	if !ok || first["id"] != admitted["id"] || first["status"] != promoted["status"] {
		t.Fatalf("listing differs from the deployment detail: %v", first)
	}
	listArgs["page_token"] = "invalid"
	testCall("reader", "list_deployments", listArgs, http.StatusOK, "INVALID_ARGUMENT")
}

func callMCP(t *testing.T, addr, token, name string, args map[string]any) (int, []byte) {
	t.Helper()
	params := map[string]any{"name": "rollops." + name, "arguments": args}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	mcpRequire(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/mcp", bytes.NewReader(body))
	mcpRequire(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	mcpRequire(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	mcpRequire(t, err)
	return resp.StatusCode, raw
}

func mcpRequire(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const typedManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: catalog
spec:
  selector:
    matchLabels: {app: catalog}
  template:
    metadata:
      labels: {app: catalog}
    spec:
      containers:
        - name: api
          image: example.com/catalog:baseline
`
