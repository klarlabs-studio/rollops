package trafficrouting

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestReviewedGatewayWorkloadIsolation(t *testing.T) {
	const stable = `{"metadata":{"namespace":"prod","uid":"stable"},"spec":{"selector":{"app":"web","track":"stable"}}}`
	const canary = `{"metadata":{"namespace":"prod","uid":"canary"},"spec":{"selector":{"app":"web","track":"canary"}}}`
	const workload = `{"metadata":{"namespace":"prod","uid":"workload"},"spec":{"selector":{"matchLabels":{"app":"web","track":"canary"}},"template":{"metadata":{"labels":{"app":"web","track":"canary"}}}}}`
	for _, tc := range []struct {
		name, stable, canary, workload string
		wantError                      bool
	}{
		{name: "separate", stable: stable, canary: canary, workload: workload},
		{name: "shared selector", stable: strings.ReplaceAll(stable, `,"track":"stable"`, ""), canary: canary, workload: workload, wantError: true},
		{name: "selectorless canary", stable: stable, canary: strings.ReplaceAll(canary, `"app":"web","track":"canary"`, ""), workload: workload, wantError: true},
		{name: "canary selects other track", stable: stable, canary: strings.ReplaceAll(canary, `"track":"canary"`, `"track":"staging"`), workload: workload, wantError: true},
		{name: "zero replica canary", stable: stable, canary: canary, workload: strings.ReplaceAll(workload, `"spec":{`, `"spec":{"replicas":0,`), wantError: true},
		{name: "canary selector covers stable track", stable: stable, canary: strings.ReplaceAll(canary, `,"track":"canary"`, ""), workload: workload, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &gatewayRouter{run: func(_ context.Context, _ []byte, args ...string) (string, error) {
				if args[0] != "get" || args[3] != "-n" || args[4] != "prod" {
					t.Fatalf("unexpected Kubernetes request: %v", args)
				}
				switch args[2] {
				case "stable":
					return tc.stable, nil
				case "canary":
					return tc.canary, nil
				case "web":
					return tc.workload, nil
				}
				t.Fatalf("unexpected resource: %v", args)
				return "", nil
			}}
			change := Change{Namespace: "prod", StableService: "stable", CanaryService: "canary"}
			topology, err := r.InspectWorkload(t.Context(), change, "web")
			if tc.wantError && !errors.Is(err, ErrGatewayChanged) || !tc.wantError && (err != nil || topology.Topology == "" || topology.Workload == "") {
				t.Fatalf("inspect topology = %+v, %v", topology, err)
			}
		})
	}
}
