package deployment

import (
	"fmt"
	"regexp"
	"strings"
)

// GatewayTraffic names one HTTPRoute backend pair in the workload namespace.
type GatewayTraffic struct {
	Route         string `json:"route"`
	StableService string `json:"stableService"`
	CanaryService string `json:"canaryService"`
}

var gatewayDNSLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Validate checks that the route and Services can be addressed unambiguously.
func (g GatewayTraffic) Validate() error {
	if len(g.Route) == 0 || len(g.Route) > 253 {
		return fmt.Errorf("deployment: invalid Gateway route name")
	}
	for component := range strings.SplitSeq(g.Route, ".") {
		if !gatewayDNSLabel.MatchString(component) {
			return fmt.Errorf("deployment: invalid Gateway route name")
		}
	}
	if !gatewayDNSLabel.MatchString(g.StableService) || !gatewayDNSLabel.MatchString(g.CanaryService) ||
		g.StableService == g.CanaryService {
		return fmt.Errorf("deployment: Gateway traffic requires distinct stable and canary Services")
	}
	return nil
}
