package deploy

import (
	"context"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
)

// legacyConfig is the adapter for a single OCI image in the existing Kubernetes
// target. Other artifact formats, target contracts and strategies have their
// own rollout semantics and need their own adapters.
func (s DeploymentService) legacyConfig(ctx context.Context, env environment.Environment, rel release.Release, strategy deployment.Strategy) (*config.Config, string, error) {
	if env.ProjectID != rel.ProjectID {
		return nil, "", ErrCrossProject
	}
	if !env.CanDeploy() || len(env.Targets) != 1 || strategy != deployment.StrategyRolling || len(rel.Artifacts) != 1 {
		return nil, "", ErrUnsupportedPlan
	}
	binding := env.Targets[0]
	if binding.Driver != "kubernetes" {
		return nil, "", ErrUnsupportedPlan
	}

	// The inline deployment keeps referenced files, mutable charts and
	// arguments that change target selection outside this compatibility path.
	options := make(map[string]string, len(binding.Config))
	for key, ref := range binding.Config {
		switch key {
		case "resource", "namespace", "manifest", "ref", "criticality":
		default:
			return nil, "", ErrUnsupportedPlan
		}
		literal, err := ref.Resolve(nil)
		if err != nil {
			return nil, "", ErrUnsupportedPlan
		}
		options[key] = literal
	}
	if _, ok := SingleDeploymentImage(options["manifest"], options["namespace"], options["resource"]); !ok || options["namespace"] == "" || strings.TrimSpace(options["ref"]) == "" {
		return nil, "", fmt.Errorf("%w: expected an inline, single-container Deployment matching the binding", ErrUnsupportedPlan)
	}
	criticality := options["criticality"]
	switch criticality {
	case "":
		criticality = "medium"
	case "low", "medium", "high", "critical":
	default:
		return nil, "", ErrUnsupportedPlan
	}
	appID, ok := rel.ArtifactFor("app")
	if !ok {
		return nil, "", ErrUnsupportedPlan
	}
	a, err := s.repos.Artifacts().Get(ctx, appID)
	if err != nil {
		return nil, "", err
	}
	if a.ProjectID != env.ProjectID || a.Kind != artifact.KindOCIImage || a.Validate() != nil {
		return nil, "", ErrUnsupportedPlan
	}

	image := strings.TrimPrefix(a.Locator, "oci://")
	repository, _, _ := strings.Cut(image, "@")
	if repository == "" || strings.Count(image, "@") != 1 ||
		strings.ContainsAny(repository, " \t\n\r?#") || strings.Contains(repository, "://") {
		return nil, "", ErrUnsupportedPlan
	}

	return &config.Config{
		APIVersion: config.SchemaVersion, Kind: config.Kind,
		Metadata: config.Metadata{Name: binding.Name, Labels: map[string]string{engine.LabelVersion: rel.Version}},
		Spec: config.Spec{
			Target: config.Target{
				Kind: binding.Driver, Ref: options["ref"], Env: EnvironmentStage(env), Criticality: criticality,
				Spec: map[string]any{
					"resource": options["resource"], "namespace": options["namespace"],
					"manifest": options["manifest"], "image": image,
				},
			},
			Strategy: config.Strategy{Type: string(strategy)},
		},
	}, a.Digest.String(), nil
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
