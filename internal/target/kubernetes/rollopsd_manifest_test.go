package kubernetes

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

// The in-repo rollopsd manifest is applied by hand with cluster credentials
// (ADR-0010 bootstrap), and the rollops self-watch only detects. A hand apply
// removes every key that the last apply set and this file does not carry. So
// the file must already carry the ownership metadata that RollOps stamps for the
// self-watch's target. Otherwise the apply strips the target label and owner
// annotation. Nothing restores them in detect mode: drift checks report them
// missing, and reviewed retirement refuses the workload. Stamping the file
// as RollOps does must therefore leave its metadata unchanged.
func TestRollopsdManifestCarriesItsOwnershipMetadata(t *testing.T) {
	const (
		ref       = "rollops/prod/rollopsd"
		namespace = "rollops-system"
		workload  = "deployment/rollopsd"
	)
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "kubernetes", "rollopsd-deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := markManifest(raw, labelValue(ref), releaseOwner(ref, namespace, workload))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := metadataOf(t, raw), metadataOf(t, stamped); !reflect.DeepEqual(got, want) {
		t.Fatalf("rollopsd-deployment.yaml metadata = %v\nRollOps stamps          %v\na hand apply would strip what is missing", got, want)
	}
}

func metadataOf(t *testing.T, manifest []byte) map[string]any {
	t.Helper()
	var doc struct {
		Metadata map[string]any `yaml:"metadata"`
	}
	if err := yaml.Unmarshal(manifest, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Metadata
}
