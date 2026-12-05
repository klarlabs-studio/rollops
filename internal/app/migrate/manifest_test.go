package migrate_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
)

func TestTranslateReferencedManifest(t *testing.T) {
	root := t.TempDir()
	manifestPath := filepath.Join(root, "workload.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "workload.yaml")
	if err := os.WriteFile(outside, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "foreign.yaml"), []byte(manifest+"---\napiVersion: v1\nkind: Secret\nmetadata: {name: outside, namespace: payments}\n"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, path string
		wantLoss   string
	}{
		{name: "local", path: "workload.yaml"},
		{name: "absolute", path: outside, wantLoss: "spec.target.spec.manifestFrom.path"},
		{name: "symlink escape", path: "escape.yaml", wantLoss: "spec.target.spec.manifestFrom.path"},
		{name: "traversal", path: "../outside.yaml", wantLoss: "spec.target.spec.manifestFrom.path"},
		{name: "secret object", path: "foreign.yaml", wantLoss: "spec.target.spec.manifestFrom.path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			delete(cfg.Spec.Target.Spec, "manifest")
			cfg.Spec.Target.Spec["manifestFrom"] = map[string]any{"path": tc.path}
			opts := options()
			opts.ConfigRoot = root
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLoss != "" {
				if bundle.Artifact != nil || bundle.Release != nil || !slices.ContainsFunc(bundle.Losses, func(loss migrate.Loss) bool {
					return loss.Field == tc.wantLoss
				}) {
					t.Fatalf("expected blocking loss for %s: %+v", tc.wantLoss, bundle)
				}
				return
			}
			if len(bundle.Losses) > 0 || bundle.Artifact == nil || bundle.Artifact.Kind != artifact.KindManifestBundle ||
				bundle.Artifact.Locator != "file:workload.yaml" || bundle.Artifact.Digest != digest.Of([]byte(manifest)) ||
				bundle.Artifact.Size != int64(len(manifest)) || !bundle.Environments[0].CanDeploy() {
				t.Fatalf("expected deployable manifest bundle, got %+v", bundle)
			}
		})
	}
}
