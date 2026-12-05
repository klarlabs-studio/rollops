package trafficrouting

import (
	"context"
	"encoding/json"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/rollops/internal/domain/digest"
)

type gatewayObjectIdentity struct {
	Namespace string `json:"namespace"`
	UID       string `json:"uid"`
}

type gatewayService struct {
	Metadata gatewayObjectIdentity `json:"metadata"`
	Spec     struct {
		Selector map[string]string `json:"selector"`
		Ports    []json.RawMessage `json:"ports"`
		Type     string            `json:"type"`
	} `json:"spec"`
}

type gatewayWorkloadSpec struct {
	Replicas *int `json:"replicas,omitempty"`
	Selector struct {
		MatchLabels      map[string]string `json:"matchLabels" yaml:"matchLabels"`
		MatchExpressions []any             `json:"matchExpressions,omitempty" yaml:"matchExpressions"`
	} `json:"selector"`
	Template struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	} `json:"template"`
}

type gatewayWorkload struct {
	Metadata gatewayObjectIdentity `json:"metadata"`
	Spec     gatewayWorkloadSpec   `json:"spec"`
}

// GatewayWorkloadObservation binds the live workload shape and topology.
type GatewayWorkloadObservation struct {
	Topology string
	Workload string
}

// GatewayManifestWorkload identifies the selector and labels of the reviewed
// inline workload. The image may change without changing this identity.
func GatewayManifestWorkload(manifest string) (string, error) {
	var workload gatewayWorkload
	if yaml.Unmarshal([]byte(manifest), &workload) != nil || !workload.Spec.supported() {
		return "", ErrGatewayChanged
	}
	workload.Spec.Replicas = nil
	return hashGatewayObject(workload.Spec)
}

func (s gatewayWorkloadSpec) supported() bool {
	return len(s.Selector.MatchLabels) > 0 && len(s.Selector.MatchExpressions) == 0 &&
		(s.Replicas == nil || *s.Replicas > 0)
}

// InspectWorkload verifies that the route's canary Service selects the
// deployment and that the stable Service cannot select the same workload.
// The digest binds the identities and selectors across plan and execution.
func (r *gatewayRouter) InspectWorkload(ctx context.Context, change Change, deploymentName string) (GatewayWorkloadObservation, error) {
	var topology struct {
		Stable   gatewayService
		Canary   gatewayService
		Workload gatewayWorkload
	}
	if err := r.readGatewayObject(ctx, change.Namespace, "services", change.StableService, &topology.Stable); err != nil {
		return GatewayWorkloadObservation{}, err
	}
	if err := r.readGatewayObject(ctx, change.Namespace, "services", change.CanaryService, &topology.Canary); err != nil {
		return GatewayWorkloadObservation{}, err
	}
	if err := r.readGatewayObject(ctx, change.Namespace, "deployments.apps", deploymentName, &topology.Workload); err != nil {
		return GatewayWorkloadObservation{}, err
	}
	for _, meta := range []gatewayObjectIdentity{topology.Stable.Metadata, topology.Canary.Metadata, topology.Workload.Metadata} {
		if meta.Namespace != change.Namespace || meta.UID == "" {
			return GatewayWorkloadObservation{}, ErrGatewayChanged
		}
	}
	stable := topology.Stable.Spec.Selector
	canary := topology.Canary.Spec.Selector
	workload := topology.Workload.Spec.Selector.MatchLabels
	if !topology.Workload.Spec.supported() || !selectorMatches(workload, canary) || !selectorMatches(canary, topology.Workload.Spec.Template.Metadata.Labels) ||
		!selectorsDisjoint(stable, workload) || !selectorsDisjoint(stable, canary) {
		return GatewayWorkloadObservation{}, ErrGatewayChanged
	}
	topology.Workload.Spec.Replicas = nil
	binding, err := hashGatewayObject(topology)
	if err != nil {
		return GatewayWorkloadObservation{}, ErrGatewayChanged
	}
	workloadDigest, err := hashGatewayObject(topology.Workload.Spec)
	return GatewayWorkloadObservation{Topology: binding, Workload: workloadDigest}, err
}

func hashGatewayObject(value any) (string, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return "", ErrGatewayChanged
	}
	return digest.Of(body).String(), nil
}

func (r *gatewayRouter) readGatewayObject(ctx context.Context, namespace, resource, name string, into any) error {
	raw, err := r.run(ctx, nil, "get", resource, name, "-n", namespace, "-o", "json")
	if err != nil {
		return ErrGatewayUnavailable
	}
	if json.Unmarshal([]byte(raw), into) != nil {
		return ErrGatewayChanged
	}
	return nil
}

func selectorMatches(selector, labels map[string]string) bool {
	for k, v := range selector {
		if label, ok := labels[k]; !ok || label != v {
			return false
		}
	}
	return len(selector) > 0
}

func selectorsDisjoint(selector, other map[string]string) bool {
	for k, v := range selector {
		if value, ok := other[k]; ok && value != v {
			return true
		}
	}
	return false
}
