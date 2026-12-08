package deploy_test

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"testing"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

const (
	declaredRevision = "b34b57205ffdc577f1bf8e47ff99bbf77764d28c"
	declaredRepo     = "https://github.com/Nox-HQ/nox-intelligence"
	declaredTarget   = "nox-intel/prod/noxintel"
)

var declaredDigest = digest.Of([]byte("noxintel v0.31.0"))

// fakeAdmission stands in for cosign at the verifier boundary.
type fakeAdmission struct {
	calls   []string
	refuse  string
	sources []provenance.SourceRevision
}

func (f *fakeAdmission) Admit(_ context.Context, locator string, source provenance.SourceRevision) (string, error) {
	f.calls = append(f.calls, locator)
	f.sources = append(f.sources, source)
	if f.refuse != "" {
		return "", errors.New(f.refuse)
	}
	return "built by https://github.com/klarlabs-studio/kiln@0.10.0 from b34b572", nil
}

func (f *fakeAdmission) AdmitBuilt(_ context.Context, locator, repository string) (string, string, error) {
	f.calls = append(f.calls, locator)
	f.sources = append(f.sources, provenance.SourceRevision{Repository: repository})
	if f.refuse != "" {
		return "", "", errors.New(f.refuse)
	}
	return declaredRevision, "built by https://github.com/klarlabs-studio/kiln@0.10.0 from b34b572", nil
}

type declaredFixture struct {
	db  *sqlite.Store
	cat catalog.Service
	svc deploy.DeploymentService
	env environment.Environment
	by  identity.Principal
}

