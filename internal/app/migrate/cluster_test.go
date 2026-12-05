package migrate_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
)

func TestTranslateRegisteredKubernetesDestination(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "workload.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		bundle    bool
		duplicate bool
		mismatch  bool
	}{
		{name: "inline"},
		{name: "bundle", bundle: true},
		{name: "ambiguous registration", duplicate: true},
		{name: "different credentials", mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Target.Spec["context"] = "operator-private-context"
			cfg.Spec.Target.Spec["kubeconfig"] = "/private/creds/legacy"
			opts := options()
			ns := cfg.Spec.Target.Spec["namespace"].(string)
			opts.Clusters = []config.Cluster{{
				Name: "west", Context: "operator-private-context", Kubeconfig: "/private/creds/legacy",
				NamespaceUIDs: map[string]string{ns: "94699a4f-2ad4-43c6-bc87-87ff28360ab6"},
			}}
			if tc.duplicate {
				other := opts.Clusters[0]
				other.Name = "west-other"
				opts.Clusters = append(opts.Clusters, other)
			}
			if tc.mismatch {
				opts.Clusters[0].Kubeconfig = "/private/creds/other"
			}
			if tc.bundle {
				delete(cfg.Spec.Target.Spec, "manifest")
				cfg.Spec.Target.Spec["manifestFrom"] = map[string]any{"path": "workload.yaml"}
				opts.ConfigRoot = root
			}
			b, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.duplicate || tc.mismatch {
				if b.Release != nil || len(b.Losses) == 0 {
					t.Fatalf("unsafe destination translated: %+v", b)
				}
				for _, loss := range b.Losses {
					if strings.Contains(loss.Reason, "/private/") || strings.Contains(loss.Reason, "operator-private") {
						t.Fatalf("private destination details leaked: %+v", loss)
					}
				}
				return
			}
			if len(b.Losses) != 0 || !b.Environments[0].CanDeploy() {
				t.Fatalf("expected deployable environment, got %+v", b)
			}
			spec := b.Environments[0].Targets[0].Config
			if got, err := spec["cluster"].Resolve(nil); got != "west" || err != nil {
				t.Fatalf("cluster = %q, err=%v", got, err)
			}
			for _, key := range []string{"context", "kubeconfig", "clusterNamespaceUID"} {
				if _, exists := spec[key]; exists {
					t.Fatalf("binding contains %s", key)
				}
			}
		})
	}
}
