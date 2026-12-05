package migrate_test

import (
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
)

func TestTranslateRoutedBlueGreen(t *testing.T) {
	cfg := minimal()
	cfg.Spec.Strategy.Type = "blue-green"
	cfg.Spec.Rollback.Auto = true
	cfg.Spec.TrafficRouting = &config.TrafficRouting{Provider: "gateway", Route: "pay",
		Namespace: "payments", StableService: "pay-stable", CanaryService: "pay-green"}
	opts := options()
	opts.AutomaticRollback = true
	bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.Losses) != 0 || bundle.Artifact == nil || bundle.Strategy != deployment.StrategyBlueGreen || !bundle.AutomaticRollback {
		t.Fatalf("blue-green migration did not preserve the reviewed cutover: %+v", bundle)
	}
}

func TestTranslateGatewayInWorkloadNamespace(t *testing.T) {
	for _, tc := range []struct {
		name      string
		namespace string
		context   string
		plugin    string
		supported bool
	}{
		{name: "same namespace", namespace: "payments", supported: true},
		{name: "different namespace", namespace: "elsewhere"},
		{name: "different cluster", namespace: "payments", context: "remote"},
		{name: "plugin", namespace: "payments", plugin: "/operator/mesh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Strategy.Type = "canary"
			cfg.Spec.TrafficRouting = &config.TrafficRouting{Provider: "gateway", Route: "pay",
				Namespace: tc.namespace, Context: tc.context, Plugin: tc.plugin, StableService: "pay-stable", CanaryService: "pay-canary"}
			if tc.plugin != "" {
				cfg.Spec.TrafficRouting.Provider = ""
			}
			b, err := migrate.TranslateRolloutConfig(cfg, options())
			if err != nil {
				t.Fatal(err)
			}
			if !tc.supported {
				if len(b.Losses) != 1 || b.Losses[0].Field != "spec.trafficRouting" || b.Artifact != nil {
					t.Fatalf("unsupported route control produced deployment inputs: %+v", b)
				}
				return
			}
			if len(b.Losses) != 0 || b.Artifact == nil {
				t.Fatalf("Gateway migration was incomplete: %+v", b)
			}
			want := deployment.GatewayTraffic{Route: "pay", StableService: "pay-stable", CanaryService: "pay-canary"}
			if got := b.Environments[0].Targets[0].GatewayTraffic; got != want {
				t.Fatalf("Gateway binding = %+v, want %+v", got, want)
			}
		})
	}
}

func TestTranslateGatewayInRegisteredWorkloadCluster(t *testing.T) {
	for _, same := range []bool{true, false} {
		cfg := minimal()
		cfg.Spec.Strategy.Type = "blue-green"
		cfg.Spec.Target.Spec["context"] = "workload-context"
		cfg.Spec.Target.Spec["kubeconfig"] = "/private/test/workload"
		cfg.Spec.TrafficRouting = &config.TrafficRouting{Provider: "gateway", Route: "pay",
			Namespace: "payments", Context: "workload-context", Kubeconfig: "/private/test/workload",
			StableService: "pay-stable", CanaryService: "pay-green"}
		if !same {
			cfg.Spec.TrafficRouting.Context = "other-context"
		}
		opts := options()
		opts.Clusters = []config.Cluster{{Name: "west", Context: "workload-context", Kubeconfig: "/private/test/workload",
			NamespaceUIDs: map[string]string{"payments": "94699a4f-2ad4-43c6-bc87-87ff28360ab6"}}}
		result, err := migrate.TranslateRolloutConfig(cfg, opts)
		if err != nil {
			t.Fatal(err)
		}
		if same && (len(result.Losses) != 0 || !result.Environments[0].CanDeploy()) {
			t.Fatalf("same-cluster route failed migration: %+v", result)
		}
		if !same && (result.Release != nil || len(result.Losses) != 1 || result.Losses[0].Field != "spec.trafficRouting") {
			t.Fatalf("cross-cluster route passed migration: %+v", result)
		}
	}
}
