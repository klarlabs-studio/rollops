package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

// RetirementCommand identifies the active deployment to review for removal.
type RetirementCommand struct {
	DeploymentID identity.DeploymentID
	Supersedes   identity.PlanID
	Actor        identity.Principal
	Lifetime     time.Duration
}

type retirementRepositories interface {
	Retirements() port.RetirementRepository
}

// PlanRetirement records the inventory of an explicitly selected, promoted
// deployment. It uses the same approval and audit model as deployment plans.
func (s DeploymentService) PlanRetirement(ctx context.Context, cmd RetirementCommand,
	authorize func(config.Target) error) (plan.DeploymentPlan, error) {
	return s.planEnding(ctx, cmd, authorize, s.reviewRetirementOperation)
}

// endingReview builds the one operation of a plan that ends management of
// the active deployment's target.
type endingReview func(ctx context.Context, id identity.DeploymentID, previousID identity.PlanID,
	env environment.Environment, cfg *config.Config) (plan.PlannedOperation, error)

func (s DeploymentService) planEnding(ctx context.Context, cmd RetirementCommand,
	authorize func(config.Target) error, review endingReview) (plan.DeploymentPlan, error) {
	if err := cmd.Actor.Validate(); err != nil {
		return plan.DeploymentPlan{}, err
	}
	if authorize == nil {
		return plan.DeploymentPlan{}, ErrPolicyRefused
	}
	db, ok := s.repos.(retirementRepositories)
	if !ok {
		return plan.DeploymentPlan{}, ErrUnsupportedPlan
	}
	previousID, err := identity.PlanIDForDeployment(cmd.DeploymentID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	previous, err := s.repos.Plans().Get(ctx, previousID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	if err := previous.VerifyHash(); err != nil {
		return plan.DeploymentPlan{}, err
	}
	env, err := s.repos.Environments().Get(ctx, previous.EnvironmentID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, previous.ReleaseID)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	cfg, _, err := s.releaseConfig(ctx, env, rel, deployment.StrategyDirect)
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	target := cfg.Spec.Target
	if err := authorize(target); err != nil {
		return plan.DeploymentPlan{}, err
	}
	if env.Revision != previous.BaseRevision {
		return plan.DeploymentPlan{}, plan.ErrPlanStale
	}

	var result plan.DeploymentPlan
	err = s.Engine.WithRetirementLease(ctx, target.Ref, func(ctx context.Context) error {
		operation, err := review(ctx, cmd.DeploymentID, previousID, env, cfg)
		if err != nil {
			return err
		}
		current, err := db.Retirements().Active(ctx, target.Ref)
		if err := checkRetirementPredecessor(current, err, previousID, cmd.Supersedes); err != nil {
			return err
		}
		bindRetirementPredecessor(&operation, cmd.Supersedes)
		decision, err := s.Engine.PlanPolicy(ctx, engine.ApplyRequest{Config: cfg, Risk: catalogRisk(cfg, nil), NeedsApproval: true})
		if err != nil {
			return err
		}
		result, err = plan.New(s.ids, s.clock, cmd.Actor, cmd.Lifetime, plan.DeploymentPlan{
			ProjectID: env.ProjectID, EnvironmentID: env.ID, ReleaseID: rel.ID,
			BaseRevision: env.Revision, Strategy: deployment.StrategyDirect, Policy: decision,
			Operations: []plan.PlannedOperation{operation},
		})
		if err != nil {
			return err
		}
		return s.savePlan(ctx, result, "", func(ctx context.Context, p plan.DeploymentPlan) error {
			current, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
			if err != nil {
				return err
			}
			return p.CheckApplicable(s.clock.Now(), current.Revision)
		})
	})
	if err != nil {
		return plan.DeploymentPlan{}, err
	}
	return result, nil
}

const (
	retirementDeploymentPath = "deployment.active"
	retirementInventoryPath  = "target.kubernetes.retirement"
	retirementSupersedesPath = "deployment.retirement.supersedes"
)

// RetirementAdmission identifies the exact reviewed plan presented for admission.
type RetirementAdmission struct {
	PlanID identity.PlanID
	Hash   digest.Digest
	Actor  identity.Principal
}

// AdmitRetirement persists intent only after revalidating the approval and
// reviewed inventory under the deployment target lease.
func (s DeploymentService) AdmitRetirement(ctx context.Context, cmd RetirementAdmission,
	authorize func(config.Target) error) (deployment.RetirementIntent, error) {
	return s.runRetirement(ctx, cmd, authorize, false)
}

// ExecuteRetirement converges the reviewed target after recording durable
// intent. Recovery uses the same approved inventory and returns the receipt
// once every reviewed removal is confirmed.
func (s DeploymentService) ExecuteRetirement(ctx context.Context, cmd RetirementAdmission,
	authorize func(config.Target) error) (deployment.RetirementIntent, error) {
	return s.runRetirement(ctx, cmd, authorize, true)
}

func (s DeploymentService) runRetirement(ctx context.Context, cmd RetirementAdmission,
	authorize func(config.Target) error, execute bool) (deployment.RetirementIntent, error) {
	if err := cmd.Actor.Validate(); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if authorize == nil {
		return deployment.RetirementIntent{}, ErrPolicyRefused
	}
	db, ok := s.repos.(retirementRepositories)
	if !ok {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	p, err := s.repos.Plans().Get(ctx, cmd.PlanID)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	if err := p.VerifyHash(); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if cmd.Hash != p.Hash {
		return deployment.RetirementIntent{}, plan.ErrPlanStale
	}
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	rel, err := s.repos.Releases().Get(ctx, p.ReleaseID)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	cfg, _, err := s.releaseConfig(ctx, env, rel, p.Strategy)
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	target := cfg.Spec.Target
	if err := authorize(target); err != nil {
		return deployment.RetirementIntent{}, err
	}
	if len(p.Operations) != 1 || p.Operations[0].Kind != plan.OperationRetire {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	op := p.Operations[0]
	supersedes, err := retirementPredecessor(op, retirementChanges)
	if err != nil || op.Diff.Changes[0].Path != retirementDeploymentPath {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}
	previous := identity.DeploymentID(op.Diff.Changes[0].From)
	previousPlanID, err := identity.PlanIDForDeployment(previous)
	if err != nil {
		return deployment.RetirementIntent{}, ErrUnsupportedPlan
	}

	intents := db.Retirements()
	var result deployment.RetirementIntent
	err = s.Engine.WithRetirementLease(ctx, target.Ref, func(ctx context.Context) error {
		saved, err := intents.Get(ctx, p.ID)
		if err == nil && saved.TargetRef == target.Ref && saved.Hash == p.Hash && !saved.CompletedAt.IsZero() {
			result = saved
			return nil
		}
		if err != nil && !errors.Is(err, port.ErrNotFound) {
			return err
		}
		current, err := intents.Active(ctx, target.Ref)
		if err == nil && current.PlanID == p.ID && current.Hash == p.Hash {
			result = current
			if !execute || !result.CompletedAt.IsZero() {
				return nil
			}
			if _, err := s.Engine.RetirementPolicy(ctx, retirementPolicyRequest(cfg, cmd)); err != nil {
				return err
			}
			return s.completeRetirement(ctx, intents, p, &result, cfg, cmd.Actor)
		}
		if err := checkRetirementPredecessor(current, err, previousPlanID, supersedes); err != nil {
			return err
		}
		if err := p.CheckApplicable(s.clock.Now(), env.Revision); err != nil {
			return err
		}
		decision, err := s.Engine.RetirementPolicy(ctx, retirementPolicyRequest(cfg, cmd))
		if err != nil {
			return err
		}
		if err := s.checkPlanPolicy(ctx, p, decision); err != nil {
			return err
		}
		reviewed, err := s.reviewRetirementOperation(ctx, previous, previousPlanID, env, cfg)
		if err != nil {
			return err
		}
		bindRetirementPredecessor(&reviewed, supersedes)
		if reviewed.ID != op.ID || reviewed.Target != op.Target || !slices.Equal(reviewed.Diff.Changes, op.Diff.Changes) {
			return plan.ErrPlanStale
		}
		result = deployment.RetirementIntent{
			PlanID: p.ID, Hash: p.Hash, PreviousPlanID: previousPlanID, TargetRef: target.Ref, Supersedes: supersedes, AdmittedAt: s.clock.Now().UTC(),
		}
		if err := s.saveRetirementIntent(ctx, intents, p, result, cmd.Actor, decision); err != nil || !execute {
			return err
		}
		return s.completeRetirement(ctx, intents, p, &result, cfg, cmd.Actor)
	})
	if err != nil {
		return deployment.RetirementIntent{}, err
	}
	return result, nil
}

func checkRetirementPredecessor(current deployment.RetirementIntent, err error, previous, supersedes identity.PlanID) error {
	switch {
	case errors.Is(err, port.ErrNotFound):
		if supersedes != "" {
			return plan.ErrPlanStale
		}
	case err != nil:
		return err
	case supersedes == "" || current.PlanID != supersedes || current.PreviousPlanID != previous || !current.CompletedAt.IsZero():
		return engine.ErrTargetRetired
	}
	return nil
}

func bindRetirementPredecessor(op *plan.PlannedOperation, id identity.PlanID) {
	if id != "" {
		op.Diff.Changes = append(op.Diff.Changes, plan.Change{Path: retirementSupersedesPath, From: string(id)})
	}
}

// retirementChanges and relinquishmentChanges are the reviewed changes of each
// ending's operation. A superseding retirement adds one more, naming its
// predecessor; a relinquishment never supersedes anything.
const (
	retirementChanges     = 3
	relinquishmentChanges = 2
)

func retirementPredecessor(op plan.PlannedOperation, reviewed int) (identity.PlanID, error) {
	switch len(op.Diff.Changes) {
	case reviewed:
		return "", nil
	case reviewed + 1:
		change := op.Diff.Changes[reviewed]
		if change.Path == retirementSupersedesPath && change.To == "" && !change.Sensitive {
			return identity.ParsePlanID(change.From)
		}
	}
	return "", ErrUnsupportedPlan
}

func (s DeploymentService) saveRetirementIntent(ctx context.Context, intents port.RetirementRepository,
	p plan.DeploymentPlan, intent deployment.RetirementIntent, actor identity.Principal, decision policy.Decision) error {
	return s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		admitted, err := intents.Admit(ctx, intent)
		if err != nil {
			return err
		}
		if !admitted {
			return plan.ErrPlanStale
		}
		if err := p.CheckApplicable(s.clock.Now(), p.BaseRevision); err != nil {
			return err
		}
		if err := s.checkPlanPolicy(ctx, p, decision); err != nil {
			return err
		}
		return s.appendEndingEvent(ctx, p.ID, actor, event.DeploymentOperationStarted, plan.OperationRetire)
	})
}

func (s DeploymentService) reviewRetirementOperation(ctx context.Context, id identity.DeploymentID,
	previousID identity.PlanID, env environment.Environment, cfg *config.Config) (plan.PlannedOperation, error) {
	active, found, err := s.Engine.LatestTargetRollout(ctx, cfg.Spec.Target.Ref)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	if !found || active.ID != string(previousID) || active.Phase != rollout.PhasePromoted {
		return plan.PlannedOperation{}, plan.ErrPlanStale
	}
	previous, err := s.reviewedBaseline(ctx, previousID, env.ProjectID, env.ID, active.Desired.Checksum)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	if previous.BaseRevision != env.Revision || previous.Operations[0].Target != env.Targets[0].Name {
		return plan.PlannedOperation{}, plan.ErrPlanStale
	}
	review, err := s.Engine.ReviewReleaseRetirement(ctx, cfg, active)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	inventory, err := json.Marshal(review)
	if err != nil {
		return plan.PlannedOperation{}, err
	}
	return plan.PlannedOperation{
		ID: "retire", Target: env.Targets[0].Name, Kind: plan.OperationRetire, Summary: "Retire the reviewed workload and owned resources",
		Diff: plan.Diff{Changes: []plan.Change{
			{Path: retirementDeploymentPath, From: string(id), To: "retired"},
			{Path: manifestChecksumPath, From: active.Desired.Checksum},
			{Path: retirementInventoryPath, From: string(inventory), To: "remove reviewed resources"},
		}},
	}, nil
}

func retirementPolicyRequest(cfg *config.Config, cmd RetirementAdmission) engine.ApplyRequest {
	return engine.ApplyRequest{Config: cfg, StoredPlanID: cmd.PlanID, Risk: catalogRisk(cfg, nil),
		Initiator: rollout.Identity{Kind: string(cmd.Actor.Type), Name: cmd.Actor.ID}}
}

func (s DeploymentService) completeRetirement(ctx context.Context, intents port.RetirementRepository,
	p plan.DeploymentPlan, intent *deployment.RetirementIntent, cfg *config.Config, actor identity.Principal) error {
	env, err := s.repos.Environments().Get(ctx, p.EnvironmentID)
	if err != nil {
		return err
	}
	if env.Revision != p.BaseRevision {
		return plan.ErrPlanStale
	}
	active, found, err := s.Engine.LatestTargetRollout(ctx, cfg.Spec.Target.Ref)
	if err != nil {
		return err
	}
	if !found || active.ID != string(intent.PreviousPlanID) || active.Phase != rollout.PhasePromoted {
		return plan.ErrPlanStale
	}
	diff := p.Operations[0].Diff.Changes
	var approved targetv1.RetirementReview
	if diff[1].Path != manifestChecksumPath || diff[1].From != active.Desired.Checksum ||
		diff[2].Path != retirementInventoryPath || diff[2].Sensitive || json.Unmarshal([]byte(diff[2].From), &approved) != nil {
		return ErrUnsupportedPlan
	}
	if err := s.Engine.ApplyReleaseRetirement(ctx, cfg, active, approved); err != nil {
		return err
	}
	completedAt := s.clock.Now().UTC()
	err = s.repos.WithinTransaction(ctx, func(ctx context.Context) error {
		completed, err := intents.Complete(ctx, p.ID, p.Hash, completedAt)
		if err != nil {
			return err
		}
		if !completed {
			return plan.ErrPlanStale
		}
		return s.appendEndingEvent(ctx, p.ID, actor, event.DeploymentOperationCompleted, plan.OperationRetire)
	})
	if err != nil {
		return err
	}
	intent.CompletedAt = completedAt
	return nil
}

func (s DeploymentService) appendEndingEvent(ctx context.Context, id identity.PlanID, actor identity.Principal,
	kind event.Type, operation plan.OperationKind) error {
	log := s.repos.Events()
	previous, err := log.LatestForAggregate(ctx, event.AggregatePlan, string(id))
	if err != nil {
		return err
	}
	entry, err := event.New(s.ids, s.clock, actor, event.Event{
		Type: kind, AggregateType: event.AggregatePlan, AggregateID: string(id),
		Metadata:      map[string]string{"operation": string(operation)},
		CorrelationID: previous.CorrelationID, CausationID: previous.ID,
	})
	if err != nil {
		return err
	}
	_, err = log.Append(ctx, entry)
	return err
}
