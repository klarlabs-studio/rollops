package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

// stubAdmission stands in for cosign at the verifier boundary.
type stubAdmission struct {
	refuse      string
	refuseBuilt string
	calls       int
}

func (s *stubAdmission) Admit(context.Context, string, provenance.SourceRevision) (string, error) {
	s.calls++
	if s.refuse != "" {
		return "", errors.New(s.refuse)
	}
	return "built by https://github.com/klarlabs-studio/kiln@0.10.0 from 0123456", nil
}

func (s *stubAdmission) AdmitBuilt(context.Context, string, string) (string, string, error) {
	s.calls++
	if s.refuseBuilt != "" {
		return "", "", errors.New(s.refuseBuilt)
	}
	return "0123456789abcdef0123456789abcdef01234567", "built by https://github.com/klarlabs-studio/kiln@0.10.0 from 0123456", nil
}

type declaredWatch struct {
	w      *Watcher
	db     *sqlite.Store
	env    environment.Environment
	target *fakeTarget
	policy *security.Policy
	scope  security.Scope
	src    *git.Source
}

const declaredWho = "system:gitops:declared"

const minimalDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: staging
spec:
  selector:
    matchLabels: {app: api}
  template:
    metadata:
      labels: {app: api}
    spec:
      containers:
        - name: api
          image: registry.example.test/team/api:original`

func newDeclaredWatch(t *testing.T, admission deploy.Admission, opts ...WatcherOption) declaredWatch {
	t.Helper()
	return newDeclaredWatchOf(t, admission, minimalDeployment, opts...)
}

func newDeclaredWatchOf(t *testing.T, admission deploy.Admission, manifest string, opts ...WatcherOption) declaredWatch {
	t.Helper()
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "app"})
	mustWatch(t, err)
	const ref = "app/staging/api"
	binding := map[string]value.Ref{
		"ref": value.Literal(ref), "resource": value.Literal("deployment/api"), "namespace": value.Literal("staging"),
	}
	// An empty manifest means a binding without one.
	if manifest != "" {
		binding["manifest"] = value.Literal(manifest)
	}
	env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
		ProjectID: p.ID, Name: "staging", Kind: environment.KindStaging,
		Targets: []environment.TargetBinding{{Name: "api", Driver: "kubernetes", Config: binding}},
	})
	mustWatch(t, err)

	declaration := fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","strategy":"rolling",`+
		`"imagePolicy":{"mode":"patch","writeback":"push"},`+
		`"release":{"version":"1.1.0","source":{"provider":"git","repository":"https://example.test/team/api",`+
		`"revision":"0123456789abcdef0123456789abcdef01234567"},"artifacts":[{"role":"app","kind":"oci-image",`+
		`"locator":"registry.example.test/team/api@%s"}]}}`, digest.Of([]byte("declared image")))
	src := newGitRepo(t, declaration)

	fake := &fakeTarget{}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	eng := engine.New(db, reg)
	policy := security.NewPolicy()
	scope := security.Scope{Env: "staging", TargetRef: ref}
	policy.DefineRole(security.Role{Name: "reconcile", Grants: []security.Grant{
		{Perm: security.PermStatus, Scope: scope}, {Perm: security.PermPlan, Scope: scope},
		{Perm: security.PermApply, Scope: scope}, {Perm: security.PermPromote, Scope: scope},
	}})
	policy.Bind(declaredWho, "reconcile")
	spec := RepoSpec{Name: "declared", URL: "https://example.test/team/api", Ref: config.RepoRef{Path: "apps/web.yaml"},
		CatalogEnvironment: env.ID, CatalogMode: config.CatalogReconcile}
	opts = append([]WatcherOption{WithDeclarationAdmission(admission), WithCatalogDrift(deploy.New(eng, db), policy)}, opts...)
	w, err := NewWatcher(ctx, nil, t.TempDir(), nil, opts...)
	mustWatch(t, err)
	w.repos = append(w.repos, &watched{spec: spec, src: src})
	return declaredWatch{w: w, db: db, env: env, target: fake, policy: policy, scope: scope, src: src}
}

