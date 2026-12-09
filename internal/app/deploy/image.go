package deploy

import (
	"fmt"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
)

// imageConfig adapts a single pinned OCI image to the Kubernetes driver.
func imageConfig(cfg *config.Config, binding environment.TargetBinding, a artifact.Artifact) error {
	if a.Kind != artifact.KindOCIImage {
		return ErrUnsupportedPlan
	}

	// The inline deployment keeps referenced files, mutable charts and
	// arguments that change target selection outside this compatibility path.
	options := make(map[string]string, len(binding.Config))
	for key, ref := range binding.Config {
		switch key {
		case "resource", "namespace", "manifest", "container", "healthCondition", "ignoreDifferences":
		case "ref", "criticality", "cluster":
			continue
		default:
			return ErrUnsupportedPlan
		}
		literal, err := ref.Resolve(nil)
		if err != nil {
			return ErrUnsupportedPlan
		}
		options[key] = literal
	}
	if _, err := kubernetes.ValidateInlineWorkload(options["manifest"], options["namespace"], options["resource"], options["container"]); err != nil {
		return fmt.Errorf("%w: expected an inline, single-container Deployment matching the binding: %w", ErrUnsupportedPlan, err)
	}
	image := strings.TrimPrefix(a.Locator, "oci://")
	repository, _, _ := strings.Cut(image, "@")
	if repository == "" || strings.Count(image, "@") != 1 ||
		strings.ContainsAny(repository, " \t\n\r?#") || strings.Contains(repository, "://") {
		return ErrUnsupportedPlan
	}

	cfg.Spec.Target.Spec = map[string]any{
		"resource": options["resource"], "namespace": options["namespace"],
		"manifest": options["manifest"], "image": image,
	}
	if container := options["container"]; container != "" {
		cfg.Spec.Target.Spec["container"] = container
	}
	if condition := options["healthCondition"]; condition != "" {
		if !kubernetes.ValidHealthCondition(condition) {
			return ErrUnsupportedPlan
		}
		cfg.Spec.Target.Spec["healthCondition"] = condition
	}
	if literal, present := options["ignoreDifferences"]; present {
		if err := setKubernetesIgnorePaths(cfg.Spec.Target.Spec, literal); err != nil {
			return err
		}
	}
	return nil
}

// EnvironmentStage is the engine and RBAC stage for a typed environment.
func EnvironmentStage(env environment.Environment) string {
	if env.Kind == environment.KindProduction {
		return "prod"
	}
	return env.Name
}