func newDeclaredFixture(t *testing.T) declaredFixture {
	t.Helper()
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	admin := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, admin, project.Project{Name: "nox-intel"})
	if err != nil {
		t.Fatal(err)
	}
	env, err := cat.CreateEnvironment(ctx, admin, environment.Environment{
		ProjectID: p.ID, Name: "prod", Kind: environment.KindProduction,
		Targets: []environment.TargetBinding{{Name: "noxintel", Driver: "kubernetes", Config: map[string]value.Ref{
			"ref": value.Literal(declaredTarget), "resource": value.Literal("deployment/noxintel"),
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return declaredFixture{
		db: db, cat: cat, svc: deploy.New(nil, db), env: env,
		by: identity.Principal{ID: "gitops:noxintel", Type: identity.PrincipalSystem},
	}
}

func declaredDesired() config.DesiredRelease {
	return config.DesiredRelease{
		APIVersion: config.SchemaVersion, Kind: config.KindDesiredRelease,
		Release: &config.DeclaredRelease{
			Version: "0.31.0",
			Source:  config.DeclaredSource{Provider: "git", Repository: declaredRepo, Revision: declaredRevision},
			Artifacts: []config.DeclaredArtifact{{
				Role: "app", Kind: "oci-image", Locator: "ghcr.io/klarlabs-studio/noxintel@" + declaredDigest.String(),
			}},
		},
	}
}

// declaredOrigin's repository URL carries userinfo, as a clone URL with a
// token does, so the tests can show it never reaches the catalog.
var declaredOrigin = deploy.DeclarationOrigin{
	Repository: (&url.URL{
		Scheme: "https", User: url.UserPassword("x-access-token", "redaction-probe"),
		Host: "github.com", Path: "/Nox-HQ/nox-intelligence",
	}).String(),
	Path:   ".rollops/v1/noxintel.json",
	Commit: "1111111111111111111111111111111111111111",
}

func allowTarget(t *testing.T) func(config.Target) error {
	return func(target config.Target) error {
		if target.Ref != declaredTarget || target.Env != "prod" {
			t.Errorf("authorized target %+v, want %s in prod", target, declaredTarget)
		}
		return nil
	}
}

func countEvents(t *testing.T, db *sqlite.Store, kind event.Type) int {
	t.Helper()
	all, err := db.Events().Timeline(t.Context(), port.Page{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range all {
		if e.Type == kind {
			n++
		}
	}
	return n
}

func TestDeclareReleaseRegistersOnceFromGit(t *testing.T) {
	f := newDeclaredFixture(t)
	ctx := t.Context()
	admit := &fakeAdmission{}

	first, err := f.svc.DeclareRelease(ctx, f.env.ID, declaredDesired(), f.by, allowTarget(t), admit, declaredOrigin)
	if err != nil {
		t.Fatalf("DeclareRelease: %v", err)
	}
	second, err := f.svc.DeclareRelease(ctx, f.env.ID, declaredDesired(), f.by, allowTarget(t), admit, declaredOrigin)
	if err != nil {
		t.Fatalf("DeclareRelease again: %v", err)
	}
	if first != second {
		t.Fatalf("same content produced releases %s and %s", first, second)
	}
	if len(admit.calls) != 1 {
		t.Fatalf("admission ran %d times, want once for new content", len(admit.calls))
	}
	if got := admit.sources[0]; got.Revision != declaredRevision || got.Repository != declaredRepo || got.Provider != "git" {
		t.Fatalf("admission saw source %+v", got)
	}

	rel, err := f.db.Releases().Get(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Version != "0.31.0" || rel.Source.Revision != declaredRevision || rel.CreatedBy.ID != f.by.ID {
		t.Fatalf("release = %+v", rel)
	}
	want := map[string]string{
		deploy.AnnotationDeclaredIn: "https://github.com/Nox-HQ/nox-intelligence#.rollops/v1/noxintel.json",
		deploy.AnnotationDeclaredAt: declaredOrigin.Commit,
		deploy.AnnotationAdmittedBy: "built by https://github.com/klarlabs-studio/kiln@0.10.0 from b34b572",
	}
	for k, v := range want {
		if rel.Annotations[k] != v {
			t.Errorf("annotation %s = %q, want %q", k, rel.Annotations[k], v)
		}
	}
	appID, _ := rel.ArtifactFor("app")
	a, err := f.db.Artifacts().Get(ctx, appID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != artifact.KindOCIImage || a.Digest != declaredDigest || a.Locator != "oci://ghcr.io/klarlabs-studio/noxintel@"+declaredDigest.String() {
		t.Fatalf("artifact = %+v", a)
	}
	if n := countEvents(t, f.db, event.ReleaseCreated); n != 1 {
		t.Fatalf("release.created events = %d, want 1", n)
	}
	if n := countEvents(t, f.db, event.ArtifactRegistered); n != 1 {
		t.Fatalf("artifact.registered events = %d, want 1", n)
	}
}

func TestDeclareReleaseRefusesWithoutRegistering(t *testing.T) {
	for _, tt := range []struct {
		name      string
		admission func() deploy.Admission
		authorize func(config.Target) error
		desired   func(config.DesiredRelease) config.DesiredRelease
		want      error
	}{
		{
			name: "admission refuses",
			admission: func() deploy.Admission {
				return &fakeAdmission{refuse: "built by evil, which is not an allowed builder"}
			},
			want: deploy.ErrDeclarationRefused,
		},
		{
			name:      "admission not configured",
			admission: func() deploy.Admission { return nil },
			want:      deploy.ErrDeclarationRefused,
		},
		{
			name:      "policy refuses",
			admission: func() deploy.Admission { return &fakeAdmission{} },
			authorize: func(config.Target) error { return errors.New("forbidden") },
		},
		{
			name:      "no authorizer",
			admission: func() deploy.Admission { return &fakeAdmission{} },
			authorize: nil,
			want:      deploy.ErrPolicyRefused,
		},
		{
			name:      "declared ID names another release",
			admission: func() deploy.Admission { return &fakeAdmission{} },
			desired: func(d config.DesiredRelease) config.DesiredRelease {
				d.ReleaseID = "rel_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003"
				return d
			},
			want: deploy.ErrDeclarationMismatch,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDeclaredFixture(t)
			authorize := tt.authorize
			if authorize == nil && tt.want != deploy.ErrPolicyRefused {
				authorize = allowTarget(t)
			}
			desired := declaredDesired()
			if tt.desired != nil {
				desired = tt.desired(desired)
			}
			_, err := f.svc.DeclareRelease(t.Context(), f.env.ID, desired, f.by, authorize, tt.admission(), declaredOrigin)
			if err == nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("DeclareRelease error = %v, want %v", err, tt.want)
			}
			if tt.want != deploy.ErrDeclarationMismatch {
				rels, _ := f.db.Releases().List(t.Context(), f.env.ProjectID)
				arts, _ := f.db.Artifacts().List(t.Context(), f.env.ProjectID)
				if len(rels) != 0 || len(arts) != 0 {
					t.Fatalf("refused declaration registered %d releases and %d artifacts", len(rels), len(arts))
				}
			}
		})
	}
}

func TestDeclareReleaseReusesMatchingCatalogRelease(t *testing.T) {
	f := newDeclaredFixture(t)
	ctx := t.Context()
	admin := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	a, err := f.cat.RegisterArtifact(ctx, admin, artifact.Artifact{
		ProjectID: f.env.ProjectID, Kind: artifact.KindOCIImage, Digest: declaredDigest,
		Locator: "oci://ghcr.io/klarlabs-studio/noxintel@" + declaredDigest.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	existing, err := f.cat.CreateRelease(ctx, admin, release.Release{
		ProjectID: f.env.ProjectID, Version: "0.31.0",
		Source:    provenance.SourceRevision{Provider: "git", Repository: declaredRepo, Revision: declaredRevision},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	admit := &fakeAdmission{}
	desired := declaredDesired()
	desired.ReleaseID = existing.ID
	got, err := f.svc.DeclareRelease(ctx, f.env.ID, desired, f.by, allowTarget(t), admit, declaredOrigin)
	if err != nil || got != existing.ID {
		t.Fatalf("DeclareRelease = %s, %v; want existing %s", got, err, existing.ID)
	}
	if len(admit.calls) != 0 {
		t.Fatalf("admission ran for content the catalog already holds")
	}
}

func TestDeclareReleaseKeepsReleaseIDOnlyDeclarations(t *testing.T) {
	f := newDeclaredFixture(t)
	desired := config.DesiredRelease{ReleaseID: "rel_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003"}
	admit := &fakeAdmission{}
	got, err := f.svc.DeclareRelease(t.Context(), f.env.ID, desired, f.by, nil, admit, declaredOrigin)
	if err != nil || got != desired.ReleaseID || len(admit.calls) != 0 {
		t.Fatalf("DeclareRelease = %s, %v (admission calls %d)", got, err, len(admit.calls))
	}
}