func (d declaredWatch) tick(t *testing.T) RepoOutcome {
	t.Helper()
	out := d.w.Tick(t.Context())
	if len(out) != 1 {
		t.Fatalf("outcomes = %+v", out)
	}
	return out[0]
}

func (d declaredWatch) allowDeclare() {
	d.policy.DefineRole(security.Role{Name: "declare", Grants: []security.Grant{{Perm: security.PermDeclareCatalog, Scope: d.scope}}})
	d.policy.Bind(declaredWho, "reconcile", "declare")
}

func (d declaredWatch) releases(t *testing.T) int {
	t.Helper()
	rels, err := d.db.Releases().List(t.Context(), d.env.ProjectID)
	mustWatch(t, err)
	return len(rels)
}

func TestCatalogWatchDeploysAReleaseDeclaredInGit(t *testing.T) {
	admission := &stubAdmission{}
	d := newDeclaredWatch(t, admission)

	if out := d.tick(t); out.Err == nil || d.releases(t) != 0 || admission.calls != 0 || len(d.target.applied) != 0 {
		t.Fatalf("watch without catalog.declare registered or deployed: %+v, releases %d", out, d.releases(t))
	}

	d.allowDeclare()
	if out := d.tick(t); out.Err != nil || !out.Outcome.Reconciled || len(d.target.applied) != 1 {
		t.Fatalf("declared release was not registered and deployed: %+v, applies %d", out, len(d.target.applied))
	}
	if out := d.tick(t); out.Err != nil || len(d.target.applied) != 1 {
		t.Fatalf("converged declaration changed the target again: %+v", out)
	}
	if d.releases(t) != 1 || admission.calls != 1 {
		t.Fatalf("releases = %d, admissions = %d; want one of each", d.releases(t), admission.calls)
	}
	rels, err := d.db.Releases().List(t.Context(), d.env.ProjectID)
	mustWatch(t, err)
	if got := rels[0].Annotations[deploy.AnnotationDeclaredIn]; got != "https://example.test/team/api#apps/web.yaml" {
		t.Fatalf("declared-in = %q", got)
	}
	if rels[0].CreatedBy.ID != "gitops:declared" {
		t.Fatalf("release created by %+v, want the watch principal", rels[0].CreatedBy)
	}
}

func TestCatalogWatchRefusesAnUnverifiedDeclaration(t *testing.T) {
	for _, tt := range []struct {
		name      string
		admission deploy.Admission
		want      string
	}{
		{"verification fails", &stubAdmission{refuse: "signature does not verify"}, "signature does not verify"},
		{"admission not configured", nil, "admission is not configured"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newDeclaredWatch(t, tt.admission)
			d.allowDeclare()
			out := d.tick(t)
			if out.Err == nil || !errors.Is(out.Err, deploy.ErrDeclarationRefused) || !strings.Contains(out.Err.Error(), tt.want) {
				t.Fatalf("outcome error = %v, want a refusal mentioning %q", out.Err, tt.want)
			}
			if d.releases(t) != 0 || len(d.target.applied) != 0 {
				t.Fatalf("refused declaration reached the catalog or target: releases %d, applies %d", d.releases(t), len(d.target.applied))
			}
		})
	}
}

