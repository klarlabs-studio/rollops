package deploy

import (
	"context"
	"encoding/json"
	"errors"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

const reviewedPrunePath = "target.kubernetes.prune"

func kubernetesPruneSetting(binding environment.TargetBinding) (bool, error) {
	ref, specified := binding.Config["prune"]
	if !specified {
		return false, nil
	}
	literal, err := ref.Resolve(nil)
	if err != nil || literal != "true" && literal != "false" {
		return false, errors.Join(ErrUnsupportedPlan, errors.New("the Kubernetes prune setting must be a boolean literal"))
	}
	return literal == "true", nil
}

func (s DeploymentService) reviewKubernetesPrune(ctx context.Context, env environment.Environment, target config.Target,
	proposed engine.Plan) ([]kubernetes.ReviewedPrune, error) {
	if proposed.Current.Value == proposed.Desired.Checksum {
		return nil, nil
	}
	current, found, err := s.Engine.LatestTargetRollout(ctx, target.Ref)
	if err != nil || !found {
		return nil, err
	}
	if _, err := identity.ParsePlanID(current.ID); err != nil {
		// The initial typed deploy establishes ownership for future cleanups.
		return nil, nil
	}
	prior, ok, err := s.Engine.StoredRollbackBaseline(ctx, proposed)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.Join(ErrUnsupportedPlan, errors.New("prune requires a verified promoted v1 bundle at this destination"))
	}
	if _, err := s.reviewedBaseline(ctx, identity.PlanID(prior.ID), env.ProjectID, env.ID, prior.Desired.Checksum); err != nil {
		return nil, err
	}
	return s.Engine.ReviewReleasePrune(ctx, target, prior, proposed)
}

func pruneChange(reviewed []kubernetes.ReviewedPrune) (plan.Change, error) {
	if len(reviewed) == 0 {
		return plan.Change{Path: reviewedPrunePath, From: "retain", To: "[]"}, nil
	}
	data, err := json.Marshal(reviewed)
	return plan.Change{Path: reviewedPrunePath, From: "retain", To: string(data)}, err
}

func readPruneChange(changes []plan.Change, enabled bool) ([]kubernetes.ReviewedPrune, []plan.Change, error) {
	var reviewed []kubernetes.ReviewedPrune
	for _, change := range changes {
		if change.Path != reviewedPrunePath {
			continue
		}
		if !enabled || json.Unmarshal([]byte(change.To), &reviewed) != nil {
			return nil, nil, plan.ErrPlanStale
		}
		expected, err := pruneChange(reviewed)
		if err != nil || change != expected {
			return nil, nil, plan.ErrPlanStale
		}
		return reviewed, []plan.Change{expected}, nil
	}
	if enabled {
		return nil, nil, plan.ErrPlanStale
	}
	return nil, nil, nil
}
