package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/api/catalog/page"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
)

func (s *Service) targetAuthorization(ctx context.Context, perm security.Permission) func(config.Target) error {
	return func(t config.Target) error {
		return s.permit(ctx, perm, security.Scope{Env: t.Env, TargetRef: t.Ref})
	}
}

func environmentScope(e environment.Environment) security.Scope {
	if len(e.Targets) != 1 {
		return security.Scope{}
	}
	ref, _ := e.Targets[0].Config["ref"].Resolve(nil)
	return security.Scope{Env: deploy.EnvironmentStage(e), TargetRef: ref}
}

func (s *Service) planScope(ctx context.Context, p plan.DeploymentPlan, ref string) (security.Scope, error) {
	e, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return security.Scope{}, err
	}
	if e.Revision != p.BaseRevision {
		// Current bindings cannot confer access to a deployment admitted by a
		// previous revision. A grant on the recorded target still applies.
		return security.Scope{TargetRef: ref}, nil
	}
	scope := environmentScope(e)
	if ref != "" {
		scope.TargetRef = ref
	}
	return scope, nil
}

func (s *Service) CreatePlan(ctx context.Context, req *pb.CreatePlanRequest) (*pb.Plan, error) {
	e, err := parseID(req.GetEnvironmentId(), identity.ParseEnvironmentID)
	if err != nil {
		return nil, err
	}
	r, err := parseID(req.GetReleaseId(), identity.ParseReleaseID)
	if err != nil {
		return nil, err
	}
	strategy, ok := strategies[req.GetStrategy()]
	if !ok {
		return nil, errInvalid
	}
	env, err := s.repos.Environments().Get(ctx, e)
	if err != nil {
		return nil, err
	}
	if err := s.permit(ctx, security.PermPlan, environmentScope(env)); err != nil {
		return nil, err
	}
	fingerprintParts := []string{string(e), string(r), string(strategy)}
	var retirementID identity.PlanID
	if raw := req.GetReactivatesRetirementPlanId(); raw != "" {
		retirementID, err = parseID(raw, identity.ParsePlanID)
		if err != nil {
			return nil, err
		}
		fingerprintParts = append(fingerprintParts, "reactivates-retirement", string(retirementID))
	}
	var scheduledFor time.Time
	if at := req.GetScheduledFor(); at != nil {
		if at.CheckValid() != nil {
			return nil, errInvalid
		}
		scheduledFor = at.AsTime()
		if scheduledFor.IsZero() {
			return nil, errInvalid
		}
		fingerprintParts = append(fingerprintParts, "scheduled-for", scheduledFor.Format(time.RFC3339Nano))
	}
	if req.GetAutomaticRollback() {
		if err := s.permit(ctx, security.PermRollback, environmentScope(env)); err != nil {
			return nil, err
		}
		fingerprintParts = append(fingerprintParts, "automatic-rollback")
	}
	return replay(ctx, s, "CreatePlan", req.GetIdempotencyKey(), fingerprint(fingerprintParts...), false,
		func(ctx context.Context) (keyedResult[*pb.Plan], error) {
			p, err := s.deploy.PlanDeploymentAuthorized(ctx, deploy.PlanCommand{
				EnvironmentID: e, ReleaseID: r, Strategy: strategy, AutomaticRollback: req.GetAutomaticRollback(), Actor: principal(caller(ctx)), Lifetime: 30 * time.Minute, ScheduledFor: scheduledFor, ReactivatesRetirement: retirementID,
			}, func(t config.Target) error {
				if err := s.targetAuthorization(ctx, security.PermPlan)(t); err != nil {
					return err
				}
				if retirementID != "" {
					if err := s.targetAuthorization(ctx, security.PermRetire)(t); err != nil {
						return err
					}
				}
				if req.GetAutomaticRollback() {
					return s.targetAuthorization(ctx, security.PermRollback)(t)
				}
				return nil
			}, nil)
			return keyedResult[*pb.Plan]{string(p.ID), planView(p)}, err
		}, func(ctx context.Context, id string) (*pb.Plan, error) {
			p, err := s.authorizedPlan(ctx, identity.PlanID(id), security.PermPlan)
			if err == nil && retirementID != "" {
				_, err = s.authorizedPlan(ctx, p.ID, security.PermRetire)
			}
			return planView(p), err
		})
}

