// Package deploy coordinates reviewed deployment planning and execution.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

var (
	// ErrCrossProject reports a release and environment in different projects.
	ErrCrossProject = errors.New("deploy: release and environment belong to different projects")
	// ErrPolicyRefused reports a denied plan or unmet policy requirements.
	ErrPolicyRefused = errors.New("deploy: plan policy requirements are unsatisfied")
	// ErrUnsupportedPlan reports a plan outside the existing-engine adapter's scope.
	ErrUnsupportedPlan = errors.New("deploy: unsupported existing-engine plan")
)

// Repositories supplies the persisted inputs for the existing-engine adapter.
type Repositories interface {
	port.Transactor
	Events() port.EventLog
	Plans() port.PlanRepository
	PlanSchedules() port.PlanScheduleRepository
	Approvals() port.ApprovalRepository
	Environments() port.EnvironmentRepository
	Releases() port.ReleaseRepository
	Artifacts() port.ArtifactRepository
}

// DeploymentService is the application boundary for reviewed deployments.
type DeploymentService struct {
	Engine       *engine.Engine
	repos        Repositories
	clock        identity.Clock
	ids          identity.Generator
	artifactRoot string
}

// New wires the stored-plan workflow to the rollout engine.
func New(eng *engine.Engine, repos Repositories) DeploymentService {
	return DeploymentService{Engine: eng, repos: repos, clock: identity.NewSystemClock(), ids: identity.NewGenerator(), artifactRoot: os.Getenv("ROLLOPS_ARTIFACT_ROOT")}
}

// PlanCommand asks what would happen if a release were deployed.
type PlanCommand struct {
	AutomaticRollback     bool
	EnvironmentID         identity.EnvironmentID
	ReleaseID             identity.ReleaseID
	Strategy              deployment.Strategy
	Actor                 identity.Principal
	Lifetime              time.Duration
	ScheduledFor          time.Time
	ReactivatesRetirement identity.PlanID
}

// PolicyRequest describes the proposal for additional deployment constraints.
type PolicyRequest struct {
	Rollback    plan.RollbackPlan
	Environment environment.Environment
	Release     release.Release
	Strategy    deployment.Strategy
	Operations  []plan.PlannedOperation
	Actor       identity.Principal
}

// PlanDeployment observes the target and stores the proposal with the shared
// policy decision. An optional evaluator can add requirements or deny the
// proposal. The plan includes portable fingerprints and the release artifact digest.
func (s DeploymentService) PlanDeployment(ctx context.Context, cmd PlanCommand, evaluate func(context.Context, PolicyRequest) (policy.Decision, error)) (plan.DeploymentPlan, error) {
	return s.PlanDeploymentAuthorized(ctx, cmd, nil, evaluate)
}

// PlanDeploymentAuthorized authorizes the resolved target before observing it.
func (s DeploymentService) PlanDeploymentAuthorized(ctx context.Context, cmd PlanCommand, authorize func(config.Target) error,
	evaluate func(context.Context, PolicyRequest) (policy.Decision, error)) (plan.DeploymentPlan, error) {
	return s.planDeployment(ctx, cmd, authorize, evaluate, "", nil)
}

