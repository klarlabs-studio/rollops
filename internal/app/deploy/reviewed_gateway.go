package deploy

import (
	"encoding/json"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/engine"
)

const gatewayExposurePath = "gateway.exposure"

func gatewayChanges(review engine.GatewayReview, strategy deployment.Strategy) ([]plan.Change, error) {
	baseline, err := json.Marshal(review.Baseline)
	if err != nil {
		return nil, err
	}
	exposure := "reviewed canary steps"
	if strategy == deployment.StrategyBlueGreen {
		exposure = "one cutover on promotion"
	}
	return []plan.Change{
		{Path: "gateway.route", To: review.Namespace + "/" + review.Control.Route},
		{Path: "gateway.stableService", To: review.Control.StableService},
		{Path: "gateway.canaryService", To: review.Control.CanaryService},
		{Path: "gateway.workload", To: review.Workload},
		{Path: "gateway.topology", To: review.Topology},
		{Path: gatewayExposurePath, From: string(baseline), To: exposure},
	}, nil
}

func readReviewedGateway(changes []plan.Change, control deployment.GatewayTraffic, target config.Target, strategy deployment.Strategy) (*engine.GatewayReview, []plan.Change, error) {
	if control == (deployment.GatewayTraffic{}) {
		return nil, nil, nil
	}
	namespace, _ := target.Spec["namespace"].(string)
	resource, _ := target.Spec["resource"].(string)
	review := engine.GatewayReview{Control: control, Namespace: namespace, Workload: strings.TrimPrefix(resource, "deployment/")}
	review.Cluster, _ = target.Spec["cluster"].(string)
	review.NamespaceUID, _ = target.Spec["clusterNamespaceUID"].(string)
	for _, change := range changes {
		switch change.Path {
		case "gateway.topology":
			review.Topology = change.To
		case gatewayExposurePath:
			if json.Unmarshal([]byte(change.From), &review.Baseline) != nil {
				return nil, nil, plan.ErrPlanStale
			}
		}
	}
	if _, err := digest.Parse(review.Topology); err != nil || !review.Baseline.Valid() {
		return nil, nil, plan.ErrPlanStale
	}
	expected, err := gatewayChanges(review, strategy)
	return &review, expected, err
}