func (s *Service) authorizedPlan(ctx context.Context, id identity.PlanID, perm security.Permission) (plan.DeploymentPlan, error) {
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return p, err
	}
	scope, err := s.planScope(ctx, p, "")
	if err != nil {
		return p, err
	}
	return p, s.permit(ctx, perm, scope)
}

func (s *Service) GetPlan(ctx context.Context, req *pb.GetPlanRequest) (*pb.Plan, error) {
	id, err := parseID(req.GetId(), identity.ParsePlanID)
	if err != nil {
		return nil, err
	}
	p, err := s.authorizedPlan(ctx, id, security.PermStatus)
	return planView(p), err
}

func (s *Service) ApplyPlan(ctx context.Context, req *pb.ApplyPlanRequest) (*pb.Deployment, error) {
	id, err := parseID(req.GetPlanId(), identity.ParsePlanID)
	if err != nil {
		return nil, err
	}
	hash, err := parseDigest(req.GetPlanHash())
	if err != nil {
		return nil, err
	}
	p, err := s.authorizedPlan(ctx, id, security.PermApply)
	if err != nil {
		return nil, err
	}
	if hash != p.Hash {
		return nil, plan.ErrPlanStale
	}
	if p.ReactivatesRetirement() != "" {
		if _, err := s.authorizedPlan(ctx, id, security.PermRetire); err != nil {
			return nil, err
		}
	}
	// The detail is the reason of a confirmation that a hook ended (#428).
	detail, err := hookEndedReason(ctx, req.GetDetail(), req.GetConfirmDatabaseHookEnded(), req.GetDatabaseHookRunId(), security.PermApply)
	if err != nil {
		return nil, err
	}
	if !p.ScheduledFor.IsZero() {
		if req.GetConfirmDatabaseHookEnded() {
			// Only a person present at the apply can know that a hook ended.
			return nil, errInvalid
		}
		return s.applyScheduledPlan(ctx, p, req)
	}
	ctx = hookEndedConfirmation(ctx, req.GetConfirmDatabaseHookEnded(), req.GetDetail(), req.GetDatabaseHookRunId())
	source, err := s.deploymentSource(ctx, p)
	if err != nil {
		return nil, err
	}
	return replay(ctx, s, "ApplyPlan", req.GetIdempotencyKey(), fingerprint(string(id), hash.String(), detail), false,
		func(ctx context.Context) (keyedResult[*pb.Deployment], error) {
			r, err := s.startApply(ctx, p)
			return keyedResult[*pb.Deployment]{string(id), deploymentView(p, r, source)}, err
		}, func(ctx context.Context, _ string) (*pb.Deployment, error) {
			r, err := s.engine.Status(ctx, string(id))
			if err == nil && (r.Strategy == rollout.StrategyCanary && r.Phase == rollout.PhaseDeploying ||
				p.Rollback.Automatic && automaticRollbackActor(r) != "") {
				r, err = s.startApply(ctx, p)
			}
			return deploymentView(p, r, source), err
		})
}

type admission struct {
	rollout rollout.Rollout
	err     error
}

func (s *Service) startApply(ctx context.Context, p plan.DeploymentPlan) (rollout.Rollout, error) {
	apply := s.targetAuthorization(ctx, security.PermApply)
	return s.startApplyAuthorized(ctx, p.ID, func(t config.Target) error {
		if err := apply(t); err != nil {
			return err
		}
		if p.ReactivatesRetirement() != "" {
			return s.targetAuthorization(ctx, security.PermRetire)(t)
		}
		return nil
	})
}

