package trafficrouting

import (
	"context"
	"encoding/json"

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
	} `json:"spec"`
}

type gatewayWorkload struct {
	Metadata gatewayObjectIdentity `json:"metadata"`
	Spec     struct {
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Template struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"template"`
	} `json:"spec"`
}

// InspectWorkload verifies that the route's canary Service selects the
// deployment and that the stable Service cannot select the same workload.
// The digest binds the identities and selectors across plan and execution.
func (r *gatewayRouter) InspectWorkload(ctx context.Context, change Change, deploymentName string) (string, error) {
	var topology struct {
		Stable   gatewayService
		Canary   gatewayService
		Workload gatewayWorkload
	}
	if err := r.readGatewayObject(ctx, change.Namespace, "services", change.StableService, &topology.Stable); err != nil {
		return "", err
	}
	if err := r.readGatewayObject(ctx, change.Namespace, "services", change.CanaryService, &topology.Canary); err != nil {
		return "", err
	}
	if err := r.readGatewayObject(ctx, change.Namespace, "deployments.apps", deploymentName, &topology.Workload); err != nil {
		return "", err
	}
	for _, meta := range []gatewayObjectIdentity{topology.Stable.Metadata, topology.Canary.Metadata, topology.Workload.Metadata} {
		if meta.Namespace != change.Namespace || meta.UID == "" {
			return "", ErrGatewayChanged
		}
	}
	stable := topology.Stable.Spec.Selector
	canary := topology.Canary.Spec.Selector
	workload := topology.Workload.Spec.Selector.MatchLabels
	if !selectorMatches(workload, canary) || !selectorMatches(canary, topology.Workload.Spec.Template.Metadata.Labels) ||
		!selectorsDisjoint(stable, workload) || !selectorsDisjoint(stable, canary) {
		return "", ErrGatewayChanged
	}
	body, err := json.Marshal(topology)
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