func (s DeploymentService) planDeployment(ctx context.Context, cmd PlanCommand, authorize func(config.Target) error,
	evaluate func(context.Context, PolicyRequest) (policy.Decision, error), incident identity.EventID,
	record func(context.Context, plan.DeploymentPlan) error) (plan.DeploymentPlan, error) {
	if err := cmd.Actor.Validate(); err != nil {
		return plan.DeploymentPlan{}, err
	}
	if !cmd.ScheduledFor.IsZero() && !cmd.ScheduledFor.After(s.clock.Now()) {
		return plan.DeploymentPlan{}, plan.ErrInvalidSchedule
	}
	reactivating := cmd.ReactivatesRetirement != ""
	if reactivating && (cmd.AutomaticRollback || !cmd.ScheduledFor.IsZero()) {
		return plan.DeploymentPlan{}, ErrUnsupportedPlan
	}
	if cmd.AutomaticRollback && !supportsAutomaticRollback(cmd.Strategy) {
		return plan.DeploymentPlan{}, ErrUnsupportedPlan
	}
	env, err := s.repos.Environments().Get(ctx, cmd.EnvironmentID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, cmd.ReleaseID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	cfg, a, err := s.releaseConfig(ctx, env, rel, cmd.Strategy)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if authorize != nil {
		if err := authorize(cfg.Spec.Target); err != nil {
			return plan.DeploymentPlan{}, err
		}
	}
	fence, err := s.retirementChange(ctx, env.ID, cfg.Spec.Target.Ref, cmd.ReactivatesRetirement)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	checks, err := bindPlanChecks(cfg, env.ID, env.Targets[0])
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	database, databaseChanges, err := bindDatabaseHooks(cfg, rel.Database)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	checks = append(checks, databaseChanges...)
	removedHook, err := s.databaseDrop(ctx, env, cfg.Spec.Target.Ref, rel.Database)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if removedHook.Path != "" {
		checks = append(checks, removedHook)
	}
	if cmd.AutomaticRollback && rel.Database.Forward.Command != "" && !rel.Database.BackwardCompatible && rel.Database.Reverse.Command == "" {
		return plan.DeploymentPlan{}, ErrUnsupportedPlan
	}
	staged, err := s.loadStagedArtifact(ctx, a)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	observed, err := s.Engine.PlanCatalogRelease(ctx, cfg, staged)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if flag := env.Targets[0].FeatureFlag; flag != (deployment.FeatureFlag{}) {
		review, err := s.Engine.ReviewFeatureFlag(ctx, flag, env.ID, cfg.Spec.Target.Ref)
		if err != nil {
			return plan.DeploymentPlan{}, fmt.Errorf("%w: %w", ErrUnsupportedPlan, err)
		}
		flagChanges, err := featureFlagChanges(review)
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
		checks = append(checks, flagChanges...)
	}
	if control := env.Targets[0].GatewayTraffic; control != (deployment.GatewayTraffic{}) {
		review, err := s.Engine.ReviewGateway(ctx, cfg.Spec.Target, control)
		if err != nil {
			return plan.DeploymentPlan{}, fmt.Errorf("%w: %w", ErrUnsupportedPlan, err)
		}
		routeChanges, err := gatewayChanges(review, cmd.Strategy)
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
		checks = append(checks, routeChanges...)
	}
	pruneEnabled, err := kubernetesPruneSetting(env.Targets[0])
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	needsPruneApproval := false
	if pruneEnabled && !reactivating {
		reviewed, err := s.reviewKubernetesPrune(ctx, env, cfg.Spec.Target, *observed)
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
		change, err := pruneChange(reviewed)
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
		checks = append(checks, change)
		needsPruneApproval = len(reviewed) > 0
	}
	if fence.Path != "" {
		checks = append(checks, fence)
	}
	operation := deploymentOperation(env.Targets[0].Name, a, cfg.Spec.Strategy, checks)
	operation.Diff.Changes[0].From = observed.ObservedDigest()
	operation.Diff.Changes[0].To = observed.Desired.Checksum
	if observed.DriftAlert {
		operation.Diff.Changes = append(operation.Diff.Changes, releaseRepairChange())
	}
	operations := []plan.PlannedOperation{operation}
	var rollback plan.RollbackPlan
	if !reactivating {
		rollback, err = s.reviewRollbackBaseline(ctx, env, rel.ID, *observed)
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
	}
	if cmd.AutomaticRollback && rollback.ToRelease == "" {
		return plan.DeploymentPlan{}, ErrUnsupportedPlan
	}
	rollback.Automatic = cmd.AutomaticRollback
	decision, err := s.Engine.PlanPolicy(ctx, engine.ApplyRequest{Config: cfg, Risk: catalogRisk(cfg, database), NeedsApproval: needsPruneApproval || reactivating})
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if evaluate != nil {
		additional, err := evaluate(ctx, PolicyRequest{
			Environment: env, Release: rel, Strategy: cmd.Strategy, Operations: operations, Actor: cmd.Actor, Rollback: rollback,
		})
		if err != nil {
			return plan.DeploymentPlan{}, err
		}
		decision.Allowed = decision.Allowed && additional.Allowed
		decision.Requirements = append(decision.Requirements, additional.Requirements...)
		decision.Reasons = append(decision.Reasons, additional.Reasons...)
	}
	p, err := plan.New(s.ids, s.clock, cmd.Actor, cmd.Lifetime, plan.DeploymentPlan{
		ProjectID: env.ProjectID, EnvironmentID: env.ID, ReleaseID: rel.ID,
		BaseRevision: env.Revision, Strategy: cmd.Strategy, Operations: operations, Policy: decision, Rollback: rollback, ScheduledFor: cmd.ScheduledFor,
	})
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if err := s.savePlan(ctx, p, incident, record); err != nil {
		return plan.DeploymentPlan{}, err
	}
	return p, nil
}

func (s DeploymentService) savePlan(ctx context.Context, p plan.DeploymentPlan, incident identity.EventID,
	record func(context.Context, plan.DeploymentPlan) error) error {
	created, err := event.New(s.ids, s.clock, p.CreatedBy, event.Event{
		Type: event.DeploymentPlanCreated, AggregateType: event.AggregatePlan, AggregateID: string(p.ID),
		CorrelationID: incident, CausationID: incident,
	})
	if err != nil {
		return err
	}
	return s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := s.repos.Plans().Create(ctx, p); err != nil {
			return err
		}
		if _, err := s.repos.Events().Append(ctx, created); err != nil {
			return err
		}
		if record != nil {
			return record(ctx, p)
		}
		return nil
	})
}