func (s *Service) startApplyAuthorized(ctx context.Context, id identity.PlanID, authorize func(config.Target) error) (rollout.Rollout, error) {
	// During admission the remote deadline still applies. From the moment the
	// rollout is durable the daemon owns execution, including on disconnect.
	s.workerMu.Lock()
	if s.closed || s.lifetime.Err() != nil {
		s.workerMu.Unlock()
		return rollout.Rollout{}, context.Canceled
	}
	result := make(chan admission, 1)
	admitted := make(chan struct{})
	admitCtx, cancel := context.WithCancel(ctx)
	stopLifetime := context.AfterFunc(s.lifetime, cancel)
	actor := caller(ctx)
	s.workers.Go(func() {
		defer cancel()
		defer stopLifetime()
		r, err := s.deploy.ApplyStoredPlanWithAdmission(admitCtx, id, actor, authorize,
			func(r rollout.Rollout) context.Context {
				result <- admission{rollout: r}
				close(admitted)
				return s.lifetime
			})
		select {
		case <-admitted:
		default:
			response := admission{err: err}
			if r != nil {
				response.rollout = *r
			}
			result <- response
		}
		if err == nil && r != nil && r.Strategy == rollout.StrategyCanary && r.Phase == rollout.PhaseDeploying {
			s.startDeploymentProgress(id)
		}
		if err != nil && s.lifetime.Err() == nil {
			slog.Warn("deployment execution did not complete", "plan_id", id)
		}
		if err != nil || r != nil && automaticRollbackActor(*r) != "" {
			s.tryAutomaticRollback(s.lifetime, id)
		}
	})
	s.workerMu.Unlock()
	start := <-result
	return start.rollout, start.err
}

func (s *Service) startDeploymentProgress(id identity.PlanID) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.closed || s.lifetime.Err() != nil {
		return
	}
	if _, running := s.progressing.LoadOrStore(id, struct{}{}); running {
		return
	}
	s.workers.Go(func() {
		defer s.progressing.Delete(id)
		if err := s.engine.WaitStoredDeployment(s.lifetime, id); err != nil && s.lifetime.Err() == nil {
			slog.Warn("deployment execution did not complete", "plan_id", id)
		}
		s.tryAutomaticRollback(s.lifetime, id)
	})
}

func (s *Service) ReviewPlan(ctx context.Context, req *pb.ReviewPlanRequest) (*pb.Approval, error) {
	id, err := parseID(req.GetPlanId(), identity.ParsePlanID)
	if err != nil {
		return nil, err
	}
	hash, err := parseDigest(req.GetPlanHash())
	if err != nil || req.Granted == nil || !req.GetGranted() && req.GetReason() == "" {
		return nil, errInvalid
	}
	if _, err := s.authorizedPlan(ctx, id, security.PermApprove); err != nil {
		return nil, err
	}
	who := caller(ctx)
	actor := principal(who)
	actor.Claims = make(map[string]string)
	decision := policy.ApprovalDenied
	if req.GetGranted() {
		decision = policy.ApprovalGranted
	}
	return replay(ctx, s, "ReviewPlan", req.GetIdempotencyKey(), fingerprint(string(id), hash.String(), string(decision), req.GetReason()), false,
		func(ctx context.Context) (keyedResult[*pb.Approval], error) {
			a, err := s.deploy.RecordApproval(ctx, deploy.ApprovalCommand{
				PlanID: id, Hash: hash, Actor: actor, Decision: decision, Reason: req.GetReason(),
			}, func(t config.Target) error {
				roles := s.policy.AuthorizingRoles(who, security.PermApprove, security.Scope{Env: t.Env, TargetRef: t.Ref})
				if len(roles) == 0 {
					return s.targetAuthorization(ctx, security.PermApprove)(t)
				}
				data, err := json.Marshal(roles)
				if err == nil {
					actor.Claims["approval_roles"] = string(data)
				}
				return err
			})
			return keyedResult[*pb.Approval]{string(a.ID), approvalView(a)}, err
		}, func(ctx context.Context, result string) (*pb.Approval, error) {
			reviews, err := s.repos.Approvals().ListForPlan(ctx, id)
			if err != nil {
				return nil, err
			}
			for _, review := range reviews {
				if string(review.ID) == result {
					return approvalView(review), nil
				}
			}
			return nil, port.ErrNotFound
		})
}

