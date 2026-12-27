package cli

import (
	"context"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
)

func (ops *TypedOperations) plan(ctx context.Context, command string, a commandArgs) (proto.Message, error) {
	if command == "plan" && len(a.position) > 0 && a.position[0] == "show" {
		if err := a.check(2, "plan show <plan-id>"); err != nil {
			return nil, err
		}
		return ops.getPlan(ctx, a.position[1])
	}
	usage := command + " <environment-id> --release <release-id> --strategy rolling|direct|canary|blue-green [--automatic-rollback true|false] [--scheduled-for <RFC3339>] [--reactivates-retirement <plan-id>]"
	if err := a.check(1, usage, "--release", "--strategy", "--automatic-rollback", "--scheduled-for", "--reactivates-retirement", "--idempotency-key"); err != nil {
		return nil, err
	}
	if _, err := identity.ParseEnvironmentID(a.position[0]); err != nil {
		return nil, invalid("an environment ID is required (for a config file use rollops migrate config)")
	}
	strategy := catalogStrategy(a.flags["--strategy"])
	if strategy == pb.Strategy_STRATEGY_UNSPECIFIED || a.flags["--release"] == "" {
		return nil, invalid("usage: rollops " + usage)
	}
	automatic := a.flags["--automatic-rollback"]
	if automatic != "" && automatic != "true" && automatic != "false" {
		return nil, invalid("--automatic-rollback must be true or false")
	}
	var scheduled *timestamppb.Timestamp
	if raw := a.flags["--scheduled-for"]; raw != "" {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, invalid("--scheduled-for must be an RFC3339 timestamp")
		}
		scheduled = timestamppb.New(at)
	}
	return invoke(ctx, ops, &pb.CreatePlanRequest{
		EnvironmentId: a.position[0], ReleaseId: a.flags["--release"], Strategy: strategy, IdempotencyKey: a.key(),
		AutomaticRollback: automatic == "true", ScheduledFor: scheduled,
		ReactivatesRetirementPlanId: a.flags["--reactivates-retirement"],
	}, pb.RollOpsServer.CreatePlan, pb.RollOpsClient.CreatePlan)
}

func catalogStrategy(strategy string) pb.Strategy {
	key := "STRATEGY_" + strings.ToUpper(strings.ReplaceAll(strategy, "-", "_"))
	return pb.Strategy(pb.Strategy_value[key])
}

func (ops *TypedOperations) getPlan(ctx context.Context, id string) (*pb.Plan, error) {
	return invoke(ctx, ops, &pb.GetPlanRequest{Id: id}, pb.RollOpsServer.GetPlan, pb.RollOpsClient.GetPlan)
}

func (ops *TypedOperations) review(ctx context.Context, a commandArgs) (proto.Message, error) {
	if err := a.check(1, "review <plan-id> --plan-hash <hash> --decision grant|deny", "--plan-hash", "--decision", "--reason", "--idempotency-key"); err != nil {
		return nil, err
	}
	decision, hash, reason := a.flags["--decision"], a.flags["--plan-hash"], a.flags["--reason"]
	if hash == "" || decision != "grant" && decision != "deny" || decision == "deny" && reason == "" {
		return nil, invalid("review requires --plan-hash and --decision grant|deny; denial requires --reason")
	}
	granted := decision == "grant"
	return invoke(ctx, ops, &pb.ReviewPlanRequest{PlanId: a.position[0], PlanHash: hash, Granted: &granted, Reason: reason,
		IdempotencyKey: a.key()}, pb.RollOpsServer.ReviewPlan, pb.RollOpsClient.ReviewPlan)
}

func (ops *TypedOperations) retirement(ctx context.Context, a commandArgs) (proto.Message, error) {
	if len(a.position) != 2 {
		return nil, invalid("usage: rollops retire plan|apply|status <id>")
	}
	action, id := a.position[0], a.position[1]
	switch action {
	case "plan":
		if err := a.check(2, "retire plan <deployment-id> [--supersedes <plan-id>]", "--supersedes", "--idempotency-key"); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, &pb.CreateRetirementPlanRequest{
			DeploymentId: id, SupersedesPlanId: a.flags["--supersedes"], IdempotencyKey: a.key(),
		}, pb.RollOpsServer.CreateRetirementPlan, pb.RollOpsClient.CreateRetirementPlan)
	case "apply":
		const usage = "retire apply <plan-id> --plan-hash <hash>"
		if err := a.check(2, usage, "--plan-hash"); err != nil {
			return nil, err
		}
		hash := a.flags["--plan-hash"]
		if hash == "" {
			return nil, invalid("usage: rollops " + usage)
		}
		return invoke(ctx, ops, &pb.ExecuteRetirementRequest{PlanId: id, PlanHash: hash},
			pb.RollOpsServer.ExecuteRetirement, pb.RollOpsClient.ExecuteRetirement)
	case "status":
		if err := a.check(2, "retire status <plan-id>"); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, &pb.GetRetirementRequest{PlanId: id}, pb.RollOpsServer.GetRetirement, pb.RollOpsClient.GetRetirement)
	default:
		return nil, invalid("usage: rollops retire plan|apply|status <id>")
	}
}

