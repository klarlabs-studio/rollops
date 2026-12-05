package reconcile

import (
	"fmt"
	"os"
	"path/filepath"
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
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
)

func TestCatalogBatchPreflightsBeforeRepairingAnyTarget(t *testing.T) {
	for _, optOut := range []bool{false, true} {
		t.Run(fmt.Sprintf("continue-on-failure=%t", optOut), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			t.Setenv("ROLLOPS_ARTIFACT_ROOT", root)
			db := openWatchTestStore(t)
			cat := catalog.New(db)
			operator := identity.Principal{ID: "operator", Type: identity.PrincipalHuman}
			p, err := cat.CreateProject(ctx, operator, project.Project{Name: "app"})
			mustWatch(t, err)
			const web, assets = "app/prod/web", "app/prod/assets"
			addEnv := func(name, ref string) identity.EnvironmentID {
				t.Helper()
				env, err := cat.CreateEnvironment(ctx, operator, environment.Environment{
					ProjectID: p.ID, Name: name, Kind: environment.KindProduction,
					Targets: []environment.TargetBinding{{Name: "files", Driver: "ftp", Config: map[string]value.Ref{
						"ref": value.Literal(ref), "host": value.Literal("files.example"), "password": value.Secret("ftp-password"),
					}}},
				})
				mustWatch(t, err)
				return env.ID
			}
			webEnv, assetsEnv := addEnv("web", web), addEnv("assets", assets)
			payload := []byte("reviewed batch payload")
			stage := filepath.Join(root, string(p.ID))
			mustWatch(t, os.Mkdir(stage, 0700))
			mustWatch(t, os.WriteFile(filepath.Join(stage, "payload"), payload, 0600))
			a, err := cat.RegisterArtifact(ctx, operator, artifact.Artifact{
				ProjectID: p.ID, Kind: artifact.KindFile, Digest: digest.Of(payload), Locator: "file:payload", Size: int64(len(payload)),
			})
			mustWatch(t, err)
			rel, err := cat.CreateRelease(ctx, operator, release.Release{
				ProjectID: p.ID, Version: "1.0.0",
				Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/source", Revision: "0123456789abcdef0123456789abcdef01234567"},
				Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
			})
			mustWatch(t, err)
			ready, rejected := &refusingPreflightTarget{}, &refusingPreflightTarget{refuses: true}
			targets := map[string]testtarget.Double{web: ready, assets: rejected}
			reg := itarget.NewRegistry()
			reg.Register("ftp", testtarget.Factory("ftp", func(conf config.Target) (testtarget.Double, error) { return targets[conf.Ref], nil }))
			eng := engine.New(db, reg)
			policy := security.NewPolicy()
			role := security.Role{Name: "batch"}
			for _, ref := range []string{web, assets} {
				for _, perm := range []security.Permission{security.PermStatus, security.PermPlan, security.PermApply, security.PermPromote} {
					role.Grants = append(role.Grants, security.Grant{Perm: perm, Scope: security.Scope{TargetRef: ref}})
				}
			}
			policy.DefineRole(role)
			policy.Bind("system:gitops:catalog", role.Name)
			file := func(allow bool) string {
				return fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q,"continueOnFailure":%t}`, rel.ID, allow)
			}
			repo := makeRepoFiles(t, map[string]string{"web.json": file(false), "assets.json": file(optOut)})
			spec := RepoSpec{Name: "catalog", URL: repo, Ref: config.RepoRef{Branch: "main"}, CatalogMode: config.CatalogReconcile,
				CatalogBatch: []CatalogBatchEntry{{Environment: webEnv, Path: "web.json"}, {Environment: assetsEnv, Path: "assets.json"}}}
			w, err := NewWatcher(ctx, New(eng, nil), t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
			mustWatch(t, err)
			out := w.Tick(ctx)
			if ready.checks != 1 {
				t.Fatalf("first target received %d dry-runs", ready.checks)
			}
			if !optOut {
				if len(out) != 1 || out[0].Err == nil || rejected.checks != 1 || len(ready.applied) != 0 || len(rejected.applied) != 0 {
					t.Fatalf("gating refusal did not block every write: outcomes=%+v dry-runs=%d writes=%d/%d",
						out, rejected.checks, len(ready.applied), len(rejected.applied))
				}
				return
			}
			if len(out) != 2 || out[0].Err != nil || out[1].Err == nil || rejected.checks != 0 || len(ready.applied) != 1 || len(rejected.applied) != 0 {
				t.Fatalf("opted-out refusal interfered with sibling: outcomes=%+v dry-runs=%d writes=%d/%d",
					out, rejected.checks, len(ready.applied), len(rejected.applied))
			}
			retry := w.Tick(ctx)
			if len(retry) != 2 || retry[1].Err != nil || retry[1].Outcome.Rollout != nil || len(ready.applied) != 1 || len(rejected.applied) != 0 {
				t.Fatalf("batch repeated an already recorded terminal rollout: %+v", retry)
			}
		})
	}
}
