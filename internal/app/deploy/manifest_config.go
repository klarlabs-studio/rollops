package deploy

import (
	"fmt"
	"regexp"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/environment"
)

var kubernetesName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func manifestConfig(cfg *config.Config, binding environment.TargetBinding) error {
	spec := map[string]any{"releaseManifest": true}
	for key, ref := range binding.Config {
		switch key {
		case "ref", "criticality":
			continue
		case "namespace", "resource":
			value, err := ref.Resolve(nil)
			if err != nil {
				return ErrUnsupportedPlan
			}
			spec[key] = value
		default:
			return ErrUnsupportedPlan
		}
	}

	namespace, _ := spec["namespace"].(string)
	resource, _ := spec["resource"].(string)
	kind, name, _ := strings.Cut(resource, "/")
	switch kind {
	case "deployment", "statefulset", "daemonset":
	default:
		return fmt.Errorf("%w: expected a Kubernetes workload resource", ErrUnsupportedPlan)
	}
	if len(namespace) > 63 || !kubernetesName.MatchString(namespace) || !validWorkloadName(name) {
		return fmt.Errorf("%w: expected a namespace and a named Kubernetes workload", ErrUnsupportedPlan)
	}
	cfg.Spec.Target.Spec = spec
	return nil
}

func validWorkloadName(name string) bool {
	if len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if !kubernetesName.MatchString(label) {
			return false
		}
	}
	return true
}
