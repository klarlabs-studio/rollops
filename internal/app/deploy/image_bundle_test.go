package deploy

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
)

// A declaration that asks for image automation on a release that does not
// deploy an OCI image can never advance. The refusal must say which release,
// what it deploys, and what to change, and must not reach the registry.
func TestImageAutomationRefusesABundleReleaseAndSaysWhatToChange(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "author", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
		ProjectID: p.ID, Name: "prod", Kind: environment.KindProduction,
		Targets: []environment.TargetBinding{{Name: "app", Driver: "kubernetes", Config: map[string]value.Ref{
			"ref": value.Literal("shop/prod/app"), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/app"),
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: app}\n")
	a, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
		ProjectID: p.ID, Kind: artifact.KindManifestBundle, Digest: digest.Of(manifest), Locator: "file:bundle.yaml", Size: int64(len(manifest)),
	})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := cat.CreateRelease(ctx, by, release.Release{
		ProjectID: p.ID, Version: "1.0.0",
		Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/shop", Revision: strings.Repeat("a", 40)},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(engine.New(db, target.Builtin()), db)
	desired := config.DesiredRelease{ReleaseID: rel.ID, ImagePolicy: &config.DesiredReleaseImagePolicy{Mode: "patch"}}
	allow := func(config.Target) error { return nil }
	resolve := func(string, string, digest.Digest) (ImageCandidate, error) {
		t.Fatal("image automation reached the registry for a bundle release")
		return ImageCandidate{}, nil
	}

	_, _, err = svc.ResolveDesiredImageRelease(ctx, env.ID, desired, allow, resolve)
	if !errors.Is(err, ErrImageReleaseRequired) {
		t.Fatalf("error = %v, want ErrImageReleaseRequired", err)
	}
	for _, want := range []string{string(rel.ID), string(artifact.KindManifestBundle), "declare", "imagePolicy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}