// ApplyStoredPlan admits a persisted plan to the existing rollout engine. Its
// rollout record is also the execution record for this plan, so retries have
// one durable identity and use the existing lifecycle and verification.
func (s DeploymentService) ApplyStoredPlan(ctx context.Context, id identity.PlanID, actor rollout.Identity, authorize func(config.Target) error) (*rollout.Rollout, error) {
	return s.ApplyStoredPlanWithAdmission(ctx, id, actor, authorize, nil)
}

// ApplyStoredPlanWithAdmission can transfer execution to a longer-lived caller
// after the engine commits a started deployment under the target lease.
func (s DeploymentService) ApplyStoredPlanWithAdmission(ctx context.Context, id identity.PlanID, actor rollout.Identity, authorize func(config.Target) error, started func(rollout.Rollout) context.Context) (*rollout.Rollout, error) {
	return s.applyStoredPlan(ctx, id, actor, authorize, started, nil)
}

func (s DeploymentService) applyStoredPlan(ctx context.Context, id identity.PlanID, actor rollout.Identity,
	authorize func(config.Target) error, started func(rollout.Rollout) context.Context, checkCurrent func(context.Context, config.Target) error) (*rollout.Rollout, error) {
	if actor.Kind == "" || actor.Name == "" {
		return nil, identity.ErrInvalidPrincipal
	}
	p, err := s.repos.Plans().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := p.VerifyHash(); err != nil {
		return nil, err
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return nil, err
	}
	rel, err := s.repos.Releases().Get(ctx, p.ReleaseID)
	if err != nil {
		return nil, err
	}
	cfg, a, err := s.releaseConfig(ctx, env, rel, p.Strategy)
	if err != nil {
		return nil, err
	}
	if authorize == nil {
		return nil, ErrPolicyRefused
	}
	if err := authorize(cfg.Spec.Target); err != nil {
		return nil, err
	}
	// This admission path can only execute a deployment operation.
	if len(p.Operations) != 1 || p.Operations[0].Kind != plan.OperationApply {
		return nil, ErrUnsupportedPlan
	}
	// A prior admission is immutable. Authorize the recorded target before
	// returning it, even when the plan has since expired.
	if prior, err := s.Engine.Status(ctx, string(id)); err == nil {
		if prior.TargetRef != cfg.Spec.Target.Ref {
			return nil, plan.ErrPlanStale
		}
		return &prior, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	now := s.clock.Now()
	if err := p.CheckApplicable(now, env.Revision); err != nil {
		return nil, err
	}
	if err := s.checkSchedule(ctx, p, actor, now); err != nil {
		return nil, err
	}
	if !p.Policy.Allowed {
		return nil, ErrPolicyRefused
	}
	// The engine adapter executes exactly this operation shape.
	if p.ProjectID != env.ProjectID ||
		p.Rollback.Automatic && (!supportsAutomaticRollback(p.Strategy) || p.Rollback.ToRelease == "") {
		return nil, ErrUnsupportedPlan
	}
	op := p.Operations[0]
	changes := op.Diff.Changes
	reactivates := p.ReactivatesRetirement()
	fence, err := s.retirementChange(ctx, env.ID, cfg.Spec.Target.Ref, reactivates)
	if err != nil {
		return nil, err
	}
	if fence != reviewedRetirementChange(changes) {
		return nil, plan.ErrPlanStale
	}
	checks, err := bindPlanChecks(cfg, env.ID, env.Targets[0])
	if err != nil {
		return nil, fmt.Errorf("%w: %w", plan.ErrPlanStale, err)
	}
	database, databaseChanges, err := bindDatabaseHooks(cfg, rel.Database)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", plan.ErrPlanStale, err)
	}
	checks = append(checks, databaseChanges...)
	removedHook, err := s.databaseDrop(ctx, env, cfg.Spec.Target.Ref, rel.Database)
	if err != nil {
		return nil, err
	}
	if removedHook.Path != "" {
		checks = append(checks, removedHook)
	}
	if !planChecksMatch(changes, checks) {
		return nil, plan.ErrPlanStale
	}
	reviewedFlag, flagChanges, err := readReviewedFlag(changes, env, cfg.Spec.Target.Ref)
	if err != nil {
		return nil, err
	}
	checks = append(checks, flagChanges...)
	reviewedGateway, routeChanges, err := readReviewedGateway(changes, env.Targets[0].GatewayTraffic, cfg.Spec.Target, p.Strategy)
	if err != nil {
		return nil, err
	}
	checks = append(checks, routeChanges...)
	pruneEnabled, err := kubernetesPruneSetting(env.Targets[0])
	if err != nil {
		return nil, plan.ErrPlanStale
	}
	pruneEnabled = pruneEnabled && reactivates == ""
	reviewedPrune, pruneChanges, err := readPruneChange(changes, pruneEnabled)
	if err != nil {
		return nil, err
	}
	checks = append(checks, pruneChanges...)
	if fence.Path != "" {
		checks = append(checks, fence)
	}
	want := deploymentOperation(env.Targets[0].Name, a, cfg.Spec.Strategy, checks)
	repair := len(changes) == len(want.Diff.Changes)+1 && changes[len(changes)-1] == releaseRepairChange()
	if repair {
		want.Diff.Changes = append(want.Diff.Changes, releaseRepairChange())
	}
	// Keep persisted image plans executable with their original reviewed hash.
	priorImageOperation := a.Kind == artifact.KindOCIImage && op.ID == "legacy-image"
	if (op.ID != want.ID && !priorImageOperation) || op.Target != want.Target || op.Kind != want.Kind ||
		len(changes) != len(want.Diff.Changes) || changes[0].Path != want.Diff.Changes[0].Path || changes[0].Sensitive ||
		!slices.Equal(changes[1:], want.Diff.Changes[1:]) {
		return nil, ErrUnsupportedPlan
	}
	staged, err := s.loadStagedArtifact(ctx, a)
	if err != nil {
		if errors.Is(err, ErrArtifactContent) {
			return nil, fmt.Errorf("%w: %w", engine.ErrPlanChanged, err)
		}
		return nil, err
	}

	var checkRollback func(context.Context, engine.Plan) error
	if p.Rollback.ToRelease != "" || pruneEnabled {
		checkRollback = func(ctx context.Context, live engine.Plan) error {
			if p.Rollback.ToRelease != "" {
				baseline, err := s.reviewRollbackBaseline(ctx, env, rel.ID, live)
				if err != nil {
					return err
				}
				baseline.Automatic = p.Rollback.Automatic
				if !sameRollbackPlan(p.Rollback, baseline) {
					return engine.ErrPlanChanged
				}
			}
			if pruneEnabled {
				current, err := s.reviewKubernetesPrune(ctx, env, cfg.Spec.Target, live)
				if err != nil || !slices.Equal(current, reviewedPrune) {
					return errors.Join(engine.ErrPlanChanged, err)
				}
			}
			return nil
		}
	}
	return s.Engine.Apply(ctx, engine.ApplyRequest{
		Config: cfg, StagedArtifact: staged, Initiator: actor, StoredPlanID: id, OnAdmitted: started,
		CheckRollbackBaseline: checkRollback, RequireSettledTarget: checkCurrent != nil, ReviewedFlag: reviewedFlag, ReviewedGateway: reviewedGateway,
		ReviewedDatabase: database, ReviewedPrune: reviewedPrune,
		NeedsApproval: len(reviewedPrune) > 0 || reactivates != "", ReactivatesRetirement: reactivates,
		Planned: true, Risk: catalogRisk(cfg, database),
		ExpectedPlan: &engine.Plan{
			TargetRef:  cfg.Spec.Target.Ref,
			Desired:    rollout.Manifest{Kind: cfg.Spec.Target.Kind, Checksum: changes[0].To},
			Current:    rollout.Fingerprint{Value: changes[0].From},
			DriftAlert: repair,
		},
		CheckPlanPolicy: func(ctx context.Context, current policy.Decision) error {
			return s.checkPlanPolicy(ctx, p, current)
		},
		CheckPlanRevision: func(ctx context.Context) error {
			if err := config.CheckRequiredDatabaseHook(cfg.Spec.Target.Ref, rel.Database); err != nil {
				return fmt.Errorf("%w: %w", plan.ErrPlanStale, err)
			}
			currentDrop, err := s.databaseDrop(ctx, env, cfg.Spec.Target.Ref, rel.Database)
			if err != nil {
				return err
			}
			if currentDrop != removedHook {
				return plan.ErrPlanStale
			}
			current, err := s.repos.Environments().Get(ctx, env.ID)
			if err != nil {
				return err
			}
			if err := p.CheckApplicable(s.clock.Now(), current.Revision); err != nil {
				return err
			}
			currentFence, err := s.retirementChange(ctx, env.ID, cfg.Spec.Target.Ref, reactivates)
			if err != nil {
				return err
			}
			if currentFence != fence {
				return plan.ErrPlanStale
			}
			if reactivates != "" {
				if err := authorize(cfg.Spec.Target); err != nil {
					return err
				}
				return s.admitReactivation(ctx, p, cfg.Spec.Target.Ref, reactivates)
			}
			if checkCurrent != nil {
				return checkCurrent(ctx, cfg.Spec.Target)
			}
			if p.ScheduledFor.IsZero() {
				return nil
			}
			if err := authorize(cfg.Spec.Target); err != nil {
				return err
			}
			return s.checkSchedule(ctx, p, actor, s.clock.Now())
		},
	})
}