func (s *Service) getDeployment(ctx context.Context, raw string, perm security.Permission) (plan.DeploymentPlan, rollout.Rollout, error) {
	dep, err := parseID(raw, identity.ParseDeploymentID)
	if err != nil {
		return plan.DeploymentPlan{}, rollout.Rollout{}, err
	}
	id, err := identity.PlanIDForDeployment(dep)
	if err != nil {
		return plan.DeploymentPlan{}, rollout.Rollout{}, err
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return p, rollout.Rollout{}, err
	}
	r, err := s.engine.Status(ctx, string(id))
	if err != nil {
		return p, r, err
	}
	scope, err := s.planScope(ctx, p, r.TargetRef)
	if err != nil {
		return p, r, err
	}
	return p, r, s.permit(ctx, perm, scope)
}

func (s *Service) deploymentSource(ctx context.Context, p plan.DeploymentPlan) (deploymentSource, error) {
	if !p.ScheduledFor.IsZero() {
		queuedAt, err := s.scheduleQueuedAt(ctx, p)
		return deploymentSource{trigger: pb.TriggerType_TRIGGER_TYPE_SCHEDULE, queuedAt: queuedAt}, err
	}
	source := deploymentSource{trigger: pb.TriggerType_TRIGGER_TYPE_API}
	if p.CreatedBy.Type != identity.PrincipalSystem {
		return source, nil
	}
	// Reconcile writes its start immediately after creation in the same
	// transaction. The originating events also identify existing Git plans.
	entries, err := s.repos.Events().ForAggregate(ctx, event.AggregatePlan, string(p.ID), port.Page{Limit: 2})
	if err != nil {
		return source, err
	}
	if len(entries) == 2 && entries[0].Type == event.DeploymentPlanCreated && entries[1].Type == event.ReconcileStarted {
		source.trigger = pb.TriggerType_TRIGGER_TYPE_GIT
	}
	return source, nil
}

func (s *Service) GetDeployment(ctx context.Context, req *pb.GetDeploymentRequest) (*pb.Deployment, error) {
	p, r, err := s.getDeployment(ctx, req.GetId(), security.PermStatus)
	if errors.Is(err, store.ErrNotFound) && !p.ScheduledFor.IsZero() {
		return s.queuedDeployment(ctx, p, security.PermStatus)
	}
	if err != nil {
		return nil, err
	}
	source, err := s.deploymentSource(ctx, p)
	if err != nil {
		return nil, err
	}
	return deploymentView(p, r, source), nil
}

