package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/domain/digest"
)

func TestMigrationPreviewRegistersReviewedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollops.yaml")
	payload := []byte("reviewed release bytes")
	if err := os.WriteFile(filepath.Join(dir, "site.bin"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "outside.bin")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, auth, file, loss string
	}{
		{name: "ready", auth: "secret:ftp-password", file: "./site.bin"},
		{name: "missing payload option", auth: "secret:ftp-password", loss: "artifact.file"},
		{name: "outside payload", auth: "secret:ftp-password", file: "outside.bin", loss: "artifact.file"},
		{name: "inline credential", auth: "credential-marker", file: "site.bin", loss: "spec.target.spec.password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := `apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata: {name: payments}
spec:
  target:
    kind: ftp
    ref: payments/prod/site
    env: prod
    criticality: medium
    spec:
      host: ftp.example
      password: ` + tc.auth + `
      deployPath: public/site.bin
  strategy: {type: rolling}
`
			cfg += "  dependsOn: [payments/prod/assets]\n"
			if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			app := &cli.App{Out: &out}
			args := []string{"migrate", "config", path, "--version", "1.0", "--source-repository",
				"https://github.com/example/payments", "--source-revision", strings.Repeat("b", 40)}
			if tc.file != "" {
				args = append(args, "--file-artifact", tc.file)
			}
			if err := app.Run(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), string(payload)) || strings.Contains(out.String(), "credential-marker") {
				t.Fatal("migration exposed payload or credential bytes")
			}
			var document struct {
				Items []struct {
					Artifact     json.RawMessage
					Environments []json.RawMessage
					Plan         json.RawMessage
					GitOps       struct{ DesiredRelease struct{ DependsOn []string } }
					Losses       []struct{ Field string }
				}
			}
			if err := json.Unmarshal(out.Bytes(), &document); err != nil {
				t.Fatal(err)
			}
			if len(document.Items) != 1 {
				t.Fatalf("unexpected preview: %s", &out)
			}
			item := document.Items[0]
			env := new(pb.CreateEnvironmentRequest)
			if err := protojson.Unmarshal(item.Environments[0], env); err != nil {
				t.Fatal(err)
			}
			if tc.loss != "" {
				if len(item.Artifact) > 0 || len(item.Plan) > 0 || len(env.GetTargets()) > 0 ||
					len(item.Losses) != 1 || item.Losses[0].Field != tc.loss {
					t.Fatalf("expected blocking migration loss: %s", &out)
				}
				return
			}
			reg := new(pb.RegisterArtifactRequest)
			if err := protojson.Unmarshal(item.Artifact, reg); err != nil {
				t.Fatal(err)
			}
			plan := new(pb.CreatePlanRequest)
			if err := protojson.Unmarshal(item.Plan, plan); err != nil {
				t.Fatal(err)
			}
			if len(item.Losses) != 0 || strings.Join(item.GitOps.DesiredRelease.DependsOn, ",") != "payments/prod/assets" || reg.GetKind() != pb.ArtifactKind_ARTIFACT_KIND_FILE ||
				reg.GetLocator() != "file:site.bin" || reg.GetSize() != int64(len(payload)) ||
				reg.GetDigest() != digest.Of(payload).String() || plan.GetStrategy() != pb.Strategy_STRATEGY_ROLLING ||
				len(env.GetTargets()) != 1 || env.GetTargets()[0].GetDriver() != "ftp" ||
				env.GetTargets()[0].GetConfig()["password"].GetSecret() != "ftp-password" ||
				env.GetTargets()[0].GetConfig()["deployPath"].GetLiteral() != "public/site.bin" {
				t.Fatalf("unexpected migration preview: %s", &out)
			}
		})
	}
}
