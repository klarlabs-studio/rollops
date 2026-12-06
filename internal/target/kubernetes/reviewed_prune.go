package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/security"
)

// ErrPruneChanged reports when a cleanup operation no longer matches review.
var ErrPruneChanged = errors.New("reviewed Kubernetes prune identity changed")

// ErrPrunePending reports a committed deletion that Kubernetes is finalizing.
var ErrPrunePending = errors.New("reviewed Kubernetes prune is waiting for deletion")

const pruneOwnershipAnnotation = "rollops.klarlabs.de/owner"

func releaseOwner(ref, namespace, workload string) string {
	sum := sha256.Sum256([]byte("rollops.release.owner.v1\x00" + ref + "\x00" + namespace + "\x00" + workload))
	return hex.EncodeToString(sum[:])
}

// PruneObject identifies a namespaced resource from a release.
type PruneObject struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
}

// ReviewedPrune pins the exact live incarnation and revision approved for deletion.
type ReviewedPrune struct {
	Object          PruneObject `json:"object"`
	UID             string      `json:"uid"`
	ResourceVersion string      `json:"resourceVersion"`
}

var pruneResourceNames = map[string]string{
	"v1/ConfigMap":                           "configmaps",
	"v1/Service":                             "services",
	"v1/ServiceAccount":                      "serviceaccounts",
	"networking.k8s.io/v1/Ingress":           "ingresses",
	"networking.k8s.io/v1/NetworkPolicy":     "networkpolicies",
	"autoscaling/v2/HorizontalPodAutoscaler": "horizontalpodautoscalers",
	"policy/v1/PodDisruptionBudget":          "poddisruptionbudgets",
}

func (o PruneObject) resourceName(namespace string) (string, bool) {
	resource := pruneResourceNames[o.APIVersion+"/"+o.Kind]
	return resource, resource != "" && o.validNames(namespace)
}

func (o PruneObject) validNames(namespace string) bool {
	if namespace != o.Namespace || len(namespace) > 63 ||
		!conditionDomainLabel.MatchString(namespace) || len(o.Name) > 253 {
		return false
	}
	for component := range strings.SplitSeq(o.Name, ".") {
		if len(component) > 63 || !conditionDomainLabel.MatchString(component) {
			return false
		}
	}
	return o.Name != ""
}

// pruneCandidates compares the immutable rendered inventories of consecutive
// releases. It never uses a live label selector to discover deletion candidates.
func (scope releaseManifestScope) pruneCandidates(prior, desired []byte) ([]PruneObject, error) {
	before, err := scope.inventory(prior)
	if err != nil {
		return nil, err
	}
	after, err := scope.inventory(desired)
	if err != nil {
		return nil, err
	}
	var candidates []PruneObject
	for _, key := range slices.Sorted(maps.Keys(before)) {
		if _, retained := after[key]; retained {
			continue
		}
		object := before[key]
		if _, allowed := object.resourceName(scope.namespace); !allowed {
			return nil, ErrPruneChanged
		}
		candidates = append(candidates, object)
	}
	return candidates, nil
}

type livePruneState struct {
	APIVersion string
	Kind       string
	Metadata   struct {
		Namespace, Name, UID, ResourceVersion string
		Annotations                           map[string]string
		DeletionTimestamp                     string
	}
	Spec struct {
		PersistentVolumeClaimRetentionPolicy struct {
			WhenDeleted, WhenScaled string
		}
	}
}

func readPruneState(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	object PruneObject, resource, owner string) (livePruneState, bool, error) {
	out, err := run(ctx, nil, "get", resource, object.Name, "-n", object.Namespace, "--ignore-not-found", "-o", "json")
	if err != nil {
		return livePruneState{}, false, err
	}
	if strings.TrimSpace(out) == "" {
		return livePruneState{}, false, nil
	}
	var live livePruneState
	if json.Unmarshal([]byte(out), &live) != nil || live.APIVersion != object.APIVersion ||
		live.Kind != object.Kind || live.Metadata.Namespace != object.Namespace || live.Metadata.Name != object.Name ||
		live.Metadata.Annotations[pruneOwnershipAnnotation] != owner ||
		!validPruneIdentity(live.Metadata.UID) || !validPruneIdentity(live.Metadata.ResourceVersion) {
		return livePruneState{}, false, ErrPruneChanged
	}
	return live, true, nil
}

func validPruneIdentity(value string) bool {
	return value != "" && len(value) <= 256 && !strings.ContainsAny(value, "\x00\r\n")
}

func inspectReviewedObject(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	namespace, owner string, reviewed ReviewedPrune) (string, bool, error) {
	resource, ok := reviewed.Object.resourceName(namespace)
	if !ok || owner == "" || !validPruneIdentity(reviewed.UID) || !validPruneIdentity(reviewed.ResourceVersion) {
		return "", false, ErrPruneChanged
	}
	live, found, err := readPruneState(ctx, run, reviewed.Object, resource, owner)
	if err != nil || !found {
		return "", false, err
	}
	if live.Metadata.UID != reviewed.UID {
		return "", false, ErrPruneChanged
	}
	if live.Metadata.DeletionTimestamp != "" {
		return "", false, ErrPrunePending
	}
	if live.Metadata.ResourceVersion != reviewed.ResourceVersion {
		return "", false, ErrPruneChanged
	}
	return resource, true, nil
}

