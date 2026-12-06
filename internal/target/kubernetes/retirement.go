package kubernetes

import (
	"context"
	"maps"
	"slices"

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
	keys := slices.Sorted(maps.Keys(inventory))
	// Review the workload first, then its supporting objects in stable order.
	keys = append([]string{k.resource}, slices.DeleteFunc(keys, func(key string) bool { return key == k.resource })...)
	var review ManifestRetirement
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return ManifestRetirement{}, err
		}
		object := inventory[key]
		if !object.validNames(k.namespace) {
			return ManifestRetirement{}, ErrPruneChanged
		}
		if object.APIVersion == "v1" && object.Kind == "PersistentVolumeClaim" {
			review.Retained = append(review.Retained, object)
			continue
		}
		resource, allowed := object.resourceName(k.namespace)
		if key == k.resource {
			resource, allowed = retirementWorkloads[object.APIVersion+"/"+object.Kind]
		}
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
		if object.Kind == "StatefulSet" {
			policy := live.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted
			if policy != "" && policy != "Retain" {
				return ManifestRetirement{}, ErrPruneChanged
			}
		}
		review.Present = append(review.Present, ReviewedPrune{
			Object: object, UID: live.Metadata.UID, ResourceVersion: live.Metadata.ResourceVersion,
		})
	}
	return review, nil
}
