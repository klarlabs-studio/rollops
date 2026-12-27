package catalog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/rollout"
)

// HTTP serves the catalog resources alongside the other daemon routes.
// Catalog requests are authenticated even when the path or method is unknown.
func (s *Service) HTTP(fallback http.Handler, identify func(*http.Request) (rollout.Identity, bool)) http.Handler {
	routes := newRouteTable()
	routes.add("POST", "/v1/freeze", "", endpoint(http.StatusOK, s.SetFreeze, func(*http.Request, *pb.SetFreezeRequest) error { return nil }))
	routes.add("GET", "/v1/projects", "", endpoint(http.StatusOK, s.ListProjects, func(r *http.Request, p *pb.ListProjectsRequest) error {
		return queryPage(r, &p.Page)
	}))
	routes.add("POST", "/v1/projects", "", endpoint(http.StatusOK, s.CreateProject, func(r *http.Request, p *pb.CreateProjectRequest) error {
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("GET", "/v1/projects/{id}", "", endpoint(http.StatusOK, s.GetProject, func(r *http.Request, p *pb.GetProjectRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.add("GET", "/v1/projects/{id}/environments", "", endpoint(http.StatusOK, s.ListEnvironments, func(r *http.Request, p *pb.ListEnvironmentsRequest) error {
		p.ProjectId = r.PathValue("id")
		return queryPage(r, &p.Page)
	}))
	routes.add("POST", "/v1/projects/{id}/environments", "", endpoint(http.StatusOK, s.CreateEnvironment, func(r *http.Request, p *pb.CreateEnvironmentRequest) error {
		if err := bind(&p.ProjectId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("GET", "/v1/projects/{id}/artifacts", "", endpoint(http.StatusOK, s.ListArtifacts, func(r *http.Request, p *pb.ListArtifactsRequest) error {
		p.ProjectId = r.PathValue("id")
		return queryPage(r, &p.Page)
	}))
	routes.add("POST", "/v1/projects/{id}/artifacts", "", endpoint(http.StatusOK, s.RegisterArtifact, func(r *http.Request, p *pb.RegisterArtifactRequest) error {
		if err := bind(&p.ProjectId, r.PathValue("id")); err != nil {
			return err
		}
		return nil
	}))
	routes.add("GET", "/v1/projects/{id}/releases", "", endpoint(http.StatusOK, s.ListReleases, func(r *http.Request, p *pb.ListReleasesRequest) error {
		p.ProjectId = r.PathValue("id")
		return queryPage(r, &p.Page)
	}))
	routes.add("POST", "/v1/projects/{id}/releases", "", endpoint(http.StatusOK, s.CreateRelease, func(r *http.Request, p *pb.CreateReleaseRequest) error {
		if err := bind(&p.ProjectId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("GET", "/v1/environments/{id}", "", endpoint(http.StatusOK, s.GetEnvironment, func(r *http.Request, p *pb.GetEnvironmentRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.add("POST", "/v1/environments/{id}/deployments:plan", "", endpoint(http.StatusOK, s.CreatePlan, func(r *http.Request, p *pb.CreatePlanRequest) error {
		if err := bind(&p.EnvironmentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("GET", "/v1/environments/{id}/deployments", "", endpoint(http.StatusOK, s.ListDeployments, func(r *http.Request, p *pb.ListDeploymentsRequest) error {
		p.EnvironmentId = r.PathValue("id")
		return queryPage(r, &p.Page)
	}))
	routes.add("GET", "/v1/target-groups", "", endpoint(http.StatusOK, s.GetFleetStatus, func(r *http.Request, p *pb.GetFleetStatusRequest) error {
		p.Filter = r.URL.Query().Get("filter")
		return queryPage(r, &p.Page)
	}))
	routes.add("GET", "/v1/target-drift", "", endpoint(http.StatusOK, s.ListTargetDrift, func(r *http.Request, p *pb.ListTargetDriftRequest) error {
		return queryPage(r, &p.Page)
	}))
	routes.add("GET", "/v1/targets/{ref}/history", "", endpoint(http.StatusOK, s.ListTargetHistory, func(r *http.Request, p *pb.ListTargetHistoryRequest) error {
		p.TargetRef = r.PathValue("ref")
		p.RolloutId = r.URL.Query().Get("rollout_id")
		return queryPage(r, &p.Page)
	}))
	routes.add("GET", "/v1/recent-target-activity", "", endpoint(http.StatusOK, s.ListRecentTargetActivity, func(r *http.Request, p *pb.ListRecentTargetActivityRequest) error {
		return queryPage(r, &p.Page)
	}))
	routes.add("GET", "/v1/target-history", "", endpoint(http.StatusOK, s.ListTargetHistory, func(r *http.Request, p *pb.ListTargetHistoryRequest) error {
		p.TargetRef = r.URL.Query().Get("target_ref")
		p.RolloutId = r.URL.Query().Get("rollout_id")
		return queryPage(r, &p.Page)
	}))
	routes.add("GET", "/v1/artifacts/{id}", "", endpoint(http.StatusOK, s.GetArtifact, func(r *http.Request, p *pb.GetArtifactRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.add("GET", "/v1/releases/{id}", "", endpoint(http.StatusOK, s.GetRelease, func(r *http.Request, p *pb.GetReleaseRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.add("GET", "/v1/deployment-plans/{id}", "", endpoint(http.StatusOK, s.GetPlan, func(r *http.Request, p *pb.GetPlanRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.add("GET", "/v1/deployment-plans/{id}/events", "", endpoint(http.StatusOK, s.ListDeploymentEvents, func(r *http.Request, p *pb.ListDeploymentEventsRequest) error {
		p.PlanId = r.PathValue("id")
		return queryPage(r, &p.Page)
	}))
	routes.add("POST", "/v1/deployment-plans/{command}", "apply", endpoint(http.StatusAccepted, s.ApplyPlan, func(r *http.Request, p *pb.ApplyPlanRequest) error {
		if err := bind(&p.PlanId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployment-plans/{command}", "review", endpoint(http.StatusOK, s.ReviewPlan, func(r *http.Request, p *pb.ReviewPlanRequest) error {
		if err := bind(&p.PlanId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployments/{command}", "plan-retirement", endpoint(http.StatusCreated, s.CreateRetirementPlan, func(r *http.Request, p *pb.CreateRetirementPlanRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployment-plans/{command}", "retire", endpoint(http.StatusOK, s.ExecuteRetirement, func(r *http.Request, p *pb.ExecuteRetirementRequest) error {
		return bind(&p.PlanId, r.PathValue("id"))
	}))
	routes.add("POST", "/v1/deployments/{command}", "plan-relinquishment", endpoint(http.StatusCreated, s.CreateRelinquishmentPlan, func(r *http.Request, p *pb.CreateRelinquishmentPlanRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployment-plans/{command}", "relinquish", endpoint(http.StatusOK, s.ExecuteRelinquishment, func(r *http.Request, p *pb.ExecuteRelinquishmentRequest) error {
		return bind(&p.PlanId, r.PathValue("id"))
	}))
	routes.add("GET", "/v1/deployment-plans/{id}/retirement", "", endpoint(http.StatusOK, s.GetRetirement, func(r *http.Request, p *pb.GetRetirementRequest) error {
		p.PlanId = r.PathValue("id")
		return nil
	}))
	routes.add("GET", "/v1/deployments/{id}", "", endpoint(http.StatusOK, s.GetDeployment, func(r *http.Request, p *pb.GetDeploymentRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.add("GET", "/v1/deployments/{id}/events", "", endpoint(http.StatusOK, s.ListDeploymentEvents, func(r *http.Request, p *pb.ListDeploymentEventsRequest) error {
		p.DeploymentId = r.PathValue("id")
		return queryPage(r, &p.Page)
	}))
	routes.add("POST", "/v1/deployments/{command}", "verify", endpoint(http.StatusOK, s.VerifyDeployment, func(r *http.Request, p *pb.VerifyDeploymentRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployments/{command}", "promote", endpoint(http.StatusOK, s.PromoteDeployment, func(r *http.Request, p *pb.PromoteDeploymentRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployments/{command}", "rollback", endpoint(http.StatusOK, s.RollbackDeployment, func(r *http.Request, p *pb.RollbackDeploymentRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployments/{command}", "cancel", endpoint(http.StatusOK, s.CancelDeployment, func(r *http.Request, p *pb.CancelDeploymentRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployments/{command}", "pause", endpoint(http.StatusOK, s.PauseDeployment, func(r *http.Request, p *pb.PauseDeploymentRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("POST", "/v1/deployments/{command}", "resume", endpoint(http.StatusOK, s.ResumeDeployment, func(r *http.Request, p *pb.ResumeDeploymentRequest) error {
		if err := bind(&p.DeploymentId, r.PathValue("id")); err != nil {
			return err
		}
		return requestKey(r, &p.IdempotencyKey)
	}))
	routes.add("GET", "/v1/verification-runs/{id}", "", endpoint(http.StatusOK, s.GetVerificationRun, func(r *http.Request, p *pb.GetVerificationRunRequest) error {
		p.Id = r.PathValue("id")
		return nil
	}))
	routes.install()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resource, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
		if _, ok := routes.resources[resource]; !ok {
			fallback.ServeHTTP(w, r)
			return
		}
		who, ok := identify(r)
		if !ok || principal(who).Validate() != nil {
			writeFailure(w, unauthorized())
			return
		}
		routes.mux.ServeHTTP(w, r.WithContext(WithCaller(r.Context(), who)))
	})
}

type httpEndpoint func(http.ResponseWriter, *http.Request) error
type routeTable struct {
	mux       *http.ServeMux
	resources map[string]struct{}
	byPath    map[string]map[routeKey]httpEndpoint
}

type routeKey struct{ method, command string }

func newRouteTable() *routeTable {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeFailure(w, classify(errRoute)) })
	return &routeTable{mux: mux, byPath: make(map[string]map[routeKey]httpEndpoint), resources: make(map[string]struct{})}
}

func (t *routeTable) add(method, path, command string, handler httpEndpoint) {
	resource, _, _ := strings.Cut(strings.TrimPrefix(path, "/v1/"), "/")
	t.resources[resource] = struct{}{}
	// GET for a resource and POST for its custom verbs share the segment.
	if path == "/v1/deployment-plans/{id}" || path == "/v1/deployments/{id}" {
		path = strings.ReplaceAll(path, "{id}", "{command}")
	}
	if t.byPath[path] == nil {
		t.byPath[path] = make(map[routeKey]httpEndpoint)
	}
	t.byPath[path][routeKey{method, command}] = handler
}

func (t *routeTable) install() {
	for path, endpoints := range t.byPath {
		t.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			id, command, cut := strings.Cut(r.PathValue("command"), ":")
			if id != "" {
				r.SetPathValue("id", id)
			}
			handler := endpoints[routeKey{r.Method, command}]
			if handler == nil || cut && (id == "" || command == "") {
				writeFailure(w, classify(errRoute))
				return
			}
			if err := handler(w, r); err != nil {
				writeFailure(w, classify(err))
			}
		})
	}
}

type requestMessage[T any] interface {
	*T
	proto.Message
}

func endpoint[T any, M requestMessage[T], R proto.Message](statusCode int,
	call func(context.Context, M) (R, error), bindRequest func(*http.Request, M) error,
) httpEndpoint {
	return func(w http.ResponseWriter, r *http.Request) error {
		req := M(new(T))
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				return errInvalid
			}
			if len(strings.TrimSpace(string(body))) != 0 && protojson.Unmarshal(body, req) != nil {
				return errInvalid
			}
		}
		if err := bindRequest(r, req); err != nil {
			return err
		}
		response, err := call(r.Context(), req)
		if err != nil {
			return err
		}
		data, err := (protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}).Marshal(response)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		_, _ = w.Write(data)
		return nil
	}
}

func bind(field *string, value string) error {
	if *field != "" && *field != value {
		return errInvalid
	}
	*field = value
	return nil
}

func requestKey(r *http.Request, field *string) error {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) > 1 {
		return errInvalid
	}
	if len(keys) == 1 {
		return bind(field, keys[0])
	}
	return nil
}

func queryPage(r *http.Request, out **pb.PageRequest) error {
	values := r.URL.Query()
	if len(values["page_size"]) > 1 || len(values["page_token"]) > 1 {
		return errInvalid
	}
	p := &pb.PageRequest{PageToken: values.Get("page_token")}
	if raw := values.Get("page_size"); raw != "" {
		size, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || size < 0 {
			return errInvalid
		}
		p.PageSize = int32(size)
	}
	*out = p
	return nil
}

func writeFailure(w http.ResponseWriter, f failure) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.http)
	_ = json.NewEncoder(w).Encode(f)
}