const manifestChecksumPath = "manifest.checksum"

func releaseRepairChange() plan.Change {
	return plan.Change{Path: "manifest.drifted", From: "true", To: "false"}
}

// Image operation IDs and paths are part of the persisted v1 plan shape.
func deploymentOperation(target string, a artifact.Artifact, strategy config.Strategy, checks []plan.Change) plan.PlannedOperation {
	id, summary, digestPath := plan.OperationID("release-image"), "Deploy the pinned release image", "image.digest"
	switch a.Kind {
	case artifact.KindFile:
		id, summary, digestPath = "release-file", "Deploy the verified release file", "artifact.digest"
	case artifact.KindManifestBundle:
		id, summary, digestPath = "release-manifest", "Deploy the verified Kubernetes manifest bundle", "artifact.digest"
	case artifact.KindHelmChart:
		id, summary, digestPath = "release-chart", "Deploy the verified Helm chart", "artifact.digest"
	}
	changes := []plan.Change{
		{Path: manifestChecksumPath},
		{Path: digestPath, To: a.Digest.String()},
	}
	if strategy.Type == string(deployment.StrategyCanary) {
		summary += " with a health-gated bake"
		for i, step := range strategy.Steps {
			changes = append(changes, plan.Change{
				Path: fmt.Sprintf("strategy.canary.steps[%d].weight", i),
				To:   fmt.Sprintf("%d", step.Weight),
			}, plan.Change{
				Path: fmt.Sprintf("strategy.canary.steps[%d].pause", i),
				To:   step.Pause,
			})
		}
		// A set limit is reviewed like the steps; the default is left out so
		// plans that do not set one keep their shape (ADR-0011 item 2).
		if limit := strategy.InconclusiveTimeout; limit > 0 {
			changes = append(changes, plan.Change{Path: "strategy.canary.inconclusiveTimeout", To: limit.String()})
		}
	}
	changes = append(changes, checks...)
	return plan.PlannedOperation{
		ID: id, Target: target, Kind: plan.OperationApply, Summary: summary,
		Diff: plan.Diff{Changes: changes},
	}
}
