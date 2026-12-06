package migrate

import "go.klarlabs.de/rollops/internal/config"

func kubernetesPrune(target config.Target, bundle bool) (bool, []Loss) {
	raw, specified := target.Spec["prune"]
	if !specified {
		return false, nil
	}
	enabled, ok := raw.(bool)
	if !ok {
		return false, []Loss{{Field: "spec.target.spec.prune", Reason: "supply a boolean"}}
	}
	if enabled && !bundle {
		return false, []Loss{{Field: "spec.target.spec.prune", Reason: "reviewed pruning requires a Kubernetes manifest, Kustomize, or Helm bundle"}}
	}
	return enabled, nil
}

func kubernetesReapLosses(target config.Target) []Loss {
	const field = "spec.target.spec.reapOnDelete"
	raw, exists := target.Spec["reapOnDelete"]
	if !exists {
		return nil
	}
	enabled, ok := raw.(bool)
	if !ok {
		return []Loss{{Field: field, Reason: "supply a boolean Kubernetes teardown setting"}}
	}
	if enabled {
		return []Loss{{Field: field, Reason: "declaration removal leaves workloads running in v1. Disable reapOnDelete and use rollops retire plan for an owned manifest or Helm deployment on a registered namespace"}}
	}
	return nil
}
