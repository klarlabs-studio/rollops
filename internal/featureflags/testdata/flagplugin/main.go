// Command flagplugin serves the fixture for the feature flag host tests.
package main

import (
	"fmt"
	"os"

	"go.klarlabs.de/rollops/pkg/plugin"
)

func main() {
	safety := plugin.Safety{RiskClass: plugin.RiskActive}
	var err error
	if server := os.Getenv("ROLLOPS_FLAG_CAS_URL"); server != "" {
		err = plugin.ServeReviewedFlagProvider("rollops/testflag", "1.0.0", reviewedFixture{server: server}, safety)
	} else {
		manifest := plugin.NewManifest("rollops/testflag", "0.1.0").
			Capability(plugin.CapabilityFeatureFlag, "Unreviewed flag fixture").
			Tool("apply_flag", "Write a flag value", true).
			Done().Safety(safety).Build()
		err = plugin.Serve(plugin.NewServer(manifest))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "flagplugin:", err)
		os.Exit(1)
	}
}
