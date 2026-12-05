package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/domain/digest"
)

func TestMigrationPreviewsPinnedPluginPayload(t *testing.T) {
	root := t.TempDir()
	installed := filepath.Join(root, "approved-plugins")
	t.Setenv("ROLLOPS_PLUGIN_DIR", installed)
	config := filepath.Join(root, "rollops.yaml")
	payload := []byte("reviewed plugin payload")
	if err := os.WriteFile(filepath.Join(root, "payload.bin"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	pin := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, binary, pin, extra, file, loss string
	}{
		{name: "pinned installed name", binary: filepath.Join(installed, "deploy"), pin: pin, file: "payload.bin"},
		{name: "missing payload", binary: filepath.Join(installed, "deploy"), pin: pin, loss: "artifact.file"},
		{name: "outside installation", binary: filepath.Join(root, "outside"), pin: pin, file: "payload.bin", loss: "spec.target.spec.binary"},
		{name: "directory traversal", binary: installed + "/../approved-plugins/deploy", pin: pin, file: "payload.bin", loss: "spec.target.spec.binary"},
		{name: "invalid hash", binary: filepath.Join(installed, "deploy"), pin: "invalid", file: "payload.bin", loss: "spec.target.spec"},
		{name: "embedded options", binary: filepath.Join(installed, "deploy"), pin: pin, extra: "      region: private-option-marker\n", file: "payload.bin", loss: "spec.target.spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: {name: payments}
spec:
  target:
    kind: plugin
    ref: payments/prod/site
    env: prod
    criticality: medium
    spec:
      binary: %q
      sha256: %q
%s  strategy: {type: rolling}
`, tc.binary, tc.pin, tc.extra)
			if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			app := &cli.App{Out: &out}
			args := []string{"migrate", "config", config, "--version", "1.0", "--source-repository",
				"https://github.com/example/payments", "--source-revision", strings.Repeat("b", 40)}
			if tc.file != "" {
				args = append(args, "--file-artifact", tc.file)
			}
			if err := app.Run(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), root) || strings.Contains(out.String(), string(payload)) ||
				strings.Contains(out.String(), "private-option-marker") {
				t.Fatal("migration exposed a private path, payload, or embedded option")
			}
			var document struct {
				Items []struct {
					Artifact     json.RawMessage
					Environments []json.RawMessage
					Plan         json.RawMessage
					Losses       []struct{ Field string }
				}
			}
			if err := json.Unmarshal(out.Bytes(), &document); err != nil || len(document.Items) != 1 {
				t.Fatalf("invalid migration preview: %s (%v)", out.String(), err)
			}
			item := document.Items[0]
			env := new(pb.CreateEnvironmentRequest)
			if err := protojson.Unmarshal(item.Environments[0], env); err != nil {
				t.Fatal(err)
			}
			if tc.loss != "" {
				if len(item.Losses) != 1 || item.Losses[0].Field != tc.loss ||
					len(item.Artifact) > 0 || len(item.Plan) > 0 || len(env.GetTargets()) > 0 {
					t.Fatalf("expected blocking migration loss: %s", &out)
				}
				return
			}
			reg := new(pb.RegisterArtifactRequest)
			if err := protojson.Unmarshal(item.Artifact, reg); err != nil {
				t.Fatal(err)
			}
			if len(item.Losses) != 0 || len(item.Plan) == 0 || len(env.GetTargets()) != 1 ||
				reg.GetKind() != pb.ArtifactKind_ARTIFACT_KIND_FILE || reg.GetDigest() != digest.Of(payload).String() {
				t.Fatalf("expected deployable migration preview: %s", &out)
			}
			target := env.GetTargets()[0]
			if target.GetDriver() != "plugin" || target.GetConfig()["binary"].GetLiteral() != "deploy" ||
				target.GetConfig()["sha256"].GetLiteral() != pin {
				t.Fatalf("expected typed installation name and pin, got %v", target)
			}
		})
	}
}