// relinquishment ends management of a target and leaves it as it is (#417).
// It is a command of its own, never a flag on retire, so an older server
// can only refuse it, never retire instead. Its receipt is read like a
// retirement's.
func (ops *TypedOperations) relinquishment(ctx context.Context, a commandArgs) (proto.Message, error) {
	const usage = "usage: rollops relinquish plan|apply|status <id>"
	if len(a.position) != 2 {
		return nil, invalid(usage)
	}
	action, id := a.position[0], a.position[1]
	switch action {
	case "plan":
		if err := a.check(2, "relinquish plan <deployment-id>", "--idempotency-key"); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, &pb.CreateRelinquishmentPlanRequest{DeploymentId: id, IdempotencyKey: a.key()},
			pb.RollOpsServer.CreateRelinquishmentPlan, pb.RollOpsClient.CreateRelinquishmentPlan)
	case "apply":
		const apply = "relinquish apply <plan-id> --plan-hash <hash>"
		if err := a.check(2, apply, "--plan-hash"); err != nil {
			return nil, err
		}
		hash := a.flags["--plan-hash"]
		if hash == "" {
			return nil, invalid("usage: rollops " + apply)
		}
		return invoke(ctx, ops, &pb.ExecuteRelinquishmentRequest{PlanId: id, PlanHash: hash},
			pb.RollOpsServer.ExecuteRelinquishment, pb.RollOpsClient.ExecuteRelinquishment)
	case "status":
		if err := a.check(2, "relinquish status <plan-id>"); err != nil {
			return nil, err
		}
		return invoke(ctx, ops, &pb.GetRetirementRequest{PlanId: id}, pb.RollOpsServer.GetRetirement, pb.RollOpsClient.GetRetirement)
	default:
		return nil, invalid(usage)
	}
}

func (ops *TypedOperations) deploy(ctx context.Context, a commandArgs) (proto.Message, error) {
	usage := "deploy [environment-id] --plan-id <id> --plan-hash <hash>"
	if len(a.position) > 1 {
		return nil, invalid("usage: rollops " + usage)
	}
	if err := a.check(len(a.position), usage, "--plan-id", "--plan-hash", "--detail", "--idempotency-key", "--database-hook-ended"); err != nil {
		return nil, err
	}
	hookEnded, hookRun, err := databaseHookEnded(a, a.flags["--detail"], "--detail")
	if err != nil {
		return nil, err
	}
	id, hash := a.flags["--plan-id"], a.flags["--plan-hash"]
	if id == "" || hash == "" {
		return nil, invalid("usage: rollops " + usage)
	}
	if len(a.position) == 1 {
		p, err := ops.getPlan(ctx, id)
		if err != nil {
			return nil, err
		}
		if p.GetEnvironmentId() != a.position[0] {
			return nil, invalid("the stored plan belongs to a different environment")
		}
	}
	d, err := invoke(ctx, ops, &pb.ApplyPlanRequest{PlanId: id, PlanHash: hash, Detail: a.flags["--detail"], IdempotencyKey: a.key(),
		ConfirmDatabaseHookEnded: hookEnded, DatabaseHookRunId: hookRun},
		pb.RollOpsServer.ApplyPlan, pb.RollOpsClient.ApplyPlan)
	if err != nil {
		return nil, err
	}
	if d.GetStatus() == pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED && d.GetTrigger().GetType() == pb.TriggerType_TRIGGER_TYPE_SCHEDULE {
		return d, nil
	}
	return ops.waitForApply(ctx, d)
}

func (ops *TypedOperations) waitForApply(ctx context.Context, d *pb.Deployment) (*pb.Deployment, error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for d.GetStatus() == pb.DeploymentStatus_DEPLOYMENT_STATUS_APPLYING ||
		d.GetStatus() == pb.DeploymentStatus_DEPLOYMENT_STATUS_QUEUED {
		select {
		case <-ctx.Done():
			return nil, &commandError{Code: "WAIT_INTERRUPTED", Message: "deployment was admitted; use rollops status to check its state", ResourceID: d.GetId()}
		case <-tick.C:
			current, err := ops.getDeployment(ctx, d.GetId())
			if err != nil {
				problem := publicError(err)
				problem.ResourceID = d.GetId()
				return nil, problem
			}
			d = current
		}
	}
	switch d.GetStatus() {
	case pb.DeploymentStatus_DEPLOYMENT_STATUS_FAILED,
		pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLING_BACK,
		pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLED_BACK:
		return nil, &commandError{Code: "EXECUTION_FAILED", Message: "deployment failed. Inspect its timeline.", ResourceID: d.GetId()}
	}
	return d, nil
}

