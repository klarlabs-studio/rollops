package migrate_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
)

func TestTranslateKubernetesDriftExclusions(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "workload.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		bundle  bool
		paths   any
		literal string
	}{
		{name: "inline", paths: []string{"/spec/replicas"}, literal: `["/spec/replicas"]`},
		{name: "bundle", bundle: true, paths: []any{"spec.template.spec.containers.0.resources", "/spec/replicas"}, literal: `["/spec/replicas","spec.template.spec.containers.0.resources"]`},
		{name: "empty", paths: []any{}, literal: "[]"},
		{name: "wrong type", paths: "/spec/replicas"},
		{name: "malformed path", paths: []any{"/spec/~2bad"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Target.Spec["ignoreDifferences"] = tc.paths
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
			if tc.literal == "" {
				if b.Release != nil || !slices.ContainsFunc(b.Losses, func(loss migrate.Loss) bool {
					return loss.Field == "spec.target.spec.ignoreDifferences"
				}) {
					t.Fatalf("expected a blocking drift-exclusion loss, got %+v", b)
				}
				return
			}
			if len(b.Losses) > 0 || !b.Environments[0].CanDeploy() {
				t.Fatalf("expected a deployable environment, got %+v", b)
			}
			ref, present := b.Environments[0].Targets[0].Config["ignoreDifferences"]
			if tc.literal == "[]" {
				if present {
					t.Fatal("empty exclusions changed the target binding")
				}
				return
			}
			if got, err := ref.Resolve(nil); !present || err != nil || got != tc.literal {
				t.Fatalf("ignoreDifferences = %q, err=%v, want %q", got, err, tc.literal)
			}
		})
	}
}