func (s *Service) ListDeployments(ctx context.Context, req *pb.ListDeploymentsRequest) (*pb.ListDeploymentsResponse, error) {
	id, err := parseID(req.GetEnvironmentId(), identity.ParseEnvironmentID)
	if err != nil {
		return nil, err
	}
	env, err := s.repos.Environments().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.permit(ctx, security.PermStatus, environmentScope(env)); err != nil {
		return nil, err
	}
	// Read the queue first so an admission between reads still appears in the list.
	schedules, err := s.repos.PlanSchedules().ListForEnvironment(ctx, id)
	if err != nil {
		return nil, err
	}
	rs, err := s.engine.List(ctx, 0)
	if err != nil {
		return nil, err
	}
	items := make([]*pb.Deployment, 0)
	admitted := make(map[identity.PlanID]struct{})
	for _, r := range rs {
		id, err := identity.ParsePlanID(r.ID)
		if err != nil {
			continue
		}
		p, err := s.repos.Plans().Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if p.EnvironmentID != env.ID {
			continue
		}
		scope, err := s.planScope(ctx, p, r.TargetRef)
		if err != nil {
			return nil, err
		}
		if s.permit(ctx, security.PermStatus, scope) != nil {
			continue
		}
		source, err := s.deploymentSource(ctx, p)
		if err != nil {
			return nil, err
		}
		items = append(items, deploymentView(p, r, source))
		admitted[p.ID] = struct{}{}
	}
	for _, queued := range schedules {
		if _, ok := admitted[queued.PlanID]; ok {
			continue
		}
		p, err := s.repos.Plans().Get(ctx, queued.PlanID)
		if err != nil {
			return nil, err
		}
		scope, err := s.planScope(ctx, p, queued.TargetRef)
		if err != nil {
			return nil, err
		}
		if s.permit(ctx, security.PermStatus, scope) == nil {
			items = append(items, queuedDeploymentView(p, queued))
		}
	}
	slices.SortFunc(items, func(a, b *pb.Deployment) int {
		if order := b.GetCreatedAt().AsTime().Compare(a.GetCreatedAt().AsTime()); order != 0 {
			return order
		}
		return strings.Compare(b.GetId(), a.GetId())
	})
	results, next, err := listPage(items, req.GetPage(), (*pb.Deployment).GetId, func(d *pb.Deployment) *pb.Deployment { return d })
	return &pb.ListDeploymentsResponse{Deployments: results, NextPageToken: next}, err
}

func (s *Service) ListDeploymentEvents(ctx context.Context, req *pb.ListDeploymentEventsRequest) (*pb.ListDeploymentEventsResponse, error) {
	p, err := s.timelinePlan(ctx, req)
	if err != nil {
		return nil, err
	}
	wanted := pageRequest(req.GetPage())
	if wanted.Size < 0 {
		return nil, errInvalid
	}
	after, err := eventCursor(wanted, p.ID)
	if err != nil {
		return nil, err
	}
	events, err := s.deploy.Timeline(ctx, p.ID, port.Page{After: after, Limit: wanted.Fetch()})
	if err != nil {
		return nil, err
	}
	paged := page.Trim(events, wanted, func(e event.Event) string {
		return string(p.ID) + ":" + strconv.FormatUint(e.Sequence, 10)
	})
	return &pb.ListDeploymentEventsResponse{Events: convert(paged.Items, eventView), NextPageToken: paged.Next}, nil
}

func (s *Service) timelinePlan(ctx context.Context, req *pb.ListDeploymentEventsRequest) (plan.DeploymentPlan, error) {
	if req.GetPlanId() != "" {
		if req.GetDeploymentId() != "" {
			return plan.DeploymentPlan{}, errInvalid
		}
		id, err := parseID(req.GetPlanId(), identity.ParsePlanID)
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
		return s.authorizedPlan(ctx, id, security.PermStatus)
	}
	p, _, err := s.getDeployment(ctx, req.GetDeploymentId(), security.PermStatus)
	if errors.Is(err, store.ErrNotFound) && !p.ScheduledFor.IsZero() {
		_, err = s.queuedDeployment(ctx, p, security.PermStatus)
	}
	return p, err
}

func eventCursor(wanted page.Request, id identity.PlanID) (uint64, error) {
	start, err := wanted.Start()
	if err != nil {
		return 0, errInvalid
	}
	if start == "" {
		return 0, nil
	}
	prefix := string(id) + ":"
	if len(start) <= len(prefix) || start[:len(prefix)] != prefix {
		return 0, errInvalid
	}
	value, err := strconv.ParseUint(start[len(prefix):], 10, 64)
	if err != nil || value == 0 {
		return 0, errInvalid
	}
	return value, nil
}

