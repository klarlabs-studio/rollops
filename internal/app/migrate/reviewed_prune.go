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
