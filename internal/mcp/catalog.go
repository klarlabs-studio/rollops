package mcp

import (
	"context"
	"encoding/json"
	"time"

	mcpserver "go.klarlabs.de/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
)

type environmentArgs struct {
	EnvironmentID string `json:"environment_id" jsonschema:"required"`
}

type pageArgs struct {
	PageSize  int32  `json:"page_size,omitempty" jsonschema:"min=0"`
	PageToken string `json:"page_token,omitempty" jsonschema:"opaque continuation from the preceding response"`
}

type projectPageArgs struct {
	ProjectID string `json:"project_id" jsonschema:"required"`
	PageSize  int32  `json:"page_size,omitempty" jsonschema:"min=0"`
	PageToken string `json:"page_token,omitempty" jsonschema:"opaque continuation from the preceding response"`
}

type createReleaseArgs struct {
	ProjectID      string                `json:"project_id" jsonschema:"required"`
	Version        string                `json:"version" jsonschema:"required"`
	Artifacts      []*pb.ReleaseArtifact `json:"artifacts" jsonschema:"required"`
	Source         *pb.Source            `json:"source" jsonschema:"required"`
	Provenance     *pb.DocumentRef       `json:"provenance,omitempty"`
	Labels         map[string]string     `json:"labels,omitempty"`
	Annotations    map[string]string     `json:"annotations,omitempty"`
	Database       *pb.DatabaseHooks     `json:"database,omitempty"`
	IdempotencyKey string                `json:"idempotency_key,omitempty"`
}

type planArgs struct {
	ReactivatesRetirementPlanID string     `json:"reactivates_retirement_plan_id,omitempty" jsonschema:"Completed retirement plan ID for reviewed reactivation"`
	EnvironmentID               string     `json:"environment_id" jsonschema:"required"`
	ReleaseID                   string     `json:"release_id" jsonschema:"required"`
	Strategy                    string     `json:"strategy" jsonschema:"required,enum=STRATEGY_RECREATE|STRATEGY_ROLLING|STRATEGY_CANARY|STRATEGY_BLUE_GREEN|STRATEGY_DIRECT"`
	IdempotencyKey              string     `json:"idempotency_key,omitempty"`
	AutomaticRollback           bool       `json:"automatic_rollback,omitempty"`
	ScheduledFor                *time.Time `json:"scheduled_for,omitempty" jsonschema:"RFC3339 future start time"`
}

type explainArgs struct {
	PlanID string `json:"plan_id" jsonschema:"required"`
}

