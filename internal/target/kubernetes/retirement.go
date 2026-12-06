package kubernetes

import (
	"context"

	"go.klarlabs.de/rollops/internal/config"
)

// ManifestRetirement records observations from the current immutable rendered
// manifest. Absent resources still belong to the inventory. Retained resources
// are explicitly protected and never become deletion candidates.
type ManifestRetirement struct {
	Present  []ReviewedPrune `json:"present"`
	Absent   []PruneObject   `json:"absent,omitempty"`
	Retained []PruneObject   `json:"retained,omitempty"`
}

var retirementWorkloads = map[string]string{
	"apps/v1/Deployment":  "deployments",
	"apps/v1/StatefulSet": "statefulsets",
	"apps/v1/DaemonSet":   "daemonsets",
}

// ReviewManifestRetirement reads the bound workload and supporting resources
// from an immutable rendered manifest and verifies their ownership. It makes
// no changes to Kubernetes.
func ReviewManifestRetirement(ctx context.Context, target config.Target, rendered []byte) (ManifestRetirement, error) {
	if err := ctx.Err(); err != nil {
		return ManifestRetirement{}, err
	}
	cluster, err := releasePruneCluster(target)
	if err != nil {
		return ManifestRetirement{}, err
	}
	return cluster.reviewManifestRetirement(ctx, cluster.run, rendered)
}

func (k *kubectlCluster) reviewManifestRetirement(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	rendered []byte) (ManifestRetirement, error) {
	scope := releaseManifestScope{namespace: k.namespace, resource: k.resource}
	inventory, err := scope.inventory(rendered)
	if err != nil || k.pruneOwner == "" {
		return ManifestRetirement{}, ErrPruneChanged
	}
	var review ManifestRetirement
	var workload ReviewedPrune
	for _, key := range retirementKeys(inventory, k.resource) {
		if err := ctx.Err(); err != nil {
			return ManifestRetirement{}, err
		}
		object := inventory[key]
		if !object.validNames(k.namespace) {
			return ManifestRetirement{}, ErrPruneChanged
		}
		if retainedRetirementObject(object) {
			review.Retained = append(review.Retained, object)
			continue
		}
		resource, allowed := retirementResource(object, k.namespace, key == k.resource)
		if !allowed {
			return ManifestRetirement{}, ErrPruneChanged
		}
		live, found, err := readPruneState(ctx, run, object, resource, k.pruneOwner)
		if err != nil {
			return ManifestRetirement{}, err
		}
		if !found {
			review.Absent = append(review.Absent, object)
			continue
		}
		if live.Metadata.DeletionTimestamp != "" {
			return ManifestRetirement{}, ErrPrunePending
		}
		if !live.retainsRetirementClaims() {
			return ManifestRetirement{}, ErrPruneChanged
		}
		observed := ReviewedPrune{Object: object, UID: live.Metadata.UID, ResourceVersion: live.Metadata.ResourceVersion}
		if key == k.resource {
			workload = observed
		}
		review.Present = append(review.Present, observed)
	}
	if workload.UID != "" {
		if err := checkRetirementClaims(ctx, run, workload, review.Retained); err != nil {
			return ManifestRetirement{}, err
		}
	}
	return review, nil
}
