package config

import (
	"strings"
	"testing"
)

const (
	testRevision = "b34b57205ffdc577f1bf8e47ff99bbf77764d28c"
	testDigest   = "sha256:0c96be47dfb2eab00591ffaa079c469ab09803f73e357aec9a42802909e232b5"
)

func validDeclaredRelease() DeclaredRelease {
	return DeclaredRelease{
		Version: "0.31.0",
		Source: DeclaredSource{
			Provider:   "git",
			Repository: "https://github.com/Nox-HQ/nox-intelligence",
			Revision:   testRevision,
		},
		Artifacts: []DeclaredArtifact{{
			Role: "app", Kind: "oci-image",
			Locator: "ghcr.io/klarlabs-studio/noxintel@" + testDigest,
		}},
	}
}

func TestDeclaredReleaseValidate(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*DeclaredRelease)
		want   string // substring of the error; empty means valid
	}{
		{name: "valid", mutate: func(*DeclaredRelease) {}},
		{name: "tagged and pinned locator", mutate: func(d *DeclaredRelease) {
			d.Artifacts[0].Locator = "ghcr.io/klarlabs-studio/noxintel:v0.31.0@" + testDigest
		}},
		{name: "no version", mutate: func(d *DeclaredRelease) { d.Version = "" }, want: "version"},
		{name: "whitespace in version", mutate: func(d *DeclaredRelease) { d.Version = "0.31 .0" }, want: "version"},
		{name: "non-git provider", mutate: func(d *DeclaredRelease) { d.Source.Provider = "github" }, want: "provider"},
		{name: "no repository", mutate: func(d *DeclaredRelease) { d.Source.Repository = "" }, want: "repository"},
		{name: "short revision", mutate: func(d *DeclaredRelease) { d.Source.Revision = "b34b572" }, want: "revision"},
		{name: "tag as revision", mutate: func(d *DeclaredRelease) { d.Source.Revision = "v0.31.0" }, want: "revision"},
		{name: "no artifacts", mutate: func(d *DeclaredRelease) { d.Artifacts = nil }, want: "artifact"},
		{name: "unpinned locator", mutate: func(d *DeclaredRelease) {
			d.Artifacts[0].Locator = "ghcr.io/klarlabs-studio/noxintel:v0.31.0"
		}, want: "pinned"},
		{name: "malformed digest", mutate: func(d *DeclaredRelease) {
			d.Artifacts[0].Locator = "ghcr.io/klarlabs-studio/noxintel@sha256:abc"
		}, want: "pinned"},
		{name: "scheme in locator", mutate: func(d *DeclaredRelease) {
			d.Artifacts[0].Locator = "oci://ghcr.io/klarlabs-studio/noxintel@" + testDigest
		}, want: "locator"},
		{name: "non-OCI kind", mutate: func(d *DeclaredRelease) { d.Artifacts[0].Kind = "binary" }, want: "oci-image"},
		{name: "no role", mutate: func(d *DeclaredRelease) { d.Artifacts[0].Role = "" }, want: "role"},
		{name: "duplicate role", mutate: func(d *DeclaredRelease) {
			d.Artifacts = append(d.Artifacts, d.Artifacts[0])
		}, want: "role"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := validDeclaredRelease()
			tt.mutate(&d)
			err := d.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want error mentioning %q", err, tt.want)
			}
		})
	}
}

func TestDeclaredArtifactDigest(t *testing.T) {
	d := validDeclaredRelease()
	got, err := d.Artifacts[0].Digest()
	if err != nil || got.String() != testDigest {
		t.Fatalf("Digest() = %v, %v; want %s", got, err, testDigest)
	}
}
