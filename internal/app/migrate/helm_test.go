package migrate_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
)

func TestTranslateReferencedHelmArchive(t *testing.T) {
	root := t.TempDir()
	chart := localChart(t)
	if err := os.WriteFile(filepath.Join(root, "payments.tgz"), chart, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "invalid.tgz"), []byte("not an archive"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		chart     string
		namespace string
		values    []any
		archive   string
		repo      string
		inline    bool
		blocked   bool
	}{
		{name: "local chart", chart: "./payments.tgz", namespace: "payments"},
		{name: "release namespace differs", chart: "./payments.tgz", namespace: "other", blocked: true},
		{name: "release namespace unspecified", chart: "./payments.tgz", blocked: true},
		{name: "external values", chart: "./payments.tgz", namespace: "payments", values: []any{"prod.yaml"}, blocked: true},
		{name: "remote chart", chart: "oci://registry.example/payments", namespace: "payments", blocked: true},
		{name: "reviewed replacement for external values", chart: "./payments", namespace: "payments", values: []any{"private-values.yaml"}, archive: "./payments.tgz"},
		{name: "reviewed replacement for remote chart", chart: "payments", namespace: "payments", repo: "https://unreachable.invalid/charts", archive: "payments.tgz"},
		{name: "invalid reviewed replacement beside valid source", chart: "./payments.tgz", namespace: "payments", archive: "invalid.tgz", blocked: true},
		{name: "reviewed replacement escapes the root", chart: "./payments.tgz", namespace: "payments", archive: "../payments.tgz", blocked: true},
		{name: "reviewed replacement retains the namespace requirement", chart: "./payments.tgz", namespace: "other", archive: "payments.tgz", blocked: true},
		{name: "reviewed replacement for inline values", chart: "payments", namespace: "payments", repo: "https://unreachable.invalid/charts", archive: "payments.tgz", inline: true},
		{name: "inline values without reviewed package", chart: "payments", namespace: "payments", inline: true, blocked: true},
		{name: "package missing", chart: "missing.tgz", namespace: "payments", blocked: true},
		{name: "package invalid", chart: "invalid.tgz", namespace: "payments", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			h := map[string]any{"chart": tc.chart, "releaseName": "custom"}
			if tc.namespace != "" {
				h["namespace"] = tc.namespace
			}
			if tc.values != nil {
				h["values"] = tc.values
			}
			if tc.repo != "" {
				h["repo"] = tc.repo
				h["version"] = "1.2.3"
			}
			delete(cfg.Spec.Target.Spec, "manifest")
			if tc.inline {
				h["values"] = map[string]any{"image": map[string]any{"tag": "reviewed"}}
				cfg.Spec.Target.Spec["helm"] = h
			} else {
				cfg.Spec.Target.Spec["manifestFrom"] = map[string]any{"helm": h}
			}
			opts := options()
			opts.ConfigRoot = root
			opts.HelmArtifactPath = tc.archive
			got, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.blocked {
				if len(got.Losses) == 0 || got.Artifact != nil || got.Release != nil {
					t.Fatalf("expected blocking migration loss: %+v", got)
				}
				return
			}
			if len(got.Losses) != 0 || got.Artifact == nil || got.Artifact.Kind != artifact.KindHelmChart ||
				got.Artifact.Digest != digest.Of(chart) || got.Artifact.Locator != "file:payments.tgz" ||
				got.Artifact.Size != int64(len(chart)) {
				t.Fatalf("expected registered chart archive: %+v", got)
			}
			name, err := got.Environments[0].Targets[0].Config["releaseName"].Resolve(nil)
			if err != nil || name != "custom" {
				t.Fatalf("release name = %q, %v", name, err)
			}
		})
	}
}

func localChart(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	tarball := tar.NewWriter(z)
	metadata := []byte("apiVersion: v2\nname: payments\nversion: 0.1.0\n")
	if err := tarball.WriteHeader(&tar.Header{Name: "payments/Chart.yaml", Mode: 0600, Size: int64(len(metadata))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarball.Write(metadata); err != nil {
		t.Fatal(err)
	}
	if err := tarball.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
