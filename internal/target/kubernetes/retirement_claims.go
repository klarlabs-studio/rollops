package kubernetes

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

type retirementClaim struct {
	Metadata struct {
		Name, Namespace, DeletionTimestamp string
		OwnerReferences                    []struct {
			Kind, Name, UID string
		}
	}
}

// checkRetirementClaims rejects claims that could be collected along with the
// workload. A retained manifest claim must be independent of any owner. A
// StatefulSet can also have claims created from its volume templates, including
// claims that still carry an owner reference from an earlier retention policy.
func checkRetirementClaims(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	root ReviewedPrune, retained []PruneObject) error {
	namespace := root.Object.Namespace
	if root.Object.Kind == "StatefulSet" {
		return checkStatefulRetirementClaims(ctx, run, root, retained)
	}
	for _, object := range retained {
		raw, err := run(ctx, nil, "get", "persistentvolumeclaims", object.Name, "-n", namespace, "--ignore-not-found", "-o", "json")
		if err != nil {
			return err
		}
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var claim retirementClaim
		if json.Unmarshal([]byte(raw), &claim) != nil || claim.Metadata.Name != object.Name ||
			claim.Metadata.Namespace != namespace || claim.Metadata.DeletionTimestamp != "" || len(claim.Metadata.OwnerReferences) != 0 {
			return ErrPruneChanged
		}
	}
	return nil
}

func checkStatefulRetirementClaims(ctx context.Context, run func(context.Context, []byte, ...string) (string, error),
	root ReviewedPrune, retained []PruneObject) error {
	raw, err := run(ctx, nil, "get", "persistentvolumeclaims", "-n", root.Object.Namespace, "-o", "json")
	if err != nil {
		return err
	}
	var list struct{ Items []retirementClaim }
	if json.Unmarshal([]byte(raw), &list) != nil || list.Items == nil {
		return ErrPruneChanged
	}
	protected := make(map[string]bool, len(retained))
	for _, object := range retained {
		protected[object.Name] = true
	}
	for _, claim := range list.Items {
		meta := claim.Metadata
		if meta.Namespace != root.Object.Namespace || meta.Name == "" {
			return ErrPruneChanged
		}
		if protected[meta.Name] && (meta.DeletionTimestamp != "" || len(meta.OwnerReferences) != 0) {
			return ErrPruneChanged
		}
		for _, owner := range meta.OwnerReferences {
			if owner.UID == root.UID || owner.Kind == "Pod" && isStatefulRetirementPod(root.Object.Name, owner.Name) {
				return ErrPruneChanged
			}
		}
	}
	return nil
}

func isStatefulRetirementPod(workload, pod string) bool {
	ordinal, match := strings.CutPrefix(pod, workload+"-")
	if !match {
		return false
	}
	index, err := strconv.ParseUint(ordinal, 10, 32)
	return err == nil && strconv.FormatUint(index, 10) == ordinal
}
