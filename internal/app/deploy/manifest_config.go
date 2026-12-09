package deploy

import (
	"fmt"
	"regexp"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

var kubernetesName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func manifestConfig(cfg *config.Config, binding environment.TargetBinding, kind artifact.Kind) error {
	spec := map[string]any{"releaseManifest": true}
	for key, ref := range binding.Config {
		switch key {
		case "ref", "criticality", "cluster", "prune":
			continue
		case "manifest", "container":
			// A workload declared for image releases (ADR-0012). The bundle is
			// what this release deploys (ADR-0007), so it is not used here.
			continue
		case "ignoreDifferences":
			literal, err := ref.Resolve(nil)
			if err != nil {
				return ErrUnsupportedPlan
			}
			if err := setKubernetesIgnorePaths(spec, literal); err != nil {
				return err
			}
		case "namespace", "resource", "releaseName", "healthCondition":
			value, err := ref.Resolve(nil)
			if err != nil {
				return ErrUnsupportedPlan
			}
			if key == "healthCondition" {
				if value == "" {
					continue
				}
				if !kubernetes.ValidHealthCondition(value) {
					return ErrUnsupportedPlan
				}
			}
			if key == "releaseName" {
				if kind != artifact.KindHelmChart {
					return ErrUnsupportedPlan
				}
				key = "chartRelease"
			}
			spec[key] = value
		default:
			return ErrUnsupportedPlan
		}
	}

	namespace, _ := spec["namespace"].(string)
	resource, _ := spec["resource"].(string)
	if !ValidManifestTarget(namespace, resource) {
		return fmt.Errorf("%w: expected a namespace and a named Kubernetes workload", ErrUnsupportedPlan)
	}
	if kind == artifact.KindHelmChart {
		release, _ := spec["chartRelease"].(string)
		if release == "" {
			_, release, _ = strings.Cut(resource, "/")
		}
		if !ValidHelmReleaseName(release) {
			return fmt.Errorf("%w: expected a valid Helm release name", ErrUnsupportedPlan)
		}
		spec["chartRelease"] = release
	}
	cfg.Spec.Target.Spec = spec
	return nil
}

func setKubernetesIgnorePaths(spec map[string]any, literal string) error {
	paths, err := kubernetes.DecodeIgnorePaths(literal)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupportedPlan, err)
	}
	if len(paths) > 0 {
		spec["ignoreDifferences"] = paths
	}
	return nil
}

// ValidManifestTarget checks the binding coordinates for a manifest bundle.
func ValidManifestTarget(namespace, resource string) bool {
	workload, name, _ := strings.Cut(resource, "/")
	switch workload {
	case "deployment", "statefulset", "daemonset":
		return len(namespace) <= 63 && kubernetesName.MatchString(namespace) && validWorkloadName(name)
	default:
		return false
	}
}

// ValidHelmReleaseName checks the name of a Helm release.
func ValidHelmReleaseName(name string) bool {
	return len(name) <= 53 && validWorkloadName(name)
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
