package deploy

import (
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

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
		case "resource", "namespace", "manifest", "healthCondition", "ignoreDifferences":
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
	if _, ok := SingleDeploymentImage(options["manifest"], options["namespace"], options["resource"]); !ok || options["namespace"] == "" {
		return fmt.Errorf("%w: expected an inline, single-container Deployment matching the binding", ErrUnsupportedPlan)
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

// SingleDeploymentImage checks the inline Kubernetes contract shared by the
// typed planner and the legacy migration preview. The image may be empty
// when the caller provides a separate override.
func SingleDeploymentImage(manifest, namespace, resource string) (string, bool) {
	var doc struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string
		Metadata   struct {
			Name, Namespace string
			Labels          map[string]string
		}
		Spec struct {
			Replicas *int
			Selector struct {
				MatchLabels map[string]string `yaml:"matchLabels"`
			}
			Template struct {
				Metadata struct{ Labels map[string]string }
				Spec     struct {
					Containers []struct {
						Name, Image string
						Ports       []struct {
							Name          string
							ContainerPort int `yaml:"containerPort"`
							Protocol      string
						}
					}
				}
			}
		}
	}
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		return "", false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return "", false
	}
	pod := doc.Spec.Template.Spec
	if doc.APIVersion != "apps/v1" || doc.Kind != "Deployment" ||
		doc.Metadata.Namespace != namespace || doc.Metadata.Name == "" ||
		"deployment/"+doc.Metadata.Name != resource || len(pod.Containers) != 1 ||
		pod.Containers[0].Name == "" {
		return "", false
	}
	return pod.Containers[0].Image, true
}

// EnvironmentStage is the engine and RBAC stage for a typed environment.
func EnvironmentStage(env environment.Environment) string {
	if env.Kind == environment.KindProduction {
		return "prod"
	}
	return env.Name
}
