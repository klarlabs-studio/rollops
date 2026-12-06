package kubernetes

import (
	"context"
	"maps"
	"slices"

	"go.klarlabs.de/rollops/internal/config"
)

// ApplyManifestRetirement converges an admitted inventory against its original
// rendered release. It expects the caller to hold the durable target fence.
func ApplyManifestRetirement(ctx context.Context, target config.Target, rendered []byte, approved ManifestRetirement) error {
	cluster, err := releasePruneCluster(target)
	if err != nil {
		return err
	}
	return cluster.applyManifestRetirement(ctx, cluster.run, rendered, approved)
}

type retirementObject struct {
	ReviewedPrune
	resource string
	root     bool
}

func (k *kubectlCluster) applyManifestRetirement(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	rendered []byte, approved ManifestRetirement) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	objects, err := k.retirementObjects(rendered, approved)
	if err != nil {
		return err
	}
	// Check the entire inventory before issuing the first deletion. Recovery
	// can encounter absent objects after a previously successful deletion.
	for _, object := range objects {
		if _, err := object.inspect(ctx, run, k.pruneOwner); err != nil {
			return err
		}
	}
	for _, object := range objects {
		if object.UID == "" {
			continue
		}
		found, err := object.inspect(ctx, run, k.pruneOwner)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		propagation := "Orphan"
		if object.root {
			if err := checkRetirementClaims(ctx, run, object.ReviewedPrune, approved.Retained); err != nil {
				return err
			}
			propagation = "Foreground"
		}
		if err := deleteReviewedObject(ctx, run, object.resource, k.pruneOwner, object.ReviewedPrune, propagation, false); err != nil {
			return err
		}
	}
	// Confirm that none of the reviewed or already-absent names came back
	// while we were operating on a different resource.
	for _, object := range objects {
		found, err := object.inspect(ctx, run, k.pruneOwner)
		if err != nil {
			return err
		}
		if found {
			return ErrPruneChanged
		}
	}
	return ctx.Err()
}

func (k *kubectlCluster) retirementObjects(rendered []byte, approved ManifestRetirement) ([]retirementObject, error) {
	scope := releaseManifestScope{namespace: k.namespace, resource: k.resource}
	inventory, err := scope.inventory(rendered)
	if err != nil || k.namespaceUID == "" || k.pruneOwner == "" ||
		len(inventory) != len(approved.Present)+len(approved.Absent)+len(approved.Retained) {
		return nil, ErrPruneChanged
	}
	reviewed := make(map[PruneObject]ReviewedPrune, len(inventory))
	for _, object := range approved.Present {
		if !validPruneIdentity(object.UID) || !validPruneIdentity(object.ResourceVersion) {
			return nil, ErrPruneChanged
		}
		reviewed[object.Object] = object
	}
	for _, object := range approved.Absent {
		reviewed[object] = ReviewedPrune{Object: object}
	}
	for _, object := range approved.Retained {
		if !retainedRetirementObject(object) {
			return nil, ErrPruneChanged
		}
		reviewed[object] = ReviewedPrune{Object: object}
	}
	if len(reviewed) != len(inventory) {
		return nil, ErrPruneChanged
	}
	objects := make([]retirementObject, 0, len(inventory))
	for _, key := range retirementKeys(inventory, k.resource) {
		object := inventory[key]
		binding, ok := reviewed[object]
		if !ok || !object.validNames(k.namespace) {
			return nil, ErrPruneChanged
		}
		if retainedRetirementObject(object) {
			if !slices.Contains(approved.Retained, object) {
				return nil, ErrPruneChanged
			}
			continue
		}
		root := key == k.resource
		resource, allowed := retirementResource(object, k.namespace, root)
		if !allowed {
			return nil, ErrPruneChanged
		}
		objects = append(objects, retirementObject{ReviewedPrune: binding, resource: resource, root: root})
	}
	return objects, nil
}

func (object retirementObject) inspect(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	owner string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	live, found, err := readPruneState(ctx, run, object.Object, object.resource, owner)
	if err != nil || !found {
		return false, err
	}
	if object.UID == "" || live.Metadata.UID != object.UID {
		return false, ErrPruneChanged
	}
	if live.Metadata.DeletionTimestamp != "" {
		return false, ErrPrunePending
	}
	if live.Metadata.ResourceVersion != object.ResourceVersion || !live.retainsRetirementClaims() {
		return false, ErrPruneChanged
	}
	return true, nil
}

func retirementKeys(inventory map[string]PruneObject, root string) []string {
	keys := slices.Sorted(maps.Keys(inventory))
	return append([]string{root}, slices.DeleteFunc(keys, func(key string) bool { return key == root })...)
}

func retainedRetirementObject(object PruneObject) bool {
	return object.APIVersion == "v1" && object.Kind == "PersistentVolumeClaim"
}

func retirementResource(object PruneObject, namespace string, root bool) (string, bool) {
	if root {
		name, found := retirementWorkloads[object.APIVersion+"/"+object.Kind]
		return name, found
	}
	return object.resourceName(namespace)
}

func (live livePruneState) retainsRetirementClaims() bool {
	if live.Kind != "StatefulSet" {
		return true
	}
	policy := live.Spec.PersistentVolumeClaimRetentionPolicy
	return (policy.WhenDeleted == "" || policy.WhenDeleted == "Retain") &&
		(policy.WhenScaled == "" || policy.WhenScaled == "Retain")
}