type applyArgs struct {
	PlanID         string `json:"plan_id" jsonschema:"required"`
	PlanHash       string `json:"plan_hash" jsonschema:"required"`
	Detail         string `json:"detail,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type planRetirementArgs struct {
	DeploymentID     string `json:"deployment_id" jsonschema:"required"`
	SupersedesPlanID string `json:"supersedes_plan_id,omitempty"`
	IdempotencyKey   string `json:"idempotency_key,omitempty"`
}

type planRelinquishmentArgs struct {
	DeploymentID   string `json:"deployment_id" jsonschema:"required"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type executeRetirementArgs struct {
	PlanID   string `json:"plan_id" jsonschema:"required"`
	PlanHash string `json:"plan_hash" jsonschema:"required"`
}

type reviewPlanArgs struct {
	PlanID         string `json:"plan_id" jsonschema:"required"`
	PlanHash       string `json:"plan_hash" jsonschema:"required"`
	Granted        *bool  `json:"granted" jsonschema:"required"`
	Reason         string `json:"reason,omitempty" jsonschema:"required when denying a plan"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type deploymentArgs struct {
	DeploymentID string `json:"deployment_id" jsonschema:"required"`
}

type listDeploymentsArgs struct {
	EnvironmentID string `json:"environment_id" jsonschema:"required"`
	PageSize      int32  `json:"page_size,omitempty" jsonschema:"min=0"`
	PageToken     string `json:"page_token,omitempty" jsonschema:"opaque continuation from the preceding response"`
}

type fleetArgs struct {
	Filter    string `json:"filter" jsonschema:"required"`
	PageSize  int32  `json:"page_size,omitempty" jsonschema:"min=0"`
	PageToken string `json:"page_token,omitempty" jsonschema:"opaque continuation from the preceding response"`
}

type targetHistoryArgs struct {
	TargetRef string `json:"target_ref,omitempty" jsonschema:"exact target ref"`
	RolloutID string `json:"rollout_id,omitempty" jsonschema:"original rollout ID"`
	PageSize  int32  `json:"page_size,omitempty" jsonschema:"min=0"`
	PageToken string `json:"page_token,omitempty" jsonschema:"opaque continuation from the preceding response"`
}

type verifyArgs struct {
	DeploymentID   string `json:"deployment_id" jsonschema:"required"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type actionArgs struct {
	DeploymentID   string `json:"deployment_id" jsonschema:"required"`
	Reason         string `json:"reason,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type timelineArgs struct {
	DeploymentID string `json:"deployment_id,omitempty" jsonschema:"deployment ID, omit when using plan_id"`
	PlanID       string `json:"plan_id,omitempty" jsonschema:"plan ID, omit when using deployment_id"`
	PageSize     int32  `json:"page_size,omitempty" jsonschema:"min=0"`
	PageToken    string `json:"page_token,omitempty" jsonschema:"opaque continuation from the preceding response"`
}

type freezeArgs struct {
	Active *bool  `json:"active" jsonschema:"required"`
	Reason string `json:"reason,omitempty"`
}

type toolFailure struct {
	Code    string `json:"code" jsonschema:"required"`
	Message string `json:"message" jsonschema:"required"`
}

type typedToolOutput struct {
	Data        map[string]any `json:"data,omitempty"`
	Error       *toolFailure   `json:"error,omitempty"`
	NextActions []string       `json:"next_actions,omitempty"`
}

func registerCatalog(srv *mcpserver.Server, service *catalogapi.Service) {
	registerTypedTool(srv, "list_projects", "List catalog projects with pagination", service.ListProjects,
		func(a pageArgs) *pb.ListProjectsRequest {
			return &pb.ListProjectsRequest{Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "list_environments", "List a project's environments with pagination", service.ListEnvironments,
		func(a projectPageArgs) *pb.ListEnvironmentsRequest {
			return &pb.ListEnvironmentsRequest{ProjectId: a.ProjectID, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "inspect_environment", "Inspect an environment and its configuration keys", service.GetEnvironment,
		func(a environmentArgs) *pb.GetEnvironmentRequest {
			return &pb.GetEnvironmentRequest{Id: a.EnvironmentID}
		})
	registerTypedTool(srv, "list_artifacts", "List a project's registered artifacts with pagination", service.ListArtifacts,
		func(a projectPageArgs) *pb.ListArtifactsRequest {
			return &pb.ListArtifactsRequest{ProjectId: a.ProjectID, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "list_releases", "List a project's releases with pagination", service.ListReleases,
		func(a projectPageArgs) *pb.ListReleasesRequest {
			return &pb.ListReleasesRequest{ProjectId: a.ProjectID, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "create_release", "Create a release from existing artifact IDs and a source revision", service.CreateRelease,
		func(a createReleaseArgs) *pb.CreateReleaseRequest {
			return &pb.CreateReleaseRequest{ProjectId: a.ProjectID, Version: a.Version, Artifacts: a.Artifacts,
				Source: a.Source, Provenance: a.Provenance, Labels: a.Labels, Annotations: a.Annotations, IdempotencyKey: a.IdempotencyKey, Database: a.Database}
		})
	registerTypedTool(srv, "plan_deployment", "Store a deployment proposal and its policy decision without changing the target", service.CreatePlan,
		func(a planArgs) *pb.CreatePlanRequest {
			req := &pb.CreatePlanRequest{EnvironmentId: a.EnvironmentID, ReleaseId: a.ReleaseID,
				Strategy: pb.Strategy(pb.Strategy_value[a.Strategy]), IdempotencyKey: a.IdempotencyKey, AutomaticRollback: a.AutomaticRollback,
				ReactivatesRetirementPlanId: a.ReactivatesRetirementPlanID}
			if a.ScheduledFor != nil {
				req.ScheduledFor = timestamppb.New(*a.ScheduledFor)
			}
			return req
		})
	registerTypedTool(srv, "explain_plan", "Read the stored plan, its hash, risk, and policy requirements", service.GetPlan,
		func(a explainArgs) *pb.GetPlanRequest { return &pb.GetPlanRequest{Id: a.PlanID} })
	registerTypedTool(srv, "apply_plan", "Admit a deployment for the exact stored plan ID and hash", service.ApplyPlan,
		func(a applyArgs) *pb.ApplyPlanRequest {
			return &pb.ApplyPlanRequest{PlanId: a.PlanID, PlanHash: a.PlanHash, Detail: a.Detail, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "review_plan", "Record an authorized review decision for the exact saved plan and hash", service.ReviewPlan,
		func(a reviewPlanArgs) *pb.ReviewPlanRequest {
			return &pb.ReviewPlanRequest{PlanId: a.PlanID, PlanHash: a.PlanHash, Granted: a.Granted, Reason: a.Reason, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "plan_retirement", "Store a workload retirement plan with exact live resource identities", service.CreateRetirementPlan,
		func(a planRetirementArgs) *pb.CreateRetirementPlanRequest {
			return &pb.CreateRetirementPlanRequest{DeploymentId: a.DeploymentID, SupersedesPlanId: a.SupersedesPlanID, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "execute_retirement", "Execute or resume the exact independently approved retirement plan", service.ExecuteRetirement,
		func(a executeRetirementArgs) *pb.ExecuteRetirementRequest {
			return &pb.ExecuteRetirementRequest{PlanId: a.PlanID, PlanHash: a.PlanHash}
		})
	registerTypedTool(srv, "plan_relinquishment", "Store a plan that stops managing a promoted deployment's target and leaves it running; it needs a person's approval", service.CreateRelinquishmentPlan,
		func(a planRelinquishmentArgs) *pb.CreateRelinquishmentPlanRequest {
			return &pb.CreateRelinquishmentPlanRequest{DeploymentId: a.DeploymentID, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "execute_relinquishment", "Execute the exact independently approved relinquishment plan; nothing on the target changes", service.ExecuteRelinquishment,
		func(a executeRetirementArgs) *pb.ExecuteRelinquishmentRequest {
			return &pb.ExecuteRelinquishmentRequest{PlanId: a.PlanID, PlanHash: a.PlanHash}
		})
	registerTypedTool(srv, "get_retirement", "Read the pending or completed workload retirement receipt", service.GetRetirement,
		func(a explainArgs) *pb.GetRetirementRequest {
			return &pb.GetRetirementRequest{PlanId: a.PlanID}
		})
	registerTypedTool(srv, "get_deployment", "Read the current deployment status", service.GetDeployment,
		func(a deploymentArgs) *pb.GetDeploymentRequest { return &pb.GetDeploymentRequest{Id: a.DeploymentID} })
	registerTypedTool(srv, "list_deployments", "List deployment history for one environment with pagination", service.ListDeployments,
		func(a listDeploymentsArgs) *pb.ListDeploymentsRequest {
			return &pb.ListDeploymentsRequest{EnvironmentId: a.EnvironmentID, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "get_fleet_status", "Summarize the latest visible rollout per target for a rollout group", service.GetFleetStatus,
		func(a fleetArgs) *pb.GetFleetStatusRequest {
			return &pb.GetFleetStatusRequest{Filter: a.Filter, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "list_target_drift", "Read the recorded desired-versus-observed status for the fleet", service.ListTargetDrift,
		func(a pageArgs) *pb.ListTargetDriftRequest {
			return &pb.ListTargetDriftRequest{Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "list_recent_target_activity", "List recent saved deployment and rollout records across targets", service.ListRecentTargetActivity,
		func(a pageArgs) *pb.ListRecentTargetActivityRequest {
			return &pb.ListRecentTargetActivityRequest{Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "list_target_history", "Read authorized deployment transitions by target ref or original rollout ID", service.ListTargetHistory,
		func(a targetHistoryArgs) *pb.ListTargetHistoryRequest {
			return &pb.ListTargetHistoryRequest{TargetRef: a.TargetRef, RolloutId: a.RolloutID, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
	registerTypedTool(srv, "verify_deployment", "Run checks for the current deployment and record a verification run", service.VerifyDeployment,
		func(a verifyArgs) *pb.VerifyDeploymentRequest {
			return &pb.VerifyDeploymentRequest{DeploymentId: a.DeploymentID, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "promote_deployment", "Promote a deployment through the verification and policy gates", service.PromoteDeployment,
		func(a actionArgs) *pb.PromoteDeploymentRequest {
			return &pb.PromoteDeploymentRequest{DeploymentId: a.DeploymentID, Reason: a.Reason, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "rollback_deployment", "Restore the previous promoted deployment when rollback checks allow it", service.RollbackDeployment,
		func(a actionArgs) *pb.RollbackDeploymentRequest {
			return &pb.RollbackDeploymentRequest{DeploymentId: a.DeploymentID, Reason: a.Reason, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "cancel_deployment", "Stop further work on an eligible deployment and keep applied changes", service.CancelDeployment,
		func(a actionArgs) *pb.CancelDeploymentRequest {
			return &pb.CancelDeploymentRequest{DeploymentId: a.DeploymentID, Reason: a.Reason, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "pause_deployment", "Hold a running canary at its current step", service.PauseDeployment,
		func(a actionArgs) *pb.PauseDeploymentRequest {
			return &pb.PauseDeploymentRequest{DeploymentId: a.DeploymentID, Reason: a.Reason, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "resume_deployment", "Resume a held deployment and restart any current bake interval", service.ResumeDeployment,
		func(a actionArgs) *pb.ResumeDeploymentRequest {
			return &pb.ResumeDeploymentRequest{DeploymentId: a.DeploymentID, Reason: a.Reason, IdempotencyKey: a.IdempotencyKey}
		})
	registerTypedTool(srv, "set_freeze", "Engage or lift the emergency deployment freeze", service.SetFreeze,
		func(a freezeArgs) *pb.SetFreezeRequest {
			return &pb.SetFreezeRequest{Active: a.Active, Reason: a.Reason}
		})
	registerTypedTool(srv, "get_timeline", "Read recorded events for one deployment or plan with pagination", service.ListDeploymentEvents,
		func(a timelineArgs) *pb.ListDeploymentEventsRequest {
			return &pb.ListDeploymentEventsRequest{DeploymentId: a.DeploymentID, PlanId: a.PlanID, Page: &pb.PageRequest{PageSize: a.PageSize, PageToken: a.PageToken}}
		})
}

func registerTypedTool[A, Q any, R proto.Message](srv *mcpserver.Server, name, description string,
	call func(context.Context, Q) (R, error), request func(A) Q,
) {
	srv.Tool("rollops." + name).Description(description).OutputSchema(typedToolOutput{}).
		Handler(func(ctx context.Context, args A) (mcpserver.StructuredResult, error) {
			id, ok := identityFrom(ctx)
			if !ok {
				return typedFailure(catalogapi.ErrUnauthenticated), nil
			}
			response, err := call(catalogapi.WithCaller(ctx, id), request(args))
			if err != nil {
				return typedFailure(err), nil
			}
			data, err := typedData(response)
			if err != nil {
				return typedFailure(err), nil
			}
			return toolResult(map[string]any{"data": data}, false), nil
		})
}

func typedData(response proto.Message) (map[string]any, error) {
	body, err := (protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}).Marshal(response)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	if plan, ok := response.(*pb.Plan); ok {
		approval := false
		for _, requirement := range plan.GetPolicy().GetRequirements() {
			approval = approval || requirement.GetType() == pb.RequirementType_REQUIREMENT_TYPE_APPROVAL
		}
		data["approval_required"] = approval
	}
	return data, nil
}

func typedFailure(err error) mcpserver.StructuredResult {
	code, message := catalogapi.ErrorDetails(err)
	output := map[string]any{"error": toolFailure{Code: code, Message: message}}
	switch code {
	case "APPROVAL_REQUIRED":
		output["next_actions"] = []string{"request_plan_review"}
	case "PLAN_STALE":
		output["next_actions"] = []string{"create_new_plan"}
	}
	return toolResult(output, true)
}

func toolResult(payload map[string]any, failed bool) mcpserver.StructuredResult {
	text, err := json.Marshal(payload)
	if err != nil {
		return mcpserver.StructuredResult{IsError: true, Content: []mcpserver.Content{{Type: "text", Text: "The result could not be encoded."}}}
	}
	return mcpserver.StructuredResult{IsError: failed, StructuredContent: payload,
		Content: []mcpserver.Content{{Type: "text", Text: string(text)}}}
}
