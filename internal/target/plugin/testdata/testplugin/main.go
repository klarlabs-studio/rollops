// This fixture represents a plugin built before Target v1.
package main

import "go.klarlabs.de/rollops/pkg/plugin"

func main() {
	manifest := plugin.NewManifest("rollops/testplugin", "1.0.0").
		Capability(plugin.CapabilityTarget, "Deployment target").
		Tool("apply", "Deploy desired state", true).
		Tool("observe", "Report live fingerprint", false).
		Tool("health", "Report health", false).
		Done().
		Safety(plugin.Safety{RiskClass: plugin.RiskActive}).
		Build()
	if err := plugin.Serve(plugin.NewServer(manifest)); err != nil {
		panic(err)
	}
}
