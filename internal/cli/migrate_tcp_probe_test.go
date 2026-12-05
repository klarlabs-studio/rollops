package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/cli"
)

func TestMigrationPreviewsNamedTCPProbe(t *testing.T) {
	input, err := os.ReadFile("../../examples/kubernetes-rollout.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const address = "checkout-private.example.com:8443"
	cfg := strings.ReplaceAll(string(input), "      context: minikube\n", "")
	cfg = strings.Replace(cfg, "    criticality: medium", "    criticality: medium\n    env: prod", 1)
	cfg = strings.Replace(cfg, "registry.k8s.io/pause:3.9", "registry.k8s.io/pause@sha256:"+strings.Repeat("a", 64), 1)
	cfg += "\n  rollback:\n    healthCheck:\n      tcp: " + address + "\n      timeout: 2s\n"
	path := filepath.Join(t.TempDir(), "rollops.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROLLOPS_TCP_PROBES", `{"checkout-port":"`+address+`"}`)
	var out bytes.Buffer
	app := &cli.App{Out: &out}
	args := []string{"migrate", "config", path, "--version", "1.0", "--source-repository",
		"https://github.com/example/pause", "--source-revision", strings.Repeat("b", 40)}
	if err := app.Run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	preview := out.String()
	if !strings.Contains(preview, `"tcpProbe"`) || !strings.Contains(preview, `"checkout-port"`) ||
		!strings.Contains(preview, `"2s"`) || !strings.Contains(preview, `"plan"`) || strings.Contains(preview, address) ||
		strings.Contains(preview, `"spec.rollback.healthCheck"`) {
		t.Fatalf("expected deployable TCP probe migration without a private address: %s", preview)
	}
}