func (ops *TypedOperations) getDeployment(ctx context.Context, id string) (*pb.Deployment, error) {
	return invoke(ctx, ops, &pb.GetDeploymentRequest{Id: id}, pb.RollOpsServer.GetDeployment, pb.RollOpsClient.GetDeployment)
}

func (ops *TypedOperations) deployment(ctx context.Context, command string, a commandArgs) (proto.Message, error) {
	var flags []string
	if command != "status" {
		flags = append(flags, "--idempotency-key")
	}
	if command == "promote" || command == "rollback" || command == "cancel" || command == "pause" || command == "resume" {
		flags = append(flags, "--reason")
	}
	if command == "promote" || command == "rollback" {
		flags = append(flags, "--database-hook-ended")
	}
	if err := a.check(1, command+" <deployment-id>", flags...); err != nil {
		return nil, err
	}
	id := a.position[0]
	if command == "rollback" {
		if _, err := identity.ParseEnvironmentID(id); err == nil {
			latest, err := ops.latestDeployment(ctx, id)
			if err != nil {
				return nil, err
			}
			id = latest.GetId()
		}
	}
	if _, err := identity.ParseDeploymentID(id); err != nil {
		return nil, invalid("a typed deployment ID is required (for a saved rollout ID use rollops target-history --rollout-id)")
	}
	reason, key := a.flags["--reason"], a.key()
	hookEnded, hookRun, err := databaseHookEnded(a, reason, "--reason")
	if err != nil {
		return nil, err
	}
	switch command {
	case "status":
		return ops.getDeployment(ctx, id)
	case "verify":
		res, err := invoke(ctx, ops, &pb.VerifyDeploymentRequest{DeploymentId: id, IdempotencyKey: key}, pb.RollOpsServer.VerifyDeployment, pb.RollOpsClient.VerifyDeployment)
		if err == nil && res.GetRun().GetVerdict() != pb.Verdict_VERDICT_PASS {
			return nil, &commandError{Code: "VERIFICATION_FAILED", Message: "deployment checks did not pass", ResourceID: res.GetRun().GetId()}
		}
		return res, err
	case "promote":
		return invoke(ctx, ops, &pb.PromoteDeploymentRequest{DeploymentId: id, Reason: reason, IdempotencyKey: key, ConfirmDatabaseHookEnded: hookEnded, DatabaseHookRunId: hookRun},
			pb.RollOpsServer.PromoteDeployment, pb.RollOpsClient.PromoteDeployment)
	case "rollback":
		return invoke(ctx, ops, &pb.RollbackDeploymentRequest{DeploymentId: id, Reason: reason, IdempotencyKey: key, ConfirmDatabaseHookEnded: hookEnded, DatabaseHookRunId: hookRun},
			pb.RollOpsServer.RollbackDeployment, pb.RollOpsClient.RollbackDeployment)
	case "pause":
		return invoke(ctx, ops, &pb.PauseDeploymentRequest{DeploymentId: id, Reason: reason, IdempotencyKey: key},
			pb.RollOpsServer.PauseDeployment, pb.RollOpsClient.PauseDeployment)
	case "resume":
		d, err := invoke(ctx, ops, &pb.ResumeDeploymentRequest{DeploymentId: id, Reason: reason, IdempotencyKey: key},
			pb.RollOpsServer.ResumeDeployment, pb.RollOpsClient.ResumeDeployment)
		if err != nil {
			return nil, err
		}
		return ops.waitForApply(ctx, d)
	default:
		return invoke(ctx, ops, &pb.CancelDeploymentRequest{DeploymentId: id, Reason: reason, IdempotencyKey: key},
			pb.RollOpsServer.CancelDeployment, pb.RollOpsClient.CancelDeployment)
	}
}

