package migrate_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/migrate"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/target/kubernetes"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

func TestMigrationPlanParity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		strategy  deployment.Strategy
		configure func(*config.Config)
	}{
		{name: "inline digest", strategy: deployment.StrategyRolling, configure: func(*config.Config) {}},
		{name: "override digest", strategy: deployment.StrategyRolling, configure: func(c *config.Config) {
			c.Spec.Target.Spec["image"] = image
			c.Spec.Target.Spec["manifest"] = strings.ReplaceAll(manifest, image, "old.example.com/payments/api:old")
		}},
		{name: "canary with implicit completion", strategy: deployment.StrategyCanary, configure: func(c *config.Config) {
			c.Spec.Strategy = config.Strategy{Type: "canary", Steps: []config.StrategyStep{{Weight: 25, Pause: "2m"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sqlite.Open(t.TempDir() + "/rollops.db")
			requireOK(t, err)
			t.Cleanup(func() { _ = db.Close() })
			cfg := minimal()
			tc.configure(&cfg)
			bundle, err := migrate.TranslateRolloutConfig(cfg, options())
			requireOK(t, err)
			if len(bundle.Losses) > 0 || bundle.Strategy != tc.strategy {
				t.Fatalf("unexpected migration strategy %q or losses %v", bundle.Strategy, bundle.Losses)
			}
			probe := &planProbe{}
			reg := target.NewRegistry()
			var planned []config.Target
			reg.Register("kubernetes", testtarget.Factory("kubernetes", func(t config.Target) (testtarget.Double, error) {
				planned = append(planned, t)
				return probe, nil
			}))
			eng := engine.New(db, reg)
			legacy, err := eng.Plan(ctx, &cfg)
			requireOK(t, err)

			svc := catalog.New(db)
			actor := identity.Principal{ID: "migration-test", Type: identity.PrincipalHuman}
			p, err := svc.CreateProject(ctx, actor, bundle.Project)
			requireOK(t, err)
			env := bundle.Environments[0]
			env.ProjectID = p.ID
			env, err = svc.CreateEnvironment(ctx, actor, env)
			requireOK(t, err)
			bundle.Artifact.ProjectID = p.ID
			art, err := svc.RegisterArtifact(ctx, actor, *bundle.Artifact)
			requireOK(t, err)
			bundle.Release.ProjectID = p.ID
			bundle.Release.Artifacts[0].ArtifactID = art.ID
			rel, err := svc.CreateRelease(ctx, actor, *bundle.Release)
			requireOK(t, err)
			migrated, err := deploy.New(eng, db).PlanDeployment(ctx, deploy.PlanCommand{
				EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: bundle.Strategy, Actor: actor, Lifetime: time.Hour,
			}, nil)
			requireOK(t, err)

			if len(planned) < 2 || probe.applies != 0 {
				t.Fatalf("expected read-only observation of legacy and migrated targets, got %d plans and %d applies", len(planned), probe.applies)
			}
			for _, target := range planned {
				if target.Ref != cfg.Spec.Target.Ref || target.Env != cfg.Spec.Target.Env || target.Criticality != cfg.Spec.Target.Criticality ||
					target.Spec["namespace"] != cfg.Spec.Target.Spec["namespace"] || target.Spec["resource"] != cfg.Spec.Target.Spec["resource"] {
					t.Fatalf("target identity or policy scope changed: %+v", target)
				}
			}
			first := renderDeployment(t, planned[0])
			for _, plannedTarget := range planned[1:] {
				if got := renderDeployment(t, plannedTarget); !reflect.DeepEqual(got, first) {
					t.Fatalf("rendered deployment changed: got %v, want %v", got, first)
				}
			}
			changes := migrated.Operations[0].Diff.Changes
			if legacy.Action != "create" || changes[0].From != legacy.ObservedDigest() || changes[1].To != art.Digest.String() {
				t.Fatalf("unexpected legacy action or migrated diff: %s, %+v", legacy.Action, changes)
			}
			if tc.strategy == deployment.StrategyCanary {
				if len(changes) != 6 || changes[2].To != "25" || changes[3].To != "2m0s" || changes[4].To != "100" || changes[5].To != "0s" {
					t.Fatalf("unexpected migrated canary steps: %+v", changes)
				}
			}
		})
	}
}

func renderDeployment(t *testing.T, cfg config.Target) map[string]any {
	t.Helper()
	bound, err := kubernetes.New(cfg)
	requireOK(t, err)
	t.Cleanup(func() { _ = bound.Close() })
	spec, err := json.Marshal(cfg.Spec)
	requireOK(t, err)
	result, err := bound.Plan(t.Context(), targetv1.PlanRequest{
		Mode: targetv1.PlanRenderOnly, Desired: targetv1.DesiredState{Kind: cfg.Kind, Spec: spec},
	})
	requireOK(t, err)
	var rendered map[string]any
	requireOK(t, yaml.Unmarshal(result.Rendered, &rendered))
	return rendered
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type planProbe struct{ applies int }

func (p *planProbe) Apply(context.Context, rollout.Manifest) (targetv1.ApplyResult, error) {
	p.applies++
	return targetv1.ApplyResult{}, errors.New("planning must never apply")
}

func (*planProbe) Observe(context.Context) (rollout.Fingerprint, error) {
	return rollout.Fingerprint{}, nil
}

func (*planProbe) Health(context.Context) (targetv1.HealthStatus, error) {
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
}
