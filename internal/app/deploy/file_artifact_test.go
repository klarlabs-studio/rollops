package deploy

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

func TestLoadFileFromProjectStagingDirectory(t *testing.T) {
	root := t.TempDir()
	project, err := identity.NewProjectID(identity.NewGenerator())
	if err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(root, string(project))
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	content := []byte{0, 0xff, 0x10}
	for _, dir := range []string{root, staging} {
		if err := os.WriteFile(filepath.Join(dir, "payload"), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../payload", filepath.Join(staging, "escape")); err != nil {
		t.Fatal(err)
	}
	svc := DeploymentService{artifactRoot: root}
	for _, tc := range []struct {
		name, locator string
		size          int64
		wantError     bool
	}{
		{name: "verified", locator: "file:payload", size: int64(len(content))},
		{name: "unspecified size", locator: "file:payload"},
		{name: "incorrect size", locator: "file:payload", size: 1, wantError: true},
		{name: "too large", locator: "file:payload", size: MaxStagedArtifactSize + 1, wantError: true},
		{name: "outside project", locator: "file:../payload", wantError: true},
		{name: "symlink escape", locator: "file:escape", wantError: true},
		{name: "absolute", locator: "file:" + filepath.Join(staging, "payload"), wantError: true},
		{name: "remote", locator: "https://example.com/payload", wantError: true},
		{name: "missing", locator: "file:missing", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := svc.loadStagedArtifact(t.Context(), artifact.Artifact{
				ProjectID: project, Kind: artifact.KindFile, Digest: digest.Of(content), Locator: tc.locator, Size: tc.size,
			})
			if tc.wantError {
				if file != nil || !errors.Is(err, ErrArtifactContent) {
					t.Fatalf("loadStagedArtifact returned %v, %v, want artifact error", file, err)
				}
				return
			}
			if err != nil || file == nil || !bytes.Equal(file.Content, content) {
				t.Fatalf("loadStagedArtifact returned %v, %v, want verified content", file, err)
			}
		})
	}
}
