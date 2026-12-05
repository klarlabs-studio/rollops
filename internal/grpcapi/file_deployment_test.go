package grpcapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/target/stamped"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestStoredFileArtifactDeployment(t *testing.T) {
	for _, tc := range []struct{ driver, strategy string }{{"ssh", "rolling"}, {"ftp", "rolling"}, {"ftp", "direct"}} {
		t.Run(tc.driver+"/"+tc.strategy, func(t *testing.T) {
			driver := tc.driver
			oldStrategy := tc.strategy
			if oldStrategy == "direct" {
				oldStrategy = "blue-green"
			}
			ctx := t.Context()
			root := t.TempDir()
			t.Setenv("ROLLOPS_ARTIFACT_ROOT", root)
			actor := rollout.Identity{Kind: "human", Name: "release-operator"}
			principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
			db, _, _ := deploymentEngine(t)
			env, _, _ := seedDeployment(t, db, principal)
			cfg := config.Config{
				APIVersion: config.SchemaVersion, Kind: config.Kind, Metadata: config.Metadata{Name: "checkout"},
				Spec: config.Spec{
					Target: config.Target{
						Kind: driver, Ref: "checkout/dev/app", Env: "dev",
						Spec: map[string]any{"host": "deploy.example", "deployPath": "payload"},
					},
					Strategy: config.Strategy{Type: oldStrategy},
				},
			}
			if driver == "ssh" {
				key, err := ssh.NewPublicKey(make(ed25519.PublicKey, ed25519.PublicKeySize))
				mustDeploy(t, err)
				cfg.Spec.Target.Spec["privateKeyPath"] = "secret:key-path"
				cfg.Spec.Target.Spec["hostKey"] = string(ssh.MarshalAuthorizedKey(key))
			} else {
				cfg.Spec.Target.Spec["password"] = "secret:ftp-password"
			}
			projectRoot := filepath.Join(root, string(env.ProjectID))
			mustDeploy(t, os.Mkdir(projectRoot, 0700))

			ids, clock := identity.NewGenerator(), identity.NewSystemClock()
			stage := func(version string, contents []byte) (migrate.Bundle, string) {
				t.Helper()
				name := version + ".bin"
				path := filepath.Join(projectRoot, name)
				mustDeploy(t, os.WriteFile(path, contents, 0600))
				bundle, err := migrate.TranslateRolloutConfig(cfg, migrate.Options{
					Version: version, SourceRepository: "https://github.com/example/checkout",
					SourceRevision: strings.Repeat("a", 40), ConfigRoot: projectRoot, FileArtifactPath: name,
				})
				mustDeploy(t, err)
				if len(bundle.Losses) > 0 || bundle.Strategy != deployment.Strategy(tc.strategy) {
					t.Fatalf("migration losses: %v", bundle.Losses)
				}
				return bundle, path
			}
			register := func(bundle migrate.Bundle) release.Release {
				t.Helper()
				bundle.Artifact.ProjectID = env.ProjectID
				a, err := artifact.New(ids, clock, *bundle.Artifact)
				mustDeploy(t, err)
				mustDeploy(t, db.Artifacts().Create(ctx, a))
				bundle.Release.ProjectID = env.ProjectID
				bundle.Release.Artifacts[0].ArtifactID = a.ID
				rel, err := release.New(ids, clock, principal, *bundle.Release)
				mustDeploy(t, err)
				mustDeploy(t, db.Releases().Create(ctx, rel))
				return rel
			}

			files := map[string][]byte{}
			payloadWrites := 0
			notFound := errors.New("remote file missing")
			reg := itarget.NewRegistry()
			reg.Register(driver, func(cfg config.Target) (*targetv1.Bound, error) {
				return stamped.New(targetv1.Metadata{Kind: driver, Name: cfg.Ref, Version: "v1"}, "payload", "stamp", stamped.Backend{
					NotFound: notFound,
					Read: func(_ context.Context, path string) ([]byte, error) {
						data, ok := files[path]
						if !ok {
							return nil, notFound
						}
						return data, nil
					},
					Write: func(_ context.Context, path string, data []byte) error {
						if path == "payload" {
							payloadWrites++
						}
						files[path] = bytes.Clone(data)
						return nil
					},
					Health: func(context.Context) (targetv1.HealthStatus, error) {
						return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
					},
				}).Bind(), nil
			})
			eng := engine.New(db, reg)
			svc := deploy.New(eng, db)
			authorize := func(config.Target) error { return nil }
			planFile := func(rel release.Release) (plan.DeploymentPlan, error) {
				return svc.PlanDeploymentAuthorized(ctx, deploy.PlanCommand{
					EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.Strategy(tc.strategy),
					Actor: principal, Lifetime: time.Hour,
				}, authorize, nil)
			}
			first := []byte("first binary payload\x00\xff")
			firstBundle, firstPath := stage("2.0.0", first)
			env.Targets = firstBundle.Environments[0].Targets
			_, err := db.Environments().Update(ctx, env)
			mustDeploy(t, err)
			rel := register(firstBundle)
			p, err := planFile(rel)
			mustDeploy(t, err)
			if payloadWrites != 0 || p.Operations[0].Diff.Changes[1].To != digest.Of(first).String() {
				t.Fatalf("plan wrote to the target or did not record the artifact digest: %+v", p.Operations)
			}
			wire, err := json.Marshal(p)
			mustDeploy(t, err)
			if bytes.Contains(wire, []byte(firstPath)) || bytes.Contains(wire, []byte("first binary payload")) {
				t.Fatal("plan exposed the staged path or payload")
			}

			tampered := bytes.Clone(first)
			tampered[0] ^= 0xff
			mustDeploy(t, os.WriteFile(firstPath, tampered, 0600))
			if _, err := planFile(rel); err == nil {
				t.Fatal("planned a file whose content did not match the declared digest")
			}
			if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize); !errors.Is(err, engine.ErrPlanChanged) {
				t.Fatalf("applying a changed artifact returned %v, want stale plan", err)
			}
			if payloadWrites != 0 {
				t.Fatal("apply wrote a tampered file")
			}
			mustDeploy(t, os.WriteFile(firstPath, first, 0600))
			r, err := svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
			mustDeploy(t, err)
			if !bytes.Equal(files["payload"], first) || r.Phase != rollout.PhaseVerifying || string(r.Strategy) != tc.strategy {
				t.Fatalf("first apply payload=%q phase=%s", files["payload"], r.Phase)
			}
			if tc.strategy == "direct" && (r.StepTotal != 1 || r.StepWeight != 100) {
				t.Fatalf("direct apply used %d steps at weight %d", r.StepTotal, r.StepWeight)
			}
			stamp := files["stamp"]
			delete(files, "stamp")
			if _, err := eng.Promote(ctx, r.ID, actor, true); !errors.Is(err, engine.ErrDeploymentState) {
				t.Fatalf("older forced promotion of a typed deployment returned %v", err)
			}
			if _, err := eng.VerifyOrRollback(ctx, r.ID, r.Desired, &config.Config{}); !errors.Is(err, engine.ErrDeploymentState) {
				t.Fatalf("older verify-and-promote of a typed deployment returned %v", err)
			}
			if _, err := eng.PromoteAdmitted(ctx, p.ID, actor, ""); !errors.Is(err, engine.ErrVerificationFailed) {
				t.Fatalf("promotion without a matching artifact stamp returned %v", err)
			}
			files["stamp"] = stamp
			_, err = eng.PromoteAdmitted(ctx, p.ID, actor, "")
			mustDeploy(t, err)
			mustDeploy(t, os.Remove(firstPath))
			_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
			mustDeploy(t, err)
			if payloadWrites != 1 {
				t.Fatal("retry replayed an admitted file deployment")
			}

			other, _ := stage("2.1.0", nil)
			p2, err := planFile(register(other))
			mustDeploy(t, err)
			_, err = svc.ApplyStoredPlan(ctx, p2.ID, actor, authorize)
			mustDeploy(t, err)
			if len(files["payload"]) != 0 || payloadWrites != 2 {
				t.Fatalf("empty file deployment payload=%q writes=%d", files["payload"], payloadWrites)
			}
			svc = deploy.New(engine.New(db, reg), db)
			restored, err := svc.RollbackDeployment(ctx, p2.ID, actor, "restore first file")
			mustDeploy(t, err)
			if !bytes.Equal(files["payload"], first) || restored.Phase != rollout.PhaseRolledBack {
				t.Fatalf("rollback payload=%q phase=%s", files["payload"], restored.Phase)
			}
		})
	}
}