// Image automation must not wait for an admin: a newer image with trusted
// provenance becomes a declaration in Git, and only reconciling that change
// registers it.
func TestCatalogImageAutomationDeclaresAnAdmittedImage(t *testing.T) {
	next := digest.Of([]byte("next image"))
	for _, tt := range []struct {
		name    string
		refuse  string
		outcome ImageOutcome
	}{
		{name: "admitted", outcome: ImageOutcomeBumped},
		{name: "refused", refuse: "signature does not verify", outcome: ImageOutcomeRefused},
	} {
		t.Run(tt.name, func(t *testing.T) {
			admission := &stubAdmission{refuseBuilt: tt.refuse}
			scan := &catalogRegistry{tags: []string{"v1.1.0", "v1.1.1", "v1.2.0"}, digest: next.String()}
			d := newDeclaredWatch(t, admission, WithImageAutomation(&ImageAuto{Scanner: scan, Registries: []string{"registry.example.test"}}))
			d.allowDeclare()
			if out := d.tick(t); out.Err != nil || len(d.target.applied) != 1 {
				t.Fatalf("initial declaration was not deployed: %+v", out)
			}
			before, err := d.src.Head(t.Context())
			mustWatch(t, err)

			out := d.tick(t)
			if out.ImageAutomation != tt.outcome || scan.image != "registry.example.test/team/api:v1.1.1" {
				t.Fatalf("image automation = %+v (scanned %q), want %s", out, scan.image, tt.outcome)
			}
			if d.releases(t) != 1 || len(d.target.applied) != 1 {
				t.Fatalf("proposal registered or deployed before Git changed: releases %d, applies %d", d.releases(t), len(d.target.applied))
			}
			desired, err := loadDesiredRelease(d.src.Dir(), "apps/web.yaml")
			mustWatch(t, err)
			if tt.refuse != "" {
				after, err := d.src.Head(t.Context())
				mustWatch(t, err)
				if after != before || desired.Release.Version != "1.1.0" {
					t.Fatalf("refused image changed Git: %+v", desired.Release)
				}
				return
			}
			want := "registry.example.test/team/api@" + next.String()
			if desired.ReleaseID != "" || desired.Release == nil || desired.Release.Version != "1.1.1" ||
				desired.Release.Artifacts[0].Locator != want || desired.Release.Source.Revision != "0123456789abcdef0123456789abcdef01234567" ||
				desired.ImagePolicy == nil {
				t.Fatalf("written declaration = %+v / %+v", desired, desired.Release)
			}
			if out := d.tick(t); out.Err != nil || len(d.target.applied) != 2 || d.releases(t) != 2 {
				t.Fatalf("merged declaration was not registered and deployed: %+v, applies %d, releases %d",
					out, len(d.target.applied), d.releases(t))
			}
		})
	}
}

// Bindings adopted at the v1 cutover carry the workload's real Deployment:
// environment, probes, security contexts, pull secrets and volumes. A release
// declared against one must plan, and the target must receive that manifest
// unchanged with the release digest as its image.
func TestCatalogWatchDeploysADeclaredReleaseOverAnAdoptedDeployment(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "target", "kubernetes", "testdata", "inline-deployment.yaml"))
	mustWatch(t, err)
	manifest := strings.ReplaceAll(string(raw), "namespace: shop", "namespace: staging")
	d := newDeclaredWatchOf(t, &stubAdmission{}, manifest)
	d.allowDeclare()

	if out := d.tick(t); out.Err != nil || len(d.target.applied) != 1 {
		t.Fatalf("declared release over an adopted Deployment did not deploy: %+v, applies %d", out, len(d.target.applied))
	}
	var spec struct{ Manifest, Image, Namespace, Resource string }
	mustWatch(t, json.Unmarshal(d.target.applied[0].Spec, &spec))
	want := "registry.example.test/team/api@" + digest.Of([]byte("declared image")).String()
	if spec.Manifest != manifest || spec.Image != want || spec.Namespace != "staging" || spec.Resource != "deployment/api" {
		t.Fatalf("planned target spec = %+v, want the reviewed manifest with image %s", spec, want)
	}
}

// A Kubernetes binding with only a ref, namespace and resource, as a manifest
// bundle uses, has no reviewed Deployment for an OCI image release to land in,
// so the release cannot plan. v1.1.2 reported that as "expected one Deployment
// as valid YAML", hiding that the manifest was missing altogether.
func TestCatalogWatchNamesTheMissingInlineManifestOfACutoverBinding(t *testing.T) {
	d := newDeclaredWatchOf(t, &stubAdmission{}, "")
	d.allowDeclare()

	out := d.tick(t)
	if out.Err == nil || len(d.target.applied) != 0 {
		t.Fatalf("declared image release over a binding without a manifest: %+v, applies %d", out, len(d.target.applied))
	}
	if !errors.Is(out.Err, deploy.ErrUnsupportedPlan) || !strings.Contains(out.Err.Error(), `the binding has no inline "manifest"`) {
		t.Fatalf("err = %v, want an unsupported plan naming the missing inline manifest", out.Err)
	}
}
