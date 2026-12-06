// Package trafficrouting manages exposure for reviewed Gateway API deployments.
package trafficrouting

// Change identifies the route and workload Services controlled by a deployment.
type Change struct {
	Route         string
	Namespace     string
	StableService string
	CanaryService string
}
