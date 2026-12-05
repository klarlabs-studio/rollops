package kubernetes

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/rollops/internal/domain/digest"
)

type releaseManifestScope struct {
	namespace    string
	resource     string
	chartRelease string
}

type releaseContainer struct{ Image string }

type releaseManifestObject struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string
	Metadata   struct {
		Name, Namespace string
	}
	Spec struct {
		Template struct {
			Spec struct {
				Containers     []releaseContainer
				InitContainers []releaseContainer `yaml:"initContainers"`
			}
		}
	}
}

// ValidateReleaseManifest checks the workload scope and artifact rules before a
// bundle is registered or deployed.
func ValidateReleaseManifest(manifest []byte, namespace, resource string) error {
	return (releaseManifestScope{namespace: namespace, resource: resource}).validate(manifest)
}

func (scope releaseManifestScope) validate(manifest []byte) error {
	_, err := scope.inventory(manifest)
	return err
}

func (scope releaseManifestScope) inventory(manifest []byte) (map[string]PruneObject, error) {
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	seen := map[string]PruneObject{}
	for {
		var object *releaseManifestObject
		if err := dec.Decode(&object); err == io.EOF {
			break
		} else if err != nil {
			return nil, errors.New("expected a stream of valid Kubernetes YAML objects")
		}
		if object == nil {
			continue
		}
		if object.Metadata.Name == "" || object.Metadata.Namespace != "" && object.Metadata.Namespace != scope.namespace {
			return nil, errors.New("every object must be named and in the binding namespace")
		}
		resource := strings.ToLower(object.Kind) + "/" + object.Metadata.Name
		if _, exists := seen[resource]; exists {
			return nil, errors.New("duplicate object in manifest bundle")
		}
		seen[resource] = PruneObject{
			APIVersion: object.APIVersion, Kind: object.Kind,
			Namespace: scope.namespace, Name: object.Metadata.Name,
		}
		switch object.APIVersion + "/" + object.Kind {
		case "apps/v1/Deployment", "apps/v1/StatefulSet", "apps/v1/DaemonSet":
			if resource != scope.resource || !object.hasPinnedImages() {
				return nil, errors.New("expected the bound workload with digest-pinned images")
			}
		case "v1/Service", "v1/ConfigMap", "v1/ServiceAccount", "v1/PersistentVolumeClaim",
			"networking.k8s.io/v1/Ingress", "networking.k8s.io/v1/NetworkPolicy",
			"autoscaling/v2/HorizontalPodAutoscaler", "policy/v1/PodDisruptionBudget":
		default:
			return nil, errors.New("unsupported object kind in manifest bundle")
		}
	}
	if _, exists := seen[scope.resource]; !exists {
		return nil, errors.New("manifest bundle is missing the bound workload")
	}
	return seen, nil
}

func (o releaseManifestObject) hasPinnedImages() bool {
	pod := o.Spec.Template.Spec
	if len(pod.Containers) == 0 {
		return false
	}
	for _, containers := range [][]releaseContainer{pod.Containers, pod.InitContainers} {
		for _, container := range containers {
			name, pin, _ := strings.Cut(container.Image, "@")
			if name == "" || strings.ContainsAny(name, " \t\r\n") {
				return false
			}
			if _, err := digest.Parse(pin); err != nil {
				return false
			}
		}
	}
	return true
}
