package kubernetes

import (
	"context"

	"errors"
	"strings"

	"go.klarlabs.de/rollops/internal/domain/digest"

	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

var retirementWorkloads = map[string]string{
	"apps/v1/Deployment":  "deployments",
	"apps/v1/StatefulSet": "statefulsets",
	"apps/v1/DaemonSet":   "daemonsets",
}

// retirementCluster checks the prerequisites for declaring workload retirement.
func (t *Target) retirementCluster() *kubectlCluster {
	cluster, ok := t.cl.(*kubectlCluster)
	if !ok || t.releaseScope == nil || cluster.namespaceUID == "" || cluster.pruneOwner == "" {
		return nil
	}
	kind, _, _ := strings.Cut(cluster.resource, "/")
	switch kind {
	case "deployment", "statefulset", "daemonset":
		return cluster
	default:
		return nil
	}
}

// ReviewRetirement reads the original manifest inventory without mutation.
func (t *Target) ReviewRetirement(ctx context.Context, desired targetv1.DesiredState) (targetv1.RetirementReview, error) {
	const op = "ReviewRetirement"
	cluster := t.retirementCluster()
	if cluster == nil {
		return targetv1.RetirementReview{}, targetv1.Unsupported(op, targetv1.CapabilityRetirement)
	}
	if err := targetv1.Abandoned(ctx, op); err != nil {
		return targetv1.RetirementReview{}, err
	}
	if err := validateRetirementManifest(op, desired); err != nil {
		return targetv1.RetirementReview{}, err
	}
	review, err := cluster.reviewManifestRetirement(ctx, cluster.run, desired.Rendered)
	return review, retirementTargetError(ctx, op, err)
}

// Retire removes only the reviewed objects from the saved manifest inventory.
func (t *Target) Retire(ctx context.Context, req targetv1.RetirementRequest) error {
	const op = "Retire"
	cluster := t.retirementCluster()
	if cluster == nil {
		return targetv1.Unsupported(op, targetv1.CapabilityRetirement)
	}
	if err := targetv1.Abandoned(ctx, op); err != nil {
		return err
	}
	if err := validateRetirementManifest(op, req.Desired); err != nil {
		return err
	}
	if err := req.Approved.Validate(op); err != nil {
		return err
	}
	return retirementTargetError(ctx, op, cluster.applyManifestRetirement(ctx, cluster.run, req.Desired.Rendered, req.Approved))
}

func validateRetirementManifest(op string, desired targetv1.DesiredState) error {
	pin, err := digest.Parse(desired.Checksum)
	if err != nil || !pin.Matches(desired.Rendered) {
		return targetv1.Failf(targetv1.KindInvalid, op, nil, "retirement manifest does not match the deployed artifact digest")
	}
	return nil
}

func retirementTargetError(ctx context.Context, op string, err error) error {
	switch {
	case ctx.Err() != nil:
		return targetv1.Abandoned(ctx, op)
	case errors.Is(err, ErrPruneChanged):
		return targetv1.Failf(targetv1.KindConflict, op, err, "reviewed Kubernetes inventory changed")
	case errors.Is(err, ErrPrunePending):
		return targetv1.Failf(targetv1.KindUnavailable, op, err, "waiting for reviewed Kubernetes deletion")
	case err != nil:
		return targetv1.Failf(targetv1.KindUnavailable, op, err, "could not confirm Kubernetes inventory")
	default:
		return nil
	}
}

func (k *kubectlCluster) reviewManifestRetirement(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	rendered []byte) (targetv1.RetirementReview, error) {
	scope := releaseManifestScope{namespace: k.namespace, resource: k.resource}
	inventory, err := scope.inventory(rendered)
	if err != nil || k.pruneOwner == "" {
		return targetv1.RetirementReview{}, ErrPruneChanged
	}
	var review targetv1.RetirementReview
	var workload ReviewedPrune
	for _, key := range retirementKeys(inventory, k.resource) {
		if err := ctx.Err(); err != nil {
			return targetv1.RetirementReview{}, err
		}
		object := inventory[key]
		if !validPruneNames(object, k.namespace) {
			return targetv1.RetirementReview{}, ErrPruneChanged
		}
		if retainedRetirementObject(object) {
			review.Retained = append(review.Retained, object)
			continue
		}
		resource, allowed := retirementResource(object, k.namespace, key == k.resource)
		if !allowed {
			return targetv1.RetirementReview{}, ErrPruneChanged
		}
		live, found, err := readPruneState(ctx, run, object, resource, k.pruneOwner)
		if err != nil {
			return targetv1.RetirementReview{}, err
		}
		if !found {
			review.Absent = append(review.Absent, object)
			continue
		}
		if live.Metadata.DeletionTimestamp != "" {
			return targetv1.RetirementReview{}, ErrPrunePending
		}
		if !live.retainsRetirementClaims() {
			return targetv1.RetirementReview{}, ErrPruneChanged
		}
		observed := ReviewedPrune{Object: object, UID: live.Metadata.UID, ResourceVersion: live.Metadata.ResourceVersion}
		if key == k.resource {
			workload = observed
		}
		review.Present = append(review.Present, observed)
	}
	if workload.UID != "" {
		if err := checkRetirementClaims(ctx, run, workload, review.Retained); err != nil {
			return targetv1.RetirementReview{}, err
		}
	}
	return review, nil
}