func (s *Service) action(ctx context.Context, operation, deployment, reason, key string, perm security.Permission,
	run func(context.Context, plan.DeploymentPlan, rollout.Rollout, rollout.Identity) (rollout.Rollout, error),
) (*pb.Deployment, error) {
	p, r, err := s.getDeployment(ctx, deployment, perm)
	if err != nil {
		return nil, err
	}
	source, err := s.deploymentSource(ctx, p)
	if err != nil {
		return nil, err
	}
	return replay(ctx, s, operation, key, fingerprint(deployment, reason), false,
		func(ctx context.Context) (keyedResult[*pb.Deployment], error) {
			result, err := run(ctx, p, r, caller(ctx))
			return keyedResult[*pb.Deployment]{deployment, deploymentView(p, result, source)}, err
		}, func(ctx context.Context, id string) (*pb.Deployment, error) {
			p, r, err := s.getDeployment(ctx, id, perm)
			return deploymentView(p, r, source), err
		})
}

func (s *Service) CancelDeployment(ctx context.Context, req *pb.CancelDeploymentRequest) (*pb.Deployment, error) {
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		return nil, errInvalid
	}
	d, err := s.action(ctx, "CancelDeployment", req.GetDeploymentId(), reason, req.GetIdempotencyKey(), security.PermApply,
		func(ctx context.Context, p plan.DeploymentPlan, _ rollout.Rollout, actor rollout.Identity) (rollout.Rollout, error) {
			return s.engine.CancelAdmitted(ctx, p.ID, actor, reason)
		})
	if errors.Is(err, store.ErrNotFound) {
		return s.cancelScheduledDeployment(ctx, req, reason)
	}
	return d, err
}

func (s *Service) PauseDeployment(ctx context.Context, req *pb.PauseDeploymentRequest) (*pb.Deployment, error) {
	return s.action(ctx, "PauseDeployment", req.GetDeploymentId(), req.GetReason(), req.GetIdempotencyKey(), security.PermApply,
		func(ctx context.Context, p plan.DeploymentPlan, _ rollout.Rollout, actor rollout.Identity) (rollout.Rollout, error) {
			return s.engine.PauseAdmitted(ctx, p.ID, actor, req.GetReason())
		})
}

func (s *Service) ResumeDeployment(ctx context.Context, req *pb.ResumeDeploymentRequest) (*pb.Deployment, error) {
	d, err := s.action(ctx, "ResumeDeployment", req.GetDeploymentId(), req.GetReason(), req.GetIdempotencyKey(), security.PermApply,
		func(ctx context.Context, p plan.DeploymentPlan, _ rollout.Rollout, actor rollout.Identity) (rollout.Rollout, error) {
			return s.engine.ResumeAdmitted(ctx, p.ID, actor, req.GetReason())
		})
	if err == nil && d.GetStatus() == pb.DeploymentStatus_DEPLOYMENT_STATUS_APPLYING {
		s.startDeploymentProgress(identity.PlanID(d.GetPlanId()))
	}
	return d, err
}

func (s *Service) PromoteDeployment(ctx context.Context, req *pb.PromoteDeploymentRequest) (*pb.Deployment, error) {
	reason, err := hookEndedReason(ctx, req.GetReason(), req.GetConfirmDatabaseHookEnded(), req.GetDatabaseHookRunId(), security.PermPromote)
	if err != nil {
		return nil, err
	}
	return s.action(ctx, "PromoteDeployment", req.GetDeploymentId(), reason, req.GetIdempotencyKey(), security.PermPromote,
		func(ctx context.Context, p plan.DeploymentPlan, _ rollout.Rollout, actor rollout.Identity) (rollout.Rollout, error) {
			return s.engine.PromoteAdmitted(hookEndedConfirmation(ctx, req.GetConfirmDatabaseHookEnded(), req.GetReason(), req.GetDatabaseHookRunId()), p.ID, actor, req.GetReason())
		})
}

