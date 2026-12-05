package migrate_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
)

func TestTranslateKubernetesHealthCondition(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "workload.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		bundle    bool
		condition any
		want      string
	}{
		{name: "inline image", condition: "Available", want: "Available"},
		{name: "manifest bundle", bundle: true, condition: "workloads.example.com/Ready", want: "workloads.example.com/Ready"},
		{name: "empty uses default", condition: ""},
		{name: "non-string", condition: true},
		{name: "invalid condition name", condition: "secret:operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Target.Spec["healthCondition"] = tc.condition
			opts := options()
			if tc.bundle {
				delete(cfg.Spec.Target.Spec, "manifest")
				cfg.Spec.Target.Spec["manifestFrom"] = map[string]any{"path": "workload.yaml"}
				opts.ConfigRoot = root
			}
			b, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" && tc.condition != "" {
				if b.Release != nil || !slices.ContainsFunc(b.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.target.spec.healthCondition"
				}) {
					t.Fatalf("expected a blocking condition loss, got %+v", b)
				}
				return
			}
			if len(b.Losses) > 0 || !b.Environments[0].CanDeploy() {
				t.Fatalf("expected a deployable environment, got %+v", b)
			}
			ref, present := b.Environments[0].Targets[0].Config["healthCondition"]
			if tc.want == "" {
				if present {
					t.Fatal("empty health condition changed the target binding")
				}
				return
			}
			if got, err := ref.Resolve(nil); err != nil || got != tc.want {
				t.Fatalf("health condition = %q, err=%v, want %q", got, err, tc.want)
			}
		})
	}
}
