package grpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
)

const (
	backupDatabase   = `{"forward":{"command":"backup","timeout":"11m"},"when":"pre-deploy","backwardCompatible":false}`
	restoreDatabase  = `{"forward":{"command":"backup","timeout":"11m"},"reverse":{"command":"restore"},"when":"pre-deploy","backwardCompatible":false}`
	registeredBackup = `{"backup":{"checkout/dev/app":["/opt/hooks/backup","operator-only"]},"restore":{"checkout/dev/app":["/opt/hooks/restore"]}}`
	requiredBackup   = `{"checkout/dev/app":{"command":"backup","when":"pre-deploy"}}`
	requiredHooksEnv = "ROLLOPS_DATABASE_HOOKS_REQUIRED"
)

type databaseAdmission struct{}

func (databaseAdmission) Admit(context.Context, string, provenance.SourceRevision) (string, error) {
	return "verified", nil
}

func (databaseAdmission) AdmitBuilt(context.Context, string, string) (string, string, error) {
	return strings.Repeat("b", 40), "verified", nil
}

func desiredWithDatabase(t *testing.T, image, database string) config.DesiredRelease {
	t.Helper()
	raw := fmt.Sprintf(`{"version":"1.0.1","source":{"provider":"git","repository":"https://example.com/checkout","revision":"0123456789012345678901234567890123456789"},"artifacts":[{"role":"app","kind":"oci-image","locator":%q}]`, image)
	if database != "" {
		raw += `,"database":` + database
	}
	d := config.DesiredRelease{Release: new(config.DeclaredRelease)}
	dec := json.NewDecoder(strings.NewReader(raw + "}"))
	dec.DisallowUnknownFields()
	mustDeploy(t, dec.Decode(d.Release))
	mustDeploy(t, d.Release.Validate())
	return d
}

func TestDeclaredDatabaseAdmission(t *testing.T) {
	for _, tt := range []struct {
		name, database, registry, required, want string
	}{
		{name: "unregistered forward", database: backupDatabase, want: "not registered"},
		{name: "unregistered reverse", database: restoreDatabase, registry: `{"backup":{"checkout/dev/app":["/opt/hooks/backup"]}}`, want: "not registered"},
		{name: "wrong target", database: backupDatabase, registry: `{"backup":{"checkout/dev/other":["/opt/hooks/backup"]}}`, want: "not registered"},
		{name: "missing required hook", registry: registeredBackup, required: requiredBackup, want: "backup"},
		{name: "wrong command", database: strings.Replace(backupDatabase, "backup", "restore", 1), registry: registeredBackup, required: requiredBackup, want: "backup"},
		{name: "wrong timing", database: strings.Replace(backupDatabase, "pre-deploy", "post-promote", 1), registry: registeredBackup, required: requiredBackup, want: "pre-deploy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(config.DatabaseCommandsEnv, tt.registry)
			t.Setenv(requiredHooksEnv, tt.required)
			db, _, eng := deploymentEngine(t)
			by := identity.Principal{ID: "gitops:example", Type: identity.PrincipalSystem}
			env, _, image := seedDeployment(t, db, by)
			svc := deploy.New(eng, db)
			d := desiredWithDatabase(t, image, tt.database)
			_, err := svc.DeclareRelease(t.Context(), env.ID, d, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
			if !errors.Is(err, deploy.ErrDeclarationRefused) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("admission = %v, want declaration refused mentioning %q", err, tt.want)
			}
			releases, err := db.Releases().List(t.Context(), env.ProjectID)
			mustDeploy(t, err)
			if len(releases) != 1 {
				t.Fatalf("refusal registered a release: %d releases", len(releases))
			}
		})
	}
}

