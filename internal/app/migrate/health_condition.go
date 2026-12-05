package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

func healthCondition(target config.Target) (string, []Loss) {
	raw, present := target.Spec["healthCondition"]
	if !present {
		return "", nil
	}
	condition, ok := raw.(string)
	if !ok || (condition != "" && !kubernetes.ValidHealthCondition(condition)) {
		return "", []Loss{{
			Field: "spec.target.spec.healthCondition", Reason: "supply a literal Kubernetes status condition type",
		}}
	}
	return condition, nil
}
