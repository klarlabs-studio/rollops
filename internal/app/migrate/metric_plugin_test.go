package migrate_test

import (
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
)

func TestTranslateMetricPluginCheck(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, alias, pin, aggregation string
		wantCheck                     bool
	}{
		{name: "pinned scalar plugin", alias: "checkout-metrics", pin: strings.Repeat("a", 64), wantCheck: true},
		{name: "no operator alias", pin: strings.Repeat("a", 64)},
		{name: "missing checksum", alias: "checkout-metrics"},
		{name: "series reduction", alias: "checkout-metrics", pin: strings.Repeat("a", 64), aggregation: "max"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Analysis = &config.Analysis{Provider: "datadog", Plugin: "/fixtures/private/path", SHA256: tt.pin,
				Metrics:   []config.AnalysisMetric{{Name: "signal", Query: "fixture_query", Aggregation: tt.aggregation}},
				Condition: "signal < 0.02", Count: 3, Interval: "5s"}
			opts := options()
			opts.MetricPluginProvider = tt.alias
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.wantCheck {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != "spec.analysis" || bundle.Release != nil {
					t.Fatalf("expected a migration loss: %+v", bundle.Losses)
				}
				return
			}
			check := bundle.Environments[0].Targets[0].MetricPlugin
			if len(bundle.Losses) != 0 || bundle.Release == nil || check == nil || check.Provider != tt.alias || check.Metrics[0].Query != "fixture_query" {
				t.Fatalf("expected a complete migration: %+v", bundle.Losses)
			}
			entry := bundle.MetricProvider
			if entry == nil || entry.Name != tt.alias || entry.SHA256 != tt.pin || entry.TargetRef != cfg.Spec.Target.Ref {
				t.Fatalf("expected the pinned provider registration: %+v", entry)
			}
		})
	}
}
