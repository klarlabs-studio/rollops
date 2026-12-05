package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
)

func translateGateway(route *config.TrafficRouting, workloadNamespace string, workload config.Target, cluster string) deployment.GatewayTraffic {
	context, kubeconfig := "", ""
	if cluster != "" {
		context, _ = clusterCoordinate(workload.Spec, "context")
		kubeconfig, _ = clusterCoordinate(workload.Spec, "kubeconfig")
	}
	if route.Provider != "gateway" || route.Namespace != workloadNamespace ||
		route.Context != context || route.Kubeconfig != kubeconfig || route.Plugin != "" || route.SHA256 != "" {
		return deployment.GatewayTraffic{}
	}
	control := deployment.GatewayTraffic{Route: route.Route, StableService: route.StableService, CanaryService: route.CanaryService}
	if control.Validate() != nil {
		return deployment.GatewayTraffic{}
	}
	return control
}