func TestDeclaredDatabaseRunsWhenOnlyHooksChange(t *testing.T) {
	t.Setenv(config.DatabaseCommandsEnv, registeredBackup)
	t.Setenv(requiredHooksEnv, "")
	ctx := t.Context()
	var calls int
	db, target, eng := deploymentEngine(t, engine.WithDatabaseRollbackRunner(databaseRunnerFunc(func(_ context.Context, args []string) error {
		calls++
		if !slices.Equal(args, []string{"/opt/hooks/backup", "operator-only"}) {
			t.Fatalf("hook argv = %q", args)
		}
		return nil
	})))
	target.trackAppliedFingerprint = true
	by := identity.Principal{ID: "gitops:example", Type: identity.PrincipalSystem}
	actor := rollout.Identity{Kind: "system", Name: by.ID}
	env, initial, image := seedDeployment(t, db, by)
	svc := deploy.New(eng, db)
	cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: initial.ID, Strategy: deployment.StrategyRolling, Actor: by, Lifetime: time.Hour}
	baseline, err := svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	_, err = svc.ApplyStoredPlan(ctx, baseline.ID, actor, allowAnyTarget)
	mustDeploy(t, err)
	_, err = eng.PromoteAdmitted(ctx, baseline.ID, actor, "")
	mustDeploy(t, err)

	d := desiredWithDatabase(t, image, backupDatabase)
	declare := func(d config.DesiredRelease) identity.ReleaseID {
		t.Helper()
		id, err := svc.DeclareRelease(ctx, env.ID, d, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
		mustDeploy(t, err)
		return id
	}
	d.ReleaseID = declare(d)
	if d.ReleaseID == initial.ID || declare(d) != d.ReleaseID {
		t.Fatal("declared hooks were not included in release identity")
	}
	other := desiredWithDatabase(t, image, restoreDatabase)
	if id, err := svc.DeclareRelease(ctx, env.ID, other, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{}); !errors.Is(err, port.ErrAlreadyExists) || id != "" {
		t.Fatalf("changed hooks reused an existing version: id=%s err=%v", id, err)
	}
	other.Release.Version = "1.0.2"
	if declare(other) == d.ReleaseID {
		t.Fatal("new version with changed hooks reused the earlier release")
	}
	t.Setenv(config.DatabaseCommandsEnv, "")
	if _, err := svc.DeclareRelease(ctx, env.ID, d, by, allowAnyTarget, nil, deploy.DeclarationOrigin{}); !errors.Is(err, deploy.ErrDeclarationRefused) {
		t.Fatalf("existing release bypassed target registration check: %v", err)
	}
	t.Setenv(config.DatabaseCommandsEnv, registeredBackup)

	cmd.ReleaseID = d.ReleaseID
	p, err := svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	wire, err := json.Marshal(p)
	mustDeploy(t, err)
	if !strings.Contains(string(wire), "database.forward.digest") || strings.Contains(string(wire), "operator-only") {
		t.Fatalf("plan omitted the digest or exposed operator arguments: %s", wire)
	}
	t.Setenv(config.DatabaseCommandsEnv, strings.Replace(registeredBackup, "operator-only", "changed", 1))
	if _, err := svc.ApplyStoredPlan(ctx, p.ID, actor, allowAnyTarget); !errors.Is(err, plan.ErrPlanStale) || calls != 0 || len(target.applied) != 1 {
		t.Fatalf("changed registration: apply = %v, hook calls = %d, target writes = %d", err, calls, len(target.applied))
	}
	t.Setenv(config.DatabaseCommandsEnv, registeredBackup)

	observe := func() deploy.DriftObservation {
		t.Helper()
		o, err := svc.ObserveDesiredRelease(ctx, env.ID, d, by, allowAnyTarget, true)
		mustDeploy(t, err)
		return o
	}
	o := observe()
	if !o.Drifted || o.Incident == "" {
		t.Fatal("matching image hid a new release with a hook")
	}
	r, err := svc.ReconcileDesiredRelease(ctx, env.ID, d.ReleaseID, by, o, allowAnyTarget)
	mustDeploy(t, err)
	if r == nil || r.Phase != rollout.PhasePromoted || calls != 1 {
		t.Fatalf("reconcile = %v, hook calls = %d", r, calls)
	}
	if o = observe(); o.Drifted {
		t.Fatal("promoted hook still appears pending")
	}

	cmd.ReleaseID = initial.ID
	drop, err := svc.PlanDeployment(ctx, cmd, nil)
	mustDeploy(t, err)
	line := plan.Change{Path: "database.forward.command", From: "backup", To: "(none)"}
	if !slices.Contains(drop.Operations[0].Diff.Changes, line) {
		t.Fatalf("plan did not show the removed hook: %+v", drop.Operations[0].Diff.Changes)
	}
	t.Setenv(requiredHooksEnv, requiredBackup)
	_, err = svc.PlanDeployment(ctx, cmd, nil)
	if !errors.Is(err, deploy.ErrUnsupportedPlan) || !strings.Contains(err.Error(), "backup") {
		t.Fatalf("plan without required backup = %v", err)
	}
	if code, message := catalogapi.ErrorDetails(err); code != "CAPABILITY_UNSUPPORTED" || !strings.Contains(message, `"backup" at pre-deploy`) {
		t.Fatalf("public plan refusal = %s %q, want the required backup and timing", code, message)
	}
	if _, err := svc.ApplyStoredPlan(ctx, drop.ID, actor, allowAnyTarget); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("new requirement did not invalidate saved plan: %v", err)
	}
	t.Setenv(requiredHooksEnv, "")
	_, err = svc.ApplyStoredPlan(ctx, drop.ID, actor, allowAnyTarget)
	mustDeploy(t, err)
}

