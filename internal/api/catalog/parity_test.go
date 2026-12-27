package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/grpcapi"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
)

func TestVersionsAndReplay(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng := engine.New(db, target.Builtin(), engine.WithGuardrails(&security.Guardrails{Freeze: security.NewFreeze()}))
	auth := api.TokenAuth{
		"admin": {Kind: "human", Name: "admin"},
		"agent": {Kind: "agent", Name: "reader"},
	}
	policy := security.DefaultRBACPolicy()
	service := catalogapi.New(t.Context(), eng, db, policy)
	handler := api.Handler(service, auth)
	srv := grpcapi.NewGRPCServer(service, auth)
	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if pb.RollOps_ServiceDesc.ServiceName != "rollops.v1.RollOps" {
		t.Errorf("catalog gRPC service = %q, want rollops.v1.RollOps", pb.RollOps_ServiceDesc.ServiceName)
	}
	client := pb.NewRollOpsClient(conn)
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer admin")

	request := func(method, path, token, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("Idempotency-Key", key)
		handler.ServeHTTP(w, r)
		return w
	}
	t.Run("original HTTP routes are retired", func(t *testing.T) {
		for _, path := range []string{"plan", "apply", "rollback", "approve", "reject", "promote", "pause", "resume", "abort", "verify"} {
			if w := request("POST", "/v1/"+path, "admin", "", "{}"); w.Code != http.StatusNotFound {
				t.Errorf("POST /v1/%s = %d, want 404", path, w.Code)
			}
		}
		if w := request("GET", "/v1/rollouts/original", "admin", "", ""); w.Code != http.StatusNotFound {
			t.Errorf("GET /v1/rollouts/original = %d, want 404", w.Code)
		}
	})
	t.Run("original gRPC service is retired", func(t *testing.T) {
		const previousService = "rollops.v1.RolloutService"
		if _, exists := srv.GetServiceInfo()[previousService]; exists {
			t.Errorf("%s is still registered", previousService)
		}
		err := conn.Invoke(ctx, "/"+previousService+"/Status", &pb.GetPlanRequest{Id: "original"}, new(pb.GetPlanRequest))
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("previous Status RPC = %v, want Unimplemented", err)
		}
	})
	t.Run("workload retirement uses the v1 catalog verbs", func(t *testing.T) {
		for _, path := range []string{
			"/v1/deployments/malformed:plan-retirement",
			"/v1/deployment-plans/malformed:retire",
		} {
			if w := request("POST", path, "admin", "", "{}"); w.Code != http.StatusBadRequest {
				t.Fatalf("POST %s = %d %s", path, w.Code, w.Body)
			}
		}
		if w := request("GET", "/v1/deployment-plans/malformed/retirement", "admin", "", ""); w.Code != http.StatusBadRequest {
			t.Fatalf("GET retirement receipt = %d %s", w.Code, w.Body)
		}
		if _, err := client.CreateRetirementPlan(ctx, &pb.CreateRetirementPlanRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid retirement review over gRPC: %v", err)
		}
		if _, err := client.ExecuteRetirement(ctx, &pb.ExecuteRetirementRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid retirement execution over gRPC: %v", err)
		}
		if _, err := client.GetRetirement(ctx, &pb.GetRetirementRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid retirement receipt over gRPC: %v", err)
		}
	})
	t.Run("relinquishing has verbs of its own", func(t *testing.T) {
		for _, path := range []string{
			"/v1/deployments/malformed:plan-relinquishment",
			"/v1/deployment-plans/malformed:relinquish",
		} {
			if w := request("POST", path, "admin", "", "{}"); w.Code != http.StatusBadRequest {
				t.Fatalf("POST %s = %d %s", path, w.Code, w.Body)
			}
		}
		if _, err := client.CreateRelinquishmentPlan(ctx, &pb.CreateRelinquishmentPlanRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid relinquishment review over gRPC: %v", err)
		}
		if _, err := client.ExecuteRelinquishment(ctx, &pb.ExecuteRelinquishmentRequest{}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid relinquishment execution over gRPC: %v", err)
		}
	})
	t.Run("emergency freeze", func(t *testing.T) {
		if err := conn.Invoke(ctx, "/rollops.v1.RolloutService/Freeze", new(pb.SetFreezeRequest), new(pb.FreezeState)); status.Code(err) != codes.Unimplemented {
			t.Fatalf("superseded freeze RPC is still callable: %v", err)
		}
		viewer := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer agent")
		unfreeze := false
		if _, err := client.SetFreeze(viewer, &pb.SetFreezeRequest{Active: &unfreeze}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("viewer freeze RPC: %v", err)
		}
		if w := request("POST", "/v1/freeze", "agent", "", `{"active":true}`); w.Code != http.StatusForbidden {
			t.Fatalf("viewer freeze over HTTP: %d %s", w.Code, w.Body)
		}
		if w := request("POST", "/v1/freeze", "admin", "", `{"active":true,"reason":"incident"}`); w.Code != http.StatusOK {
			t.Fatalf("engage over HTTP: %d %s", w.Code, w.Body)
		}
		if w := request("POST", "/v1/freeze", "admin", "", `{}`); w.Code != http.StatusBadRequest {
			t.Fatalf("missing active accepted: %d %s", w.Code, w.Body)
		}
		if state, err := db.LoadFreeze(ctx); err != nil || !state.Active || state.Reason != "incident" || state.By.Name != "admin" {
			t.Fatalf("persisted switch = %+v, %v", state, err)
		}
		if state, err := client.SetFreeze(ctx, &pb.SetFreezeRequest{Active: &unfreeze}); err != nil || state.GetActive() {
			t.Fatalf("lift over typed gRPC: %+v, %v", state, err)
		}
		if state, err := db.LoadFreeze(ctx); err != nil || state.Active || state.Reason != "" {
			t.Fatalf("lift did not persist: %+v, %v", state, err)
		}
	})

	t.Run("target history", func(t *testing.T) {
		const ref = "checkout/dev/app"
		now := time.Now().UTC()
		must(t, db.SaveRollout(t.Context(), rollout.Rollout{ID: "original", TargetRef: ref,
			Phase: rollout.PhasePromoted, Strategy: rollout.StrategyRolling, Initiator: auth["admin"],
			CreatedAt: now, UpdatedAt: now}))
		got, err := client.ListTargetHistory(ctx, &pb.ListTargetHistoryRequest{TargetRef: ref})
		must(t, err)
		records := got.GetRecords()
		if len(records) != 1 || records[0].GetRolloutId() != "original" ||
			records[0].GetActor().GetId() != "admin" || !records[0].GetAt().AsTime().Equal(now) {
			t.Fatalf("target history = %v", got)
		}
		if _, err := client.ListTargetHistory(t.Context(), &pb.ListTargetHistoryRequest{TargetRef: ref}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("unauthenticated target history = %v", err)
		}
	})

	for _, tc := range []struct {
		method, path, token, body, code string
		status                          int
	}{
		{"GET", "/v1/projects/id/unknown", "", "", "UNAUTHORIZED", http.StatusUnauthorized},
		{"GET", "/v1/projects/id/unknown", "admin", "", "NOT_FOUND", http.StatusNotFound},
		{"GET", "/v1/projects/invalid", "admin", "", "INVALID_ARGUMENT", http.StatusBadRequest},
		{"GET", "/v1/projects?page_size=-1", "admin", "", "INVALID_ARGUMENT", http.StatusBadRequest},
		{"GET", "/v1/projects?page_token=a&page_token=b", "admin", "", "INVALID_ARGUMENT", http.StatusBadRequest},
		{"POST", "/v1/projects", "admin", `{"name":"example","idempotency_key":"other"}`, "INVALID_ARGUMENT", http.StatusBadRequest},
		{"PUT", "/v1/projects", "admin", "", "NOT_FOUND", http.StatusNotFound},
		{"POST", "/v1/projects", "agent", `{"name":"example"}`, "FORBIDDEN", http.StatusForbidden},
		{"POST", "/v1/projects", "admin", `{"name":"example","actor":"spoof"}`, "INVALID_ARGUMENT", http.StatusBadRequest},
	} {
		w := request(tc.method, tc.path, tc.token, "test", tc.body)
		var failure struct{ Code string }
		if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || w.Code != tc.status || failure.Code != tc.code {
			t.Errorf("%s %s => %d %s, want %d %s", tc.method, tc.path, w.Code, w.Body, tc.status, tc.code)
		}
	}
	w := request("POST", "/v1/projects", "admin", "project-key", `{"name":"example","description":"original"}`)
	var created struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusOK || created.ID == "" {
		t.Fatalf("create project: %d %s", w.Code, w.Body)
	}
	p, err := client.CreateProject(ctx, &pb.CreateProjectRequest{Name: "example", Description: "replay", IdempotencyKey: "project-key"})
	if err != nil || p.GetId() != created.ID || p.GetDescription() != "original" {
		t.Fatalf("replay project: %v %v", p, err)
	}
	_, err = client.CreateProject(ctx, &pb.CreateProjectRequest{Name: "different", IdempotencyKey: "project-key"})
	if got := reason(err); got != "CONFLICT" {
		t.Fatalf("reused key: %s (%v)", got, err)
	}
	_, err = client.ListProjects(t.Context(), &pb.ListProjectsRequest{})
	if got := reason(err); got != "UNAUTHORIZED" {
		t.Fatalf("unauthenticated: %s (%v)", got, err)
	}

	_, err = client.CreateProject(ctx, &pb.CreateProjectRequest{Name: "other"})
	must(t, err)
	projects, err := client.ListProjects(ctx, &pb.ListProjectsRequest{Page: &pb.PageRequest{PageSize: 1}})
	must(t, err)
	if len(projects.GetProjects()) != 1 || projects.GetNextPageToken() == "" {
		t.Fatalf("project page = %v", projects)
	}
	w = request("GET", "/v1/projects?page_size=1&page_token="+projects.GetNextPageToken(), "admin", "", "")
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"name":"other"`)) {
		t.Fatalf("project continuation = %d %s", w.Code, w.Body)
	}
	_, err = client.ListProjects(ctx, &pb.ListProjectsRequest{Page: &pb.PageRequest{PageSize: -1}})
	if reason(err) != "INVALID_ARGUMENT" {
		t.Fatalf("negative page size: %v", err)
	}

	if w := request("GET", "/v2/projects", "admin", "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("obsolete catalog route: %d %s", w.Code, w.Body)
	}
	if w := request("GET", "/healthz", "", "", ""); w.Code != http.StatusOK {
		t.Fatalf("health probe: %d %s", w.Code, w.Body)
	}
	if w := request("GET", "/v1/fleet?prefix=app", "admin", "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("superseded fleet HTTP route: %d %s", w.Code, w.Body)
	}
	if err := conn.Invoke(ctx, "/rollops.v1.RolloutService/FleetStatus", &pb.GetFleetStatusRequest{Filter: "app"},
		new(pb.GetFleetStatusResponse)); status.Code(err) != codes.Unimplemented {
		t.Fatalf("superseded fleet RPC: %v", err)
	}
}

func reason(err error) string {
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == "rollops.v1" {
			return info.Reason
		}
	}
	return ""
}
