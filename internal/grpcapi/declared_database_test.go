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

func TestImageProposalRespectsCatalogHooksAndVersion(t *testing.T) {
	const version = "1.0.2"
	for _, tt := range []struct {
		name, current, registered, required string
		existing, otherImage, digestOnly    bool
		unregisterHook                      bool
		awaitID, awaitInline                bool
		wantReason                          string
	}{
		{name: "registered release adds a hook", existing: true, registered: backupDatabase, awaitInline: true, wantReason: "database hooks differ"},
		{name: "registered release supplies required hook", existing: true, registered: backupDatabase, required: requiredBackup, awaitInline: true, wantReason: "database hooks differ"},
		{name: "registered release removes a hook", existing: true, current: backupDatabase, awaitInline: true, wantReason: "database hooks differ"},
		{name: "registered release removes required hook", existing: true, current: backupDatabase, required: requiredBackup, awaitID: true, awaitInline: true, wantReason: "requires database hook"},
		{name: "registered release changes required timing", existing: true, current: backupDatabase, registered: strings.Replace(backupDatabase, "pre-deploy", "post-promote", 1), required: requiredBackup, awaitID: true, awaitInline: true, wantReason: "requires database hook"},
		{name: "matching hooks are no longer registered for the target", existing: true, current: backupDatabase, registered: backupDatabase, unregisterHook: true, awaitID: true, awaitInline: true, wantReason: "not registered for this target"},
		{name: "registered release keeps hooks", existing: true, current: restoreDatabase, registered: restoreDatabase, required: requiredBackup},
		{name: "registered release and current have no hooks", existing: true},
		{name: "new release carries hooks", current: restoreDatabase, required: requiredBackup},
		{name: "new release without hooks"},
		{name: "new release lacks required hook", required: requiredBackup, awaitID: true, awaitInline: true, wantReason: "requires database hook"},
		{name: "version belongs to another image", existing: true, otherImage: true, awaitID: true, awaitInline: true, wantReason: "already registered"},
		{name: "unregistered digest would reuse current version", digestOnly: true, awaitID: true, awaitInline: true, wantReason: "already registered"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(config.DatabaseCommandsEnv, registeredBackup)
			t.Setenv(config.DatabaseHooksRequiredEnv, "")
			ctx := t.Context()
			db, _, eng := deploymentEngine(t)
			by := identity.Principal{ID: "gitops:example", Type: identity.PrincipalSystem}
			env, _, image := seedDeployment(t, db, by)
			svc := deploy.New(eng, db)
			declare := func(desired config.DesiredRelease) identity.ReleaseID {
				t.Helper()
				id, err := svc.DeclareRelease(ctx, env.ID, desired, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
				mustDeploy(t, err)
				return id
			}
			current := desiredWithDatabase(t, image, tt.current)
			current.ReleaseID = declare(current)
			nextDigest := digest.Of([]byte("next image"))
			var existing identity.ReleaseID
			if tt.existing {
				registeredDigest := nextDigest
				if tt.otherImage {
					registeredDigest = digest.Of([]byte("other image"))
				}
				registered := desiredWithDatabase(t, "example.com/checkout@"+registeredDigest.String(), tt.registered)
				registered.Release.Version = version
				existing = declare(registered)
			}
			t.Setenv(config.DatabaseHooksRequiredEnv, tt.required)
			if tt.unregisterHook {
				t.Setenv(config.DatabaseCommandsEnv, "")
			}
			candidate := deploy.ImageCandidate{Digest: nextDigest, Version: "v" + version}
			wantVersion := version
			if tt.digestOnly {
				candidate.Version = ""
				wantVersion = current.Release.Version
			}
			var proposals []config.DesiredRelease
			for _, form := range []struct {
				name  string
				id    bool
				await bool
			}{
				{name: "release ID", id: true, await: tt.awaitID},
				{name: "inline release", await: tt.awaitInline},
			} {
				t.Run(form.name, func(t *testing.T) {
					desired := current
					if form.id {
						desired.Release = nil
					}
					proposal, err := svc.ProposeDesiredImage(ctx, env.ID, desired, allowAnyTarget, func(string, string, digest.Digest) (deploy.ImageCandidate, error) {
						return candidate, nil
					}, databaseAdmission{})
					mustDeploy(t, err)
					if form.await {
						if proposal.Status != deploy.ImageAwaiting || proposal.Desired.ReleaseID != current.ReleaseID || proposal.Desired.Release != desired.Release ||
							!strings.Contains(proposal.AwaitingReason, wantVersion) || !strings.Contains(proposal.AwaitingReason, tt.wantReason) {
							t.Fatalf("proposal = %+v, want to wait for version %s with reason %q", proposal, wantVersion, tt.wantReason)
						}
						return
					}
					if proposal.Status != deploy.ImageProposed {
						t.Fatalf("proposal = %+v, want a proposal", proposal)
					}
					if form.id && existing != "" {
						if proposal.Desired.ReleaseID != existing || proposal.Desired.Release != nil || proposal.DatabaseHooksChanged != (tt.current != tt.registered) {
							t.Fatalf("proposal = %+v, want registered release %s by ID", proposal, existing)
						}
						return
					}
					if proposal.Desired.ReleaseID != "" || proposal.Desired.Release == nil || proposal.Desired.Release.Version != version {
						t.Fatalf("proposal = %+v, want inline release %s", proposal, version)
					}
					got, err := proposal.Desired.Release.Database.Hooks()
					mustDeploy(t, err)
					want, err := current.Release.Database.Hooks()
					mustDeploy(t, err)
					if got != want {
						t.Fatalf("proposed hooks = %+v, want %+v", got, want)
					}
					proposals = append(proposals, proposal.Desired)
				})
			}
			for _, proposed := range proposals {
				id := declare(proposed)
				if existing == "" {
					existing = id
				} else if id != existing {
					t.Fatalf("proposal registered %s, want existing release %s", id, existing)
				}
			}
		})
	}
}

