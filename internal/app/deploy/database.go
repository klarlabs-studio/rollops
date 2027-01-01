package deploy

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
)

const forwardCommandPath = "database.forward.command"

func bindDatabaseHooks(cfg *config.Config, hooks release.DatabaseHooks) (*engine.DatabaseReview, []plan.Change, error) {
	if err := config.CheckRequiredDatabaseHook(cfg.Spec.Target.Ref, hooks); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrUnsupportedPlan, err)
	}
	review, err := engine.ReviewDatabase(cfg.Spec.Target.Ref, hooks)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: configure %s: %w", ErrUnsupportedPlan, config.DatabaseCommandsEnv, err)
	}
	if review == nil {
		return nil, nil, nil
	}
	var changes []plan.Change
	if review.ForwardDigest != "" {
		changes = append(changes,
			plan.Change{Path: forwardCommandPath, To: hooks.Forward.Command},
			plan.Change{Path: "database.forward.digest", To: review.ForwardDigest},
			plan.Change{Path: "database.forward.when", To: string(hooks.When)},
			plan.Change{Path: "database.forward.backward-compatible", To: strconv.FormatBool(hooks.BackwardCompatible)},
		)
	}
	if review.ReverseDigest != "" {
		changes = append(changes,
			plan.Change{Path: "database.reverse.command", To: hooks.Reverse.Command},
			plan.Change{Path: "database.reverse.digest", To: review.ReverseDigest},
		)
	}
	return review, changes, nil
}

func (s DeploymentService) promotedRelease(ctx context.Context, env environment.Environment, ref string) (release.Release, error) {
	r, ok, err := s.Engine.PromotedTargetRollout(ctx, ref)
	if err != nil || !ok {
		return release.Release{}, err
	}
	baseline, err := s.reviewedBaseline(ctx, identity.PlanID(r.ID), env.ProjectID, env.ID, r.Desired.Checksum)
	if errors.Is(err, port.ErrNotFound) || errors.Is(err, engine.ErrDeploymentState) {
		return release.Release{}, nil
	}
	if err != nil {
		return release.Release{}, err
	}
	return s.repos.Releases().Get(ctx, baseline.ReleaseID)
}

func (s DeploymentService) databaseDrop(ctx context.Context, env environment.Environment, ref string, hooks release.DatabaseHooks) (plan.Change, error) {
	if hooks.Forward.Command != "" {
		return plan.Change{}, nil
	}
	prior, err := s.promotedRelease(ctx, env, ref)
	if err != nil || prior.Database.Forward.Command == "" {
		return plan.Change{}, err
	}
	return plan.Change{Path: forwardCommandPath, From: prior.Database.Forward.Command, To: "(none)"}, nil
}

func (s DeploymentService) databaseReleasePending(ctx context.Context, env environment.Environment, ref string, rel release.Release) (bool, error) {
	prior, err := s.promotedRelease(ctx, env, ref)
	return prior.ID != rel.ID && (rel.Database.Forward.Command != "" || prior.Database.Forward.Command != ""), err
}

func catalogRisk(cfg *config.Config, database *engine.DatabaseReview) engine.RiskInputs {
	input := engine.RiskFromConfig(cfg)
	input.ChangeType = "code"
	if database != nil && database.Hooks.Forward.Command != "" {
		input.ChangeType = "schema"
	}
	return input
}