func (s *Service) RollbackDeployment(ctx context.Context, req *pb.RollbackDeploymentRequest) (*pb.Deployment, error) {
	reason, err := hookEndedReason(ctx, req.GetReason(), req.GetConfirmDatabaseHookEnded(), req.GetDatabaseHookRunId(), security.PermRollback)
	if err != nil {
		return nil, err
	}
	return s.action(ctx, "RollbackDeployment", req.GetDeploymentId(), reason, req.GetIdempotencyKey(), security.PermRollback,
		func(ctx context.Context, p plan.DeploymentPlan, _ rollout.Rollout, actor rollout.Identity) (rollout.Rollout, error) {
			return s.deploy.RollbackDeployment(hookEndedConfirmation(ctx, req.GetConfirmDatabaseHookEnded(), req.GetReason(), req.GetDatabaseHookRunId()), p.ID, actor, req.GetReason())
		})
}

// hookEndedReason checks a confirmation that a reviewed database hook ended
// (#423) and returns what the idempotency fingerprint compares. Only a person
// or CI can know that a hook nobody saw return has ended; an agent cannot,
// whatever its role. The confirmation needs a reason, and it is part of the
// request a key stands for: the same key with another value is a conflict.
// A request without it keeps the fingerprint it always had. A run id (#430)
// is valid only with a confirmation, in the engine's run id shape, and is
// part of the fingerprint when given.
func hookEndedReason(ctx context.Context, reason string, confirmed bool, runID string, perm security.Permission) (string, error) {
	if runID != "" && (!confirmed || !engine.ValidHookRunID(runID)) {
		return "", errInvalid
	}
	if !confirmed {
		return reason, nil
	}
	if who := caller(ctx); who.Kind == "agent" {
		return "", security.ErrForbidden{Identity: who, Perm: perm}
	}
	if strings.TrimSpace(reason) == "" {
		return "", errInvalid
	}
	if runID != "" {
		return reason + "\x00confirm_database_hook_ended\x00" + runID, nil
	}
	return reason + "\x00confirm_database_hook_ended", nil
}

// hookEndedConfirmation carries a person's confirmation, and its reason,
// that a reviewed database hook nobody saw return has ended (#423, #428).
func hookEndedConfirmation(ctx context.Context, confirmed bool, reason, runID string) context.Context {
	if !confirmed {
		return ctx
	}
	return engine.WithDatabaseHookRunEndedConfirmed(ctx, reason, runID)
}

func (s *Service) VerifyDeployment(ctx context.Context, req *pb.VerifyDeploymentRequest) (*pb.VerifyDeploymentResponse, error) {
	p, r, err := s.getDeployment(ctx, req.GetDeploymentId(), security.PermPromote)
	if err != nil {
		return nil, err
	}
	source, err := s.deploymentSource(ctx, p)
	if err != nil {
		return nil, err
	}
	projected := deploymentView(p, r, source)
	return replay(ctx, s, "VerifyDeployment", req.GetIdempotencyKey(), fingerprint(r.ID), false,
		func(ctx context.Context) (keyedResult[*pb.VerifyDeploymentResponse], error) {
			run, err := s.deploy.VerifyDeployment(ctx, p.ID, principal(caller(ctx)))
			return keyedResult[*pb.VerifyDeploymentResponse]{string(run.ID), &pb.VerifyDeploymentResponse{
				Deployment: projected, Run: verificationView(run),
			}}, err
		}, func(ctx context.Context, id string) (*pb.VerifyDeploymentResponse, error) {
			run, err := s.deploy.VerificationRun(ctx, identity.VerificationRunID(id))
			return &pb.VerifyDeploymentResponse{Deployment: projected, Run: verificationView(run)}, err
		})
}

func (s *Service) GetVerificationRun(ctx context.Context, req *pb.GetVerificationRunRequest) (*pb.VerificationRun, error) {
	id, err := parseID(req.GetId(), identity.ParseVerificationRunID)
	if err != nil {
		return nil, err
	}
	run, err := s.deploy.VerificationRun(ctx, id)
	if err != nil {
		return nil, err
	}
	dep, err := identity.DeploymentIDForPlan(run.PlanID)
	if err != nil {
		return nil, err
	}
	if _, _, err := s.getDeployment(ctx, string(dep), security.PermStatus); err != nil {
		return nil, err
	}
	return verificationView(run), nil
}