func (ops *TypedOperations) history(ctx context.Context, command string, a commandArgs) (proto.Message, error) {
	if command == "target-history" {
		return ops.targetHistory(ctx, a)
	}
	if command == "target-drift" || command == "recent-target-activity" {
		if err := a.check(0, command, "--page-size", "--page-token"); err != nil {
			return nil, err
		}
		page, err := a.page()
		if err != nil {
			return nil, err
		}
		if command == "recent-target-activity" {
			return invoke(ctx, ops, &pb.ListRecentTargetActivityRequest{Page: page},
				pb.RollOpsServer.ListRecentTargetActivity, pb.RollOpsClient.ListRecentTargetActivity)
		}
		return invoke(ctx, ops, &pb.ListTargetDriftRequest{Page: page},
			pb.RollOpsServer.ListTargetDrift, pb.RollOpsClient.ListTargetDrift)
	}
	object := "<environment-id>"
	if command == "fleet" {
		object = "<group>"
	}
	if command == "timeline" {
		object = "<deployment-id|plan-id>"
	}
	if err := a.check(1, command+" "+object, "--page-size", "--page-token"); err != nil {
		return nil, err
	}
	page, err := a.page()
	if err != nil {
		return nil, err
	}
	if command == "timeline" {
		id := a.position[0]
		req := &pb.ListDeploymentEventsRequest{DeploymentId: id, Page: page}
		if _, err := identity.ParsePlanID(id); err == nil {
			req.PlanId, req.DeploymentId = id, ""
		}
		return invoke(ctx, ops, req,
			pb.RollOpsServer.ListDeploymentEvents, pb.RollOpsClient.ListDeploymentEvents)
	}
	if command == "fleet" {
		return invoke(ctx, ops, &pb.GetFleetStatusRequest{Filter: a.position[0], Page: page},
			pb.RollOpsServer.GetFleetStatus, pb.RollOpsClient.GetFleetStatus)
	}
	return ops.listDeployments(ctx, a.position[0], page)
}

func (ops *TypedOperations) targetHistory(ctx context.Context, a commandArgs) (proto.Message, error) {
	id := a.flags["--rollout-id"]
	count := 1
	if id != "" && len(a.position) == 0 {
		count = 0
	}
	if err := a.check(count, "target-history <target-ref> or target-history --rollout-id <id>", "--rollout-id", "--page-size", "--page-token"); err != nil {
		return nil, err
	}
	page, err := a.page()
	if err != nil {
		return nil, err
	}
	req := &pb.ListTargetHistoryRequest{RolloutId: id, Page: page}
	if count == 1 {
		req.TargetRef = a.position[0]
	}
	return invoke(ctx, ops, req, pb.RollOpsServer.ListTargetHistory, pb.RollOpsClient.ListTargetHistory)
}

func (ops *TypedOperations) listDeployments(ctx context.Context, environment string, page *pb.PageRequest) (*pb.ListDeploymentsResponse, error) {
	return invoke(ctx, ops, &pb.ListDeploymentsRequest{EnvironmentId: environment, Page: page}, pb.RollOpsServer.ListDeployments, pb.RollOpsClient.ListDeployments)
}

func (ops *TypedOperations) latestDeployment(ctx context.Context, environment string) (*pb.Deployment, error) {
	var latest *pb.Deployment
	page := &pb.PageRequest{PageSize: 500}
	for {
		res, err := ops.listDeployments(ctx, environment, page)
		if err != nil {
			return nil, err
		}
		for _, d := range res.GetDeployments() {
			if latest == nil || d.GetCreatedAt().AsTime().After(latest.GetCreatedAt().AsTime()) ||
				d.GetCreatedAt().AsTime().Equal(latest.GetCreatedAt().AsTime()) && d.GetId() > latest.GetId() {
				latest = d
			}
		}
		page.PageToken = res.GetNextPageToken()
		if page.PageToken == "" {
			break
		}
	}
	if latest == nil {
		return nil, &commandError{Code: "NOT_FOUND", Message: "the environment has no visible deployments"}
	}
	return latest, nil
}

// databaseHookEnded reads --database-hook-ended: a person confirms that a
// reviewed database hook nobody saw return has ended (#423, #428). The value
// is true, false, or the run id that DATABASE_HOOK_RUNNING named, which
// confirms exactly that run (#430). It needs a reason, given with reasonFlag.
func databaseHookEnded(a commandArgs, reason, reasonFlag string) (confirmed bool, runID string, err error) {
	value, set := a.flags["--database-hook-ended"]
	if !set {
		return false, "", nil
	}
	if engine.ValidHookRunID(value) {
		confirmed, runID = true, value
	} else if confirmed, err = strconv.ParseBool(value); err != nil {
		return false, "", invalid("--database-hook-ended must be true, false, or the run id the refusal named")
	}
	if confirmed && strings.TrimSpace(reason) == "" {
		return false, "", invalid("--database-hook-ended needs " + reasonFlag + ": say how you know the hook has ended")
	}
	return confirmed, runID, nil
}