func TestDeclaredDatabaseImageProposal(t *testing.T) {
	t.Setenv(config.DatabaseCommandsEnv, registeredBackup)
	t.Setenv(requiredHooksEnv, "")
	for _, compatible := range []bool{false, true} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("compatible=%t/existing=%t", compatible, existing), func(t *testing.T) {
				ctx := t.Context()
				db, _, eng := deploymentEngine(t)
				by := identity.Principal{ID: "gitops:example", Type: identity.PrincipalSystem}
				env, _, image := seedDeployment(t, db, by)
				svc := deploy.New(eng, db)
				database := restoreDatabase
				if compatible {
					database = strings.Replace(database, "false", "true", 1)
				}
				d := desiredWithDatabase(t, image, database)
				var err error
				d.ReleaseID, err = svc.DeclareRelease(ctx, env.ID, d, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
				mustDeploy(t, err)
				next := digest.Of([]byte("next image"))
				if existing {
					candidate := desiredWithDatabase(t, "example.com/checkout@"+next.String(), restoreDatabase)
					candidate.Release.Version = "1.0.2"
					candidate.Release.Source.Revision = strings.Repeat("b", 40)
					_, err := svc.DeclareRelease(ctx, env.ID, candidate, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
					mustDeploy(t, err)
				}
				proposal, err := svc.ProposeDesiredImage(ctx, env.ID, d, allowAnyTarget, func(string, string, digest.Digest) (deploy.ImageCandidate, error) {
					return deploy.ImageCandidate{Digest: next, Version: "v1.0.2"}, nil
				}, databaseAdmission{})
				mustDeploy(t, err)
				if compatible {
					if proposal.Status != deploy.ImageAwaiting || proposal.Desired.ReleaseID != d.ReleaseID ||
						!strings.Contains(proposal.AwaitingReason, "backward-compatible migration") {
						t.Fatalf("compatibility assertion did not stop writeback: %+v", proposal)
					}
					return
				}
				if proposal.Status != deploy.ImageProposed || proposal.Desired.Release == nil || proposal.Desired.ReleaseID != "" {
					t.Fatalf("no content proposal: %+v", proposal)
				}
				raw, err := json.Marshal(proposal.Desired.Release)
				mustDeploy(t, err)
				var got map[string]json.RawMessage
				mustDeploy(t, json.Unmarshal(raw, &got))
				raw, err = json.Marshal(d.Release)
				mustDeploy(t, err)
				var original map[string]json.RawMessage
				mustDeploy(t, json.Unmarshal(raw, &original))
				if got["database"] == nil || string(got["database"]) != string(original["database"]) {
					t.Fatalf("proposal changed hooks: %s -> %s", original["database"], got["database"])
				}
			})
		}
	}
}

func TestDeclaredDatabaseRecoveryAroundPreDeploy(t *testing.T) {
	t.Setenv(config.DatabaseCommandsEnv, registeredBackup)
	t.Setenv(requiredHooksEnv, "")
	for _, stage := range []string{"before", "during", "after"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			var calls int
			var target *recordingDeploymentTarget
			var db *sqlite.Store
			var eng *engine.Engine
			db, target, eng = deploymentEngine(t, engine.WithLeaseOwner("first"), engine.WithDatabaseRollbackRunner(databaseRunnerFunc(func(context.Context, []string) error {
				calls++
				if len(target.applied) != 0 {
					t.Error("target written before the hook finished")
				}
				if stage == "during" {
					runtime.Goexit()
				}
				if stage == "after" {
					return db.ReleaseLease(ctx, hookLeaseKey, "first")
				}
				return nil
			})))
			by := identity.Principal{ID: "gitops:example", Type: identity.PrincipalSystem}
			actor := rollout.Identity{Kind: "system", Name: by.ID}
			env, _, image := seedDeployment(t, db, by)
			svc := deploy.New(eng, db)
			d := desiredWithDatabase(t, image, backupDatabase)
			id, err := svc.DeclareRelease(ctx, env.ID, d, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
			mustDeploy(t, err)
			cmd := deploy.PlanCommand{EnvironmentID: env.ID, ReleaseID: id, Strategy: deployment.StrategyRolling, Actor: by, Lifetime: time.Hour}
			p, err := svc.PlanDeployment(ctx, cmd, nil)
			mustDeploy(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = svc.ApplyStoredPlanWithAdmission(ctx, p.ID, actor, allowAnyTarget, func(rollout.Rollout) context.Context {
					if stage == "before" {
						runtime.Goexit()
					}
					return ctx
				})
			}()
			<-done
			mustDeploy(t, eng.RecoverStoredDeployments(ctx))
			r, err := db.LoadRollout(ctx, string(p.ID))
			mustDeploy(t, err)
			want := map[string]string{"before": "", "during": "started", "after": "completed"}[stage]
			var checkpoint struct{ Forward string }
			mustDeploy(t, json.Unmarshal(r.ReviewedDatabase, &checkpoint))
			if r.Phase != rollout.PhaseFailed || checkpoint.Forward != want || len(target.applied) != 0 {
				t.Fatalf("recovery phase = %s, forward = %q, writes = %d, want failed/%q/0", r.Phase, checkpoint.Forward, len(target.applied), want)
			}
			_, err = svc.ApplyStoredPlan(ctx, p.ID, actor, allowAnyTarget)
			mustDeploy(t, err)
			wantCalls := 1
			if stage == "before" {
				wantCalls = 0
			}
			if calls != wantCalls || len(target.applied) != 0 {
				t.Fatalf("replay of interrupted deployment: hook calls = %d, writes = %d", calls, len(target.applied))
			}
		})
	}
}