// A watch on a digest has no version to choose by. When two versions hold the
// new image, the one that keeps the current hooks is taken; between two that
// both keep them, or none, nothing is guessed.
func TestDigestProposalPrefersTheReleaseThatKeepsTheHooks(t *testing.T) {
	for _, tt := range []struct {
		name, current string
		registered    [2]string
		want          int // index of the release to take, -1 for none
	}{
		{name: "one keeps the hook", current: backupDatabase, registered: [2]string{"", backupDatabase}, want: 1},
		{name: "one keeps having none", registered: [2]string{"", backupDatabase}, want: 0},
		{name: "both keep the hook", current: backupDatabase, registered: [2]string{backupDatabase, backupDatabase}, want: -1},
		{name: "neither keeps the hook", current: backupDatabase, registered: [2]string{"", ""}, want: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(config.DatabaseCommandsEnv, registeredBackup)
			t.Setenv(config.DatabaseHooksRequiredEnv, "")
			ctx := t.Context()
			db, _, eng := deploymentEngine(t)
			by := identity.Principal{ID: "gitops:example", Type: identity.PrincipalSystem}
			env, _, image := seedDeployment(t, db, by)
			svc := deploy.New(eng, db)
			declare := func(desired config.DesiredRelease) identity.ReleaseID {
				t.Helper()
				id, err := svc.DeclareRelease(ctx, env.ID, desired, by, allowAnyTarget, databaseAdmission{}, deploy.DeclarationOrigin{})
				mustDeploy(t, err)
				return id
			}
			current := desiredWithDatabase(t, image, tt.current)
			current.ReleaseID = declare(current)
			next := digest.Of([]byte("next image"))
			var ids [2]identity.ReleaseID
			for i, database := range tt.registered {
				registered := desiredWithDatabase(t, "example.com/checkout@"+next.String(), database)
				registered.Release.Version = []string{"1.0.2", "1.0.3"}[i]
				ids[i] = declare(registered)
			}
			current.Release = nil
			proposal, err := svc.ProposeDesiredImage(ctx, env.ID, current, allowAnyTarget, func(string, string, digest.Digest) (deploy.ImageCandidate, error) {
				return deploy.ImageCandidate{Digest: next}, nil
			}, databaseAdmission{})
			if tt.want < 0 {
				if err == nil || !strings.Contains(err.Error(), "multiple matching releases") {
					t.Fatalf("proposal = %+v, error %v, want the ambiguity refused", proposal, err)
				}
				return
			}
			mustDeploy(t, err)
			if proposal.Status != deploy.ImageProposed || proposal.Desired.ReleaseID != ids[tt.want] || proposal.DatabaseHooksChanged {
				t.Fatalf("proposal = %+v, want release %s with unchanged hooks", proposal, ids[tt.want])
			}
		})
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