func removeReviewedObject(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	namespace, owner string, reviewed ReviewedPrune, dryRun bool) error {
	resource, found, err := inspectReviewedObject(ctx, run, namespace, owner, reviewed)
	if err != nil || !found {
		return err
	}

	return deleteReviewedObject(ctx, run, resource, owner, reviewed, "Orphan", dryRun)
}

// deleteReviewedObject sends a conditional delete after the caller validates
// the resource path and ownership against the live object.
func deleteReviewedObject(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	resource, owner string, reviewed ReviewedPrune, propagation string, dryRun bool) error {
	type deleteOptions struct {
		APIVersion        string            `json:"apiVersion"`
		Kind              string            `json:"kind"`
		Preconditions     map[string]string `json:"preconditions"`
		PropagationPolicy string            `json:"propagationPolicy"`
		DryRun            []string          `json:"dryRun,omitempty"`
	}
	options := deleteOptions{
		APIVersion: "v1", Kind: "DeleteOptions", PropagationPolicy: propagation,
		Preconditions: map[string]string{"uid": reviewed.UID, "resourceVersion": reviewed.ResourceVersion},
	}
	if dryRun {
		options.DryRun = []string{"All"}
	}
	body, err := json.Marshal(options)
	if err != nil {
		return err
	}
	prefix := "/apis/"
	if reviewed.Object.APIVersion == "v1" {
		prefix = "/api/"
	}
	path := prefix + reviewed.Object.APIVersion + "/namespaces/" + reviewed.Object.Namespace + "/" + resource + "/" + reviewed.Object.Name
	_, err = run(ctx, body, "delete", "--raw", path, "-f", "-")
	if dryRun || ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	// The API can commit a delete and lose the reply. A same-name replacement
	// remains a conflict, even if it carries the same target's annotation.
	after, found, readErr := readPruneState(ctx, run, reviewed.Object, resource, owner)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if !found {
		return nil
	}
	if after.Metadata.UID == reviewed.UID && after.Metadata.DeletionTimestamp != "" {
		return ErrPrunePending
	}
	if after.Metadata.UID != reviewed.UID || after.Metadata.ResourceVersion != reviewed.ResourceVersion {
		return errors.Join(ErrPruneChanged, err)
	}
	if err == nil {
		return ErrPrunePending
	}
	return err
}

// ReviewReleasePrune dry-runs removal of supporting objects omitted from a
// new, rendered release. Both manifests are immutable snapshots.
func ReviewReleasePrune(ctx context.Context, target config.Target, previous, desired []byte) ([]ReviewedPrune, error) {
	cluster, err := releasePruneCluster(target)
	if err != nil {
		return nil, err
	}
	scope := releaseManifestScope{namespace: cluster.namespace, resource: cluster.resource}
	objects, err := scope.pruneCandidates(previous, desired)
	if err != nil {
		return nil, err
	}
	return cluster.reviewPruneObjects(ctx, cluster.run, objects)
}

// ApplyReleasePrune converges the exact reviewed cleanup. Each deletion is
// independently replayable and uses a server-side UID and revision condition.
func ApplyReleasePrune(ctx context.Context, target config.Target, reviewed []ReviewedPrune) error {
	cluster, err := releasePruneCluster(target)
	if err != nil {
		return err
	}
	return cluster.applyPruneObjects(ctx, cluster.run, reviewed)
}

func (k *kubectlCluster) applyPruneObjects(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	reviewed []ReviewedPrune) error {
	for _, object := range reviewed {
		if _, _, err := inspectReviewedObject(ctx, run, k.namespace, k.pruneOwner, object); err != nil {
			return err
		}
	}
	for _, object := range reviewed {
		if err := removeReviewedObject(ctx, run, k.namespace, k.pruneOwner, object, false); err != nil {
			return err
		}
	}
	return nil
}

func releasePruneCluster(target config.Target) (*kubectlCluster, error) {
	s := spec(target.Spec)
	if target.Kind != "kubernetes" || !s.boolVal("releaseManifest") ||
		s.str("namespace") == "" || s.str("resource") == "" || s.str("context") != "" || s.str("kubeconfig") != "" {
		return nil, ErrPruneChanged
	}
	return newKubectl(s, target.Ref, security.ConfinementFromEnv(os.Getenv))
}

func (k *kubectlCluster) reviewPruneObjects(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	objects []PruneObject) ([]ReviewedPrune, error) {
	var reviewed []ReviewedPrune
	for _, object := range objects {
		resource, allowed := object.resourceName(k.namespace)
		if !allowed {
			return nil, ErrPruneChanged
		}
		live, found, err := readPruneState(ctx, run, object, resource, k.pruneOwner)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		review := ReviewedPrune{Object: object, UID: live.Metadata.UID, ResourceVersion: live.Metadata.ResourceVersion}
		if err := removeReviewedObject(ctx, run, k.namespace, k.pruneOwner, review, true); err != nil {
			return nil, err
		}
		reviewed = append(reviewed, review)
	}
	return reviewed, nil
}
