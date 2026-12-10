package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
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
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

func TestCatalogImageAutomationWaitsForRegisteredRelease(t *testing.T) {
	for _, tt := range []struct{ mode, merge string }{
		{config.WritebackPush, ""},
		{config.WritebackPullRequest, ""},
		{config.WritebackPullRequest, config.MergeManual},
	} {
		t.Run(tt.mode+"/"+tt.merge, func(t *testing.T) { testCatalogImageWriteback(t, tt.mode, tt.merge) })
	}
}

func testCatalogImageWriteback(t *testing.T, mode, merge string) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "catalog.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cat := catalog.New(db)
	by := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, by, project.Project{Name: "app"})
	mustWatch(t, err)
	const ref = "app/staging/api"
	const repo = "registry.example.test/team/api"
	const manifest = `apiVersion: apps/v1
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
	env, err := cat.CreateEnvironment(ctx, by, environment.Environment{
		ProjectID: p.ID, Name: "staging", Kind: environment.KindStaging,
		Targets: []environment.TargetBinding{{Name: "api", Driver: "kubernetes", Config: map[string]value.Ref{
			"ref": value.Literal(ref), "manifest": value.Literal(manifest),
			"resource": value.Literal("deployment/api"), "namespace": value.Literal("staging"),
		}}},
	})
	mustWatch(t, err)
	register := func(repository, version string, d digest.Digest) release.Release {
		t.Helper()
		a, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
			ProjectID: p.ID, Kind: artifact.KindOCIImage, Digest: d, Locator: "oci://" + repository + "@" + d.String(),
		})
		mustWatch(t, err)
		r, err := cat.CreateRelease(ctx, by, release.Release{
			ProjectID: p.ID, Version: version,
			Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/source", Revision: "0123456789abcdef0123456789abcdef01234567"},
			Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
		})
		mustWatch(t, err)
		return r
	}
	current := register(repo+":v1.0.0", "1.0.0", digest.Of([]byte("current image")))
	unrelated := digest.Of([]byte("unrelated image"))
	register("registry.example.test/other/api", "v1.0.1", unrelated)
	next := digest.Of([]byte("next image"))
	scan := &catalogRegistry{tags: []string{"v1.0.1", "v1.1.0"}, digest: unrelated.String()}
	const path = "apps/web.yaml"
	mergeField := ""
	if merge != "" {
		mergeField = fmt.Sprintf(`,"merge":%q`, merge)
	}
	src := newGitRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q,"strategy":"rolling","imagePolicy":{"mode":"patch","writeback":%q%s}}`, current.ID, mode, mergeField))
	var graphql []string
	proposals := make(chan map[string]string, 2)
	if mode == config.WritebackPullRequest {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app/pulls":
				var proposal map[string]string
				if err := json.NewDecoder(r.Body).Decode(&proposal); err != nil {
					t.Error(err)
				}
				select {
				case proposals <- proposal:
				default:
					t.Error("unexpected excess proposal creation attempts")
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"node_id":"n","html_url":"https://github.com/acme/app/pull/1"}`))
			case "/graphql":
				b, _ := io.ReadAll(r.Body)
				graphql = append(graphql, string(b))
				_, _ = w.Write([]byte(`{"data":{}}`))
			default:
				t.Errorf("unexpected request path %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		src.WithURL("https://github.com/acme/app").WithAPIBase(srv.URL)
	}
	originalHead, err := src.Head(ctx)
	mustWatch(t, err)

	fake := &fakeTarget{}
	reg := itarget.NewRegistry()
	reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	eng := engine.New(db, reg)
	policy := security.NewPolicy()
	scope := security.Scope{Env: "staging", TargetRef: ref}
	policy.DefineRole(security.Role{Name: "observe", Grants: []security.Grant{{Perm: security.PermStatus, Scope: scope}}})
	const who = "system:gitops:catalog-images"
	policy.Bind(who, "observe")
	spec := RepoSpec{Name: "catalog-images", Ref: config.RepoRef{Path: path}, CatalogEnvironment: env.ID, CatalogMode: config.CatalogReconcile}
	w, err := NewWatcher(ctx, nil, t.TempDir(), nil, WithCatalogDrift(deploy.New(eng, db), policy),
		WithImageAutomation(&ImageAuto{Scanner: scan, Registries: []string{"registry.example.test"}}))
	mustWatch(t, err)
	w.repos = append(w.repos, &watched{spec: spec, src: src})
	tick := func() RepoOutcome {
		t.Helper()
		out := w.Tick(ctx)
		if len(out) != 1 {
			t.Fatalf("outcomes = %+v", out)
		}
		return out[0]
	}
	if out := tick(); scan.lists != 0 || len(fake.applied) != 0 {
		t.Fatalf("status-only watch reached registry or target writes: %+v, scan %+v", out, scan)
	}
	policy.DefineRole(security.Role{Name: "reconcile", Grants: []security.Grant{
		{Perm: security.PermPlan, Scope: scope}, {Perm: security.PermApply, Scope: scope}, {Perm: security.PermPromote, Scope: scope},
	}})
	policy.Bind(who, "observe", "reconcile")
	if out := tick(); out.Err != nil || len(fake.applied) != 1 || scan.lists != 0 {
		t.Fatalf("initial reconcile did not complete before scanning: %+v, scan %+v", out, scan)
	}
	if out := tick(); out.Err != nil || out.ImageAutomation != ImageOutcomeAwaitingRelease || scan.image != repo+":v1.0.1" {
		t.Fatalf("wrong repository match = %+v, scan %+v", out, scan)
	}
	head, err := src.Head(ctx)
	mustWatch(t, err)
	if head != originalHead {
		t.Fatal("image from another repository changed Git")
	}
	// Use a higher patch tag for the matching release and leave a newer minor tag available.
	scan.tags = append(scan.tags, "v1.0.2")
	scan.digest = next.String()
	rel := register(repo, "1.0.2", next)
	writes := len(fake.applied)
	expected := ImageOutcomeBumped
	if mode == config.WritebackPullRequest {
		expected = ImageOutcomeProposed
	}
	if out := tick(); out.Err != nil || out.ImageAutomation != expected || len(fake.applied) != writes {
		t.Fatalf("writeback deployed before a fresh Git poll: %+v, writes %d -> %d", out, writes, len(fake.applied))
	}
	if mode == config.WritebackPullRequest {
		var head string
		select {
		case proposal := <-proposals:
			head = proposal["head"]
			if !strings.HasPrefix(head, "rollops/release/") || proposal["base"] != "main" || !strings.Contains(proposal["body"], string(rel.ID)) {
				t.Fatalf("unexpected release proposal: %+v", proposal)
			}
		default:
			t.Fatal("proposal was not opened")
		}
		proposalHead := gitOut(t, src.Dir(), "ls-remote", "origin", head)
		if out := tick(); out.Err != nil || out.ImageAutomation != ImageOutcomePending || len(fake.applied) != writes {
			t.Fatalf("pending proposal deployed before merge: %+v, writes %d -> %d", out, writes, len(fake.applied))
		}
		if proposalHead == "" || proposalHead != gitOut(t, src.Dir(), "ls-remote", "origin", head) {
			t.Fatal("pending proposal was pushed again")
		}
		// #369: auto (the default) arms GitHub auto-merge on every poll; manual
		// never does, across the proposing poll and the pending ones.
		if out := tick(); out.Err != nil || out.ImageAutomation != ImageOutcomePending {
			t.Fatalf("second pending poll: %+v", out)
		}
		enables := 0
		for _, q := range graphql {
			if strings.Contains(q, "enablePullRequestAutoMerge") {
				enables++
			}
		}
		if want := 3; merge != config.MergeManual && enables != want {
			t.Fatalf("auto merge armed the proposal %d times over %d polls, want %d", enables, want, want)
		}
		if merge == config.MergeManual && enables != 0 {
			t.Fatalf("manual merge armed the proposal %d times", enables)
		}
		before, err := loadDesiredRelease(src.Dir(), path)
		mustWatch(t, err)
		if before.ReleaseID != current.ID {
			t.Fatalf("proposal changed tracked checkout: %v", before.ReleaseID)
		}
		gitRun(t, src.Dir(), "merge", "--ff-only", "origin/"+head)
		mustWatch(t, src.Push(ctx))
	}
	desired, err := loadDesiredRelease(src.Dir(), path)
	mustWatch(t, err)
	if desired.ReleaseID != rel.ID || desired.Strategy != "rolling" {
		t.Fatalf("committed wrong desired release: %+v", desired)
	}
	if out := tick(); out.Err != nil || len(fake.applied) != writes+1 {
		t.Fatalf("failed to reconcile the committed release: %+v, %d writes", out, len(fake.applied))
	}
	if out := tick(); out.Err != nil || out.ImageAutomation != ImageOutcomeCurrent || len(fake.applied) != writes+1 {
		t.Fatalf("stable release was not observed on later pulls: %+v, %d writes", out, len(fake.applied))
	}

}

type catalogRegistry struct {
	tags   []string
	digest string
	image  string
	lists  int
}

func (r *catalogRegistry) Tags(_ context.Context, repo string) ([]string, error) {
	r.lists++
	return r.tags, nil
}

func (r *catalogRegistry) Digest(_ context.Context, image string) (string, error) {
	r.image = image
	return r.digest, nil
}
