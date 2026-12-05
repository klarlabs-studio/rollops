package grpcapi

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	"go.klarlabs.de/rollops/internal/target/plugin"
)

func TestStoredArtifactDeploymentThroughInstalledTargetPlugin(t *testing.T) {
	ctx := t.Context()
	installDir, artifactDir := t.TempDir(), t.TempDir()
	state := filepath.Join(t.TempDir(), "target-state")
	t.Setenv("ROLLOPS_PLUGIN_DIR", installDir)
	t.Setenv("ROLLOPS_ARTIFACT_ROOT", artifactDir)
	t.Setenv("ROLLOPS_PLUGIN_ALLOWED_ENV", "ROLLOPS_TEST_PLUGIN_STATE")
	t.Setenv("ROLLOPS_TEST_PLUGIN_STATE", state)
	binary := filepath.Join(installDir, "test-target")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "../target/plugin/testdata/testplugintyped")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build plugin: %v\n%s", err, out)
	}
	binaryBytes, err := os.ReadFile(binary)
	mustDeploy(t, err)

	db, _, _ := deploymentEngine(t)
	actor := rollout.Identity{Kind: "human", Name: "release-operator"}
	principal := identity.Principal{ID: actor.Name, Type: identity.PrincipalHuman}
	env, template, _ := seedDeployment(t, db, principal)
	cfg := config.Config{
		APIVersion: config.SchemaVersion, Kind: config.Kind, Metadata: config.Metadata{Name: "checkout"},
		Spec: config.Spec{
			Target: config.Target{
				Kind: "plugin", Ref: "checkout/dev/app", Env: "dev", Criticality: "medium",
				Spec: map[string]any{"binary": binary, "sha256": strings.TrimPrefix(digest.Of(binaryBytes).String(), "sha256:")},
			},
			Strategy: config.Strategy{Type: "rolling"},
		},
	}
	reg := itarget.NewRegistry()
	reg.Register("plugin", plugin.BuildTyped)
	eng := engine.New(db, reg)
	svc := deploy.New(eng, db)
	dir := filepath.Join(artifactDir, string(env.ProjectID))
	mustDeploy(t, os.Mkdir(dir, 0700))

	ids, clock := identity.NewGenerator(), identity.NewSystemClock()
	stage := func(version string, payload []byte) (plan.DeploymentPlan, string) {
		t.Helper()
		path := filepath.Join(dir, version)
		mustDeploy(t, os.WriteFile(path, payload, 0600))
		bundle, err := migrate.TranslateRolloutConfig(cfg, migrate.Options{
			Version: version, SourceRepository: template.Source.Repository, SourceRevision: template.Source.Revision,
			ConfigRoot: dir, FileArtifactPath: version,
		})
		mustDeploy(t, err)
		if len(bundle.Losses) != 0 || bundle.Artifact == nil || bundle.Release == nil ||
			len(bundle.Environments) != 1 || len(bundle.Environments[0].Targets) != 1 {
			t.Fatalf("migration did not produce deployment inputs: %v", bundle.Losses)
		}
		if env.Targets[0].Driver != "plugin" {
			env.Targets = bundle.Environments[0].Targets
			_, err = db.Environments().Update(ctx, env)
			mustDeploy(t, err)
		}
		bundle.Artifact.ProjectID = env.ProjectID
		a, err := artifact.New(ids, clock, *bundle.Artifact)
		mustDeploy(t, err)
		mustDeploy(t, db.Artifacts().Create(ctx, a))
		bundle.Release.ProjectID = env.ProjectID
		bundle.Release.Artifacts[0].ArtifactID = a.ID
		rel, err := release.New(ids, clock, principal, *bundle.Release)
		mustDeploy(t, err)
		mustDeploy(t, db.Releases().Create(ctx, rel))
		p, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
			EnvironmentID: env.ID, ReleaseID: rel.ID, Strategy: deployment.StrategyRolling, Actor: principal, Lifetime: time.Hour,
		}, nil)
		mustDeploy(t, err)
		return p, path
	}
	checkPayload := func(want []byte) {
		t.Helper()
		data, err := os.ReadFile(state)
		mustDeploy(t, err)
		if !bytes.Equal(data, want) {
			t.Fatalf("plugin payload = %q, want %q", data, want)
		}
	}

	first := []byte{0x00, 0x87, 0xff}
	p, source := stage("2.0.0", first)
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("planning touched the plugin target: %v", err)
	}
	if got := p.Operations[0].Diff.Changes[1].To; got != digest.Of(first).String() {
		t.Fatalf("plan artifact digest = %q", got)
	}
	authorize := func(config.Target) error { return nil }
	_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, authorize)
	mustDeploy(t, err)
	checkPayload(first)
	_, err = eng.PromoteAdmitted(ctx, p.ID, actor, "")
	mustDeploy(t, err)
	mustDeploy(t, os.Remove(source))

	second := []byte{0xff, 0x87, 0x00}
	p2, source := stage("2.1.0", second)
	mustDeploy(t, os.WriteFile(source, first, 0600))
	if _, err := svc.ApplyStoredPlan(ctx, p2.ID, actor, authorize); !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("applying tampered artifact: %v", err)
	}
	checkPayload(first)
	mustDeploy(t, os.WriteFile(source, second, 0600))
	_, err = svc.ApplyStoredPlan(ctx, p2.ID, actor, authorize)
	mustDeploy(t, err)
	checkPayload(second)
	_, err = svc.RollbackDeployment(ctx, p2.ID, actor, "restore verified artifact")
	mustDeploy(t, err)
	checkPayload(first)
}
