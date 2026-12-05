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
		return []Loss{{Field: field, Reason: "review target teardown separately before migrating a configuration that removes resources when its declaration disappears"}}
	}
	return nil
}
