package migrate

import (
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
)

func translateGateway(route *config.TrafficRouting, workloadNamespace string) deployment.GatewayTraffic {
	if route.Provider != "gateway" || route.Namespace != workloadNamespace || route.Context != "" ||
		route.Kubeconfig != "" || route.Plugin != "" || route.SHA256 != "" {
		return deployment.GatewayTraffic{}
	}
	control := deployment.GatewayTraffic{Route: route.Route, StableService: route.StableService, CanaryService: route.CanaryService}
	if control.Validate() != nil {
		return deployment.GatewayTraffic{}
	}
	return control
}
