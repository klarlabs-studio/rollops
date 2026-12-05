package migrate_test

import (
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
)

func TestTranslateDatabaseHooksOnlyFromMatchingScopedRegistration(t *testing.T) {
	for _, tc := range []struct {
		name             string
		registeredTarget string
		duplicate        bool
		wantLoss         bool
	}{
		{name: "exact registered commands"},
		{name: "other target", registeredTarget: "other/prod/app", wantLoss: true},
		{name: "ambiguous command", duplicate: true, wantLoss: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, opts := minimal(), options()
			up := []string{"/opt/operator/schema", "expand"}
			down := []string{"/opt/operator/schema", "restore"}
			cfg.Spec.Database = &config.Database{Migrate: &config.DatabaseRollback{Command: up, Timeout: "30s"}, BackwardCompatible: true}
			cfg.Spec.Rollback.Database = &config.DatabaseRollback{Command: down}
			ref := cfg.Spec.Target.Ref
			if tc.registeredTarget != "" {
				ref = tc.registeredTarget
			}
			opts.DatabaseCommands = config.DatabaseCommands{
				"checkout-expand":  {ref: up},
				"checkout-restore": {ref: down},
			}
			if tc.duplicate {
				opts.DatabaseCommands["other-expand"] = map[string][]string{ref: up}
			}
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLoss {
				if len(bundle.Losses) == 0 || bundle.Release != nil {
					t.Fatalf("unsafe migration produced a release definition: %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || bundle.Release == nil {
				t.Fatalf("registered hooks did not migrate: %+v", bundle)
			}
			hooks := bundle.Release.Database
			if hooks.Forward.Command != "checkout-expand" || hooks.Reverse.Command != "checkout-restore" ||
				!hooks.BackwardCompatible || hooks.When != "pre-deploy" {
				t.Fatalf("database hooks = %+v", hooks)
			}
		})
	}
}
