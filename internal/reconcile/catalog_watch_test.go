package reconcile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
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
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	pt "go.klarlabs.de/rollops/pkg/target"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestWatchObservesDeclaredCatalogRelease(t *testing.T) {
	ctx := t.Context()
	staging := t.TempDir()
	t.Setenv("ROLLOPS_ARTIFACT_ROOT", staging)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "app"})
	mustWatch(t, err)
	const target = "app/prod/files"
	env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
		ProjectID: p.ID, Name: "prod", Kind: environment.KindProduction,
		Targets: []environment.TargetBinding{{Name: "files", Driver: "ftp", Config: map[string]value.Ref{
			"ref": value.Literal(target), "host": value.Literal("files.example"), "password": value.Secret("ftp-password"),
		}}},
	})
	mustWatch(t, err)
	payload := []byte("reviewed release")
	d := digest.Of(payload)
	mustWatch(t, os.Mkdir(filepath.Join(staging, string(p.ID)), 0700))
	mustWatch(t, os.WriteFile(filepath.Join(staging, string(p.ID), "payload"), payload, 0600))
	a, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
		ProjectID: p.ID, Kind: artifact.KindFile, Digest: d, Locator: "file:payload", Size: int64(len(payload)),
	})
	mustWatch(t, err)
	rel, err := cat.CreateRelease(ctx, by, release.Release{
		ProjectID: p.ID, Version: "1.0.0", Source: provenance.SourceRevision{Provider: "git", Repository: "https://example.test/source", Revision: "0123456789abcdef0123456789abcdef01234567"},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	mustWatch(t, err)
	reg := itarget.NewRegistry()
	fake := &fakeTarget{}
	binds := 0
	reg.Register("ftp", func(cfg config.Target) (*targetv1.Bound, error) {
		binds++
		return testtarget.Factory("ftp", func(config.Target) (testtarget.Double, error) { return fake, nil })(cfg)
	})
	eng := engine.New(db, reg)
	policy := security.NewPolicy()
	dir := makeRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q}`, rel.ID))
	spec := RepoSpec{Name: "catalog", URL: dir, CatalogEnvironment: env.ID}
	w, err := NewWatcher(ctx, New(eng, nil), t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
	mustWatch(t, err)
	tick := func() RepoOutcome {
		t.Helper()
		out := w.Tick(ctx)
		if len(out) != 1 {
			t.Fatalf("tick outcomes = %+v", out)
		}
		return out[0]
	}
	if o := tick(); o.Err == nil || binds != 0 {
		t.Fatalf("unauthorized watch reached target: %+v, bound %d times", o, binds)
	}
	policy.DefineRole(security.Role{Name: "observe", Grants: []security.Grant{{
		Perm: security.PermStatus, Scope: security.Scope{Env: "prod", TargetRef: target},
	}}})
	policy.Bind("system:gitops:catalog", "observe")

	fake.fp = pt.Fingerprint{Value: "driver-private-marker"}
	for range 2 {
		if o := tick(); o.Err != nil || !o.Outcome.Drift {
			t.Fatalf("drift outcome = %+v", o)
		}
	}
	fake.fp = pt.Fingerprint{Value: d.String()}
	fake.observeErr = errors.New("provider temporarily unavailable")
	if o := tick(); !errors.Is(o.Err, engine.ErrTargetUnavailable) {
		t.Fatalf("unavailable observation = %+v", o)
	}
	fake.observeErr = nil
	if o := tick(); o.Err != nil || o.Outcome.Drift {
		t.Fatalf("restored outcome = %+v", o)
	}
	fake.fp = pt.Fingerprint{Value: "driver-private-marker"}
	if o := tick(); o.Err != nil || !o.Outcome.Drift {
		t.Fatalf("reopened drift outcome = %+v", o)
	}
	events, err := db.Events().ForAggregate(ctx, event.AggregateEnvironment, string(env.ID), port.Page{})
	mustWatch(t, err)
	if len(events) != 4 || events[1].Type != event.DriftDetected || events[2].Type != event.DriftResolved || events[3].Type != event.DriftDetected {
		t.Fatalf("unexpected environment events: %+v", events)
	}
	for _, e := range events[1:] {
		if e.Principal.Type != identity.PrincipalSystem || e.Principal.ID != "gitops:catalog" ||
			!bytes.Contains(e.Payload, []byte(rel.ID)) || bytes.Contains(e.Payload, []byte("driver-private-marker")) {
			t.Fatalf("unexpected drift event: %+v, payload %s", e, e.Payload)
		}
	}
	rows, err := db.History(ctx, target)
	mustWatch(t, err)
	if len(fake.applied) != 0 || len(rows) != 0 {
		t.Fatalf("observation mutated deployment: %d applies, %d history rows", len(fake.applied), len(rows))
	}
}

func mustWatch(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadDesiredRelease(t *testing.T) {
	const id = "rel_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003"
	const document = `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":"` + id + `"}`
	for _, tt := range []struct {
		name, file string
		valid      bool
	}{
		{name: "release ID", file: document, valid: true},
		{name: "arbitrary target", file: document[:len(document)-1] + `,"target":"prod"}`},
		{name: "second document", file: document + document},
		{name: "mutable release", file: `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":"latest"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWatch(t, os.WriteFile(filepath.Join(dir, "rollops.json"), []byte(tt.file), 0600))
			got, err := loadDesiredRelease(dir, "rollops.json")
			if tt.valid && (err != nil || got != id) {
				t.Fatalf("release = %q, error = %v", got, err)
			}
			if !tt.valid && err == nil {
				t.Fatalf("invalid declaration selected %q", got)
			}
		})
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	mustWatch(t, os.WriteFile(outside, []byte(document), 0600))
	mustWatch(t, os.Symlink(outside, filepath.Join(dir, "rollops.json")))
	if id, err := loadDesiredRelease(dir, "rollops.json"); err == nil {
		t.Fatalf("checkout symlink selected %q from outside the repository", id)
	}
}
