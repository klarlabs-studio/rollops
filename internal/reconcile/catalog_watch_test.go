package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/port"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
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
	w, err := NewWatcher(ctx, nil, t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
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

	fake.fp = rollout.Fingerprint{Value: "driver-private-marker"}
	for range 2 {
		if o := tick(); o.Err != nil || !o.Outcome.Drift {
			t.Fatalf("drift outcome = %+v", o)
		}
	}
	t.Run("expired repair plan is closed once", func(t *testing.T) {
		svc := deploy.New(eng, db)
		actor := identity.Principal{ID: "gitops:catalog", Type: identity.PrincipalSystem}
		authorize := func(config.Target) error { return nil }
		obs, err := svc.ObserveDesiredRelease(ctx, env.ID, config.DesiredRelease{ReleaseID: rel.ID}, actor, authorize, false)
		mustWatch(t, err)
		draft, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
			EnvironmentID: env.ID, ReleaseID: rel.ID, Actor: actor, Strategy: deployment.StrategyRolling, Lifetime: time.Hour,
		}, nil)
		mustWatch(t, err)
		ids := identity.NewGenerator()
		clock := identity.ClockFunc(func() time.Time { return time.Now().UTC().Add(-time.Hour) })
		p, err := plan.New(ids, clock, actor, 30*time.Minute, draft)
		mustWatch(t, err)
		created, err := event.New(ids, clock, actor, event.Event{
			Type: event.DeploymentPlanCreated, AggregateType: event.AggregatePlan, AggregateID: string(p.ID),
			CorrelationID: obs.Incident, CausationID: obs.Incident,
		})
		mustWatch(t, err)
		started, err := event.New(ids, clock, actor, event.Event{
			Type: event.ReconcileStarted, AggregateType: event.AggregatePlan, AggregateID: string(p.ID),
			CorrelationID: obs.Incident, CausationID: obs.Incident,
		})
		mustWatch(t, err)
		mustWatch(t, db.WithinTransaction(ctx, func(ctx context.Context) error {
			if err := db.Plans().Create(ctx, p); err != nil {
				return err
			}
			if _, err := db.Events().Append(ctx, created); err != nil {
				return err
			}
			_, err := db.Events().Append(ctx, started)
			return err
		}))
		if r, err := svc.ReconcileDesiredRelease(ctx, env.ID, rel.ID, actor, obs, authorize); r != nil || !errors.Is(err, plan.ErrPlanExpired) {
			t.Fatalf("first expiry = %v, %v", r, err)
		}
		for range 2 {
			svc = deploy.New(eng, db)
			if r, err := svc.ReconcileDesiredRelease(ctx, env.ID, rel.ID, actor, obs, authorize); r != nil || err != nil {
				t.Fatalf("repeated repair = %v, %v", r, err)
			}
		}
		reader := catalogapi.WithCaller(ctx, rollout.Identity{Kind: "system", Name: actor.ID})
		api := catalogapi.New(ctx, eng, db, policy)
		t.Cleanup(api.Wait)
		timeline, err := api.ListDeploymentEvents(reader, &pb.ListDeploymentEventsRequest{PlanId: string(p.ID)})
		mustWatch(t, err)
		chain := timeline.GetEvents()
		if len(chain) != 4 || chain[3].GetType() != string(event.ReconcileFailed) || chain[3].GetMetadata()["reason"] != "plan_expired" ||
			chain[3].GetAggregateId() != string(p.ID) || chain[3].GetPrincipal().GetId() != actor.ID || len(fake.applied) != 0 {
			t.Fatalf("expired incident = %+v, target writes = %d", chain, len(fake.applied))
		}
	})
	fake.fp = rollout.Fingerprint{Value: d.String()}
	fake.observeErr = errors.New("provider temporarily unavailable")
	if o := tick(); !errors.Is(o.Err, engine.ErrTargetUnavailable) {
		t.Fatalf("unavailable observation = %+v", o)
	}
	fake.observeErr = nil
	if o := tick(); o.Err != nil || o.Outcome.Drift {
		t.Fatalf("restored outcome = %+v", o)
	}
	fake.fp = rollout.Fingerprint{Value: "driver-private-marker"}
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

	spec.CatalogMode = config.CatalogReconcile
	w, err = NewWatcher(ctx, nil, t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
	mustWatch(t, err)
	if o := tick(); o.Err == nil || len(fake.applied) != 0 {
		t.Fatalf("read-only principal attempted repair: %+v", o)
	}
	role := security.Role{Name: "repair"}
	for _, perm := range []security.Permission{security.PermPlan, security.PermApply, security.PermPromote} {
		role.Grants = append(role.Grants, security.Grant{Perm: perm, Scope: security.Scope{Env: "prod", TargetRef: target}})
	}
	policy.DefineRole(role)
	policy.Bind("system:gitops:catalog", role.Name)
	if o := tick(); o.Err != nil {
		t.Fatalf("authorized repair: %+v", o)
	}
	if len(fake.applied) != 1 || fake.fp.Value != d.String() {
		t.Fatalf("repair wrote %d times, live fingerprint %q", len(fake.applied), fake.fp.Value)
	}
	w, err = NewWatcher(ctx, nil, t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
	mustWatch(t, err)
	if o := tick(); o.Err != nil || o.Outcome.Drift || len(fake.applied) != 1 {
		t.Fatalf("restarted watcher repeated repair: %+v, writes %d", o, len(fake.applied))
	}
	chain, err := db.Events().ForCorrelation(ctx, events[3].ID, port.Page{})
	mustWatch(t, err)
	started, completed := 0, 0
	for _, e := range chain {
		if e.Type == event.ReconcileStarted {
			started++
		}
		if e.Type == event.ReconcileDone {
			completed++
			if e.Principal.ID != "gitops:catalog" || e.Principal.Type != identity.PrincipalSystem {
				t.Fatalf("repair attributed to %+v", e.Principal)
			}
		}
	}
	if started != 1 || completed != 1 {
		t.Fatalf("incident contains %d started and %d completed reconcile events", started, completed)
	}

	reader := catalogapi.WithCaller(ctx, rollout.Identity{Kind: "system", Name: "gitops:catalog"})
	api := catalogapi.New(ctx, eng, db, policy)
	t.Cleanup(api.Wait)
	history, err := api.ListDeployments(reader, &pb.ListDeploymentsRequest{EnvironmentId: string(env.ID)})
	mustWatch(t, err)
	if len(history.GetDeployments()) != 1 {
		t.Fatalf("repair history = %v", history.GetDeployments())
	}
	listed := history.GetDeployments()[0]
	fetched, err := api.GetDeployment(reader, &pb.GetDeploymentRequest{Id: listed.GetId()})
	mustWatch(t, err)
	for _, d := range []*pb.Deployment{listed, fetched} {
		if d.GetTrigger().GetType() != pb.TriggerType_TRIGGER_TYPE_GIT || d.GetActor().GetId() != "gitops:catalog" {
			t.Fatalf("repair was not attributed to Git: %v", d)
		}
	}

	spec.CatalogMarkerOnly = true
	w, err = NewWatcher(ctx, nil, t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
	mustWatch(t, err)
	fake.fp = rollout.Fingerprint{Value: "new marker outside the deployment"}
	if o := tick(); o.Err != nil || !o.Outcome.Drift || len(fake.applied) != 2 || fake.fp.Value != d.String() {
		t.Fatalf("marker-only watch did not repair the marker under the scoped plan: %+v, writes %d, fingerprint %s", o, len(fake.applied), fake.fp.Value)
	}
	latest, err := db.Events().LatestForAggregate(ctx, event.AggregateEnvironment, string(env.ID))
	mustWatch(t, err)
	if latest.Type != event.DriftDetected || !bytes.Contains(latest.Payload, []byte(`"markerOnly":true`)) {
		t.Fatalf("drift incident did not record marker-only detection: %+v", latest)
	}
	if o := tick(); o.Err != nil || o.Outcome.Drift || len(fake.applied) != 2 {
		t.Fatalf("marker-only watch repeated the repair: %+v, writes %d", o, len(fake.applied))
	}

	userPayload := []byte("a newer candidate from an operator")
	userDigest := digest.Of(userPayload)
	mustWatch(t, os.WriteFile(filepath.Join(staging, string(p.ID), "pending"), userPayload, 0600))
	userArtifact, err := cat.RegisterArtifact(ctx, by, artifact.Artifact{
		ProjectID: p.ID, Kind: artifact.KindFile, Digest: userDigest, Locator: "file:pending", Size: int64(len(userPayload)),
	})
	mustWatch(t, err)
	userRelease, err := cat.CreateRelease(ctx, by, release.Release{
		ProjectID: p.ID, Version: "1.1.0", Source: rel.Source,
		Artifacts: []release.Artifact{{ArtifactID: userArtifact.ID, Role: "app"}},
	})
	mustWatch(t, err)
	svc := deploy.New(eng, db)
	userPlan, err := svc.PlanDeployment(ctx, deploy.PlanCommand{
		EnvironmentID: env.ID, ReleaseID: userRelease.ID, Actor: by, Strategy: deployment.StrategyRolling, Lifetime: time.Hour,
	}, nil)
	mustWatch(t, err)
	user := rollout.Identity{Kind: string(by.Type), Name: by.ID}
	pending, err := svc.ApplyStoredPlan(ctx, userPlan.ID, user, func(config.Target) error { return nil })
	mustWatch(t, err)
	if pending.Phase != rollout.PhaseVerifying {
		t.Fatalf("operator deployment phase = %v", pending.Phase)
	}
	if o := tick(); o.Err != nil || len(fake.applied) != 3 || fake.fp.Value != userDigest.String() {
		t.Fatalf("watch replaced a deployment awaiting verification: %+v, writes %d, fingerprint %s", o, len(fake.applied), fake.fp.Value)
	}

	t.Run("restore a distinct baseline once across restart", func(t *testing.T) {
		accepted, err := eng.PromoteAdmitted(ctx, userPlan.ID, user, "establish a baseline")
		mustWatch(t, err)
		if accepted.Phase != rollout.PhasePromoted {
			t.Fatalf("baseline phase = %s", accepted.Phase)
		}
		spec.CatalogMarkerOnly = false
		spec.URL = makeRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q,"automaticRollback":true}`, rel.ID))
		restart := func() {
			t.Helper()
			eng = engine.New(db, reg)
			w, err = NewWatcher(ctx, nil, t.TempDir(), []RepoSpec{spec}, WithCatalogDrift(deploy.New(eng, db), policy))
			mustWatch(t, err)
		}
		restart()
		if o := tick(); o.Err == nil || !o.Outcome.Drift || len(fake.applied) != 3 {
			t.Fatalf("watch without rollback permission reached deployment: %+v, writes %d", o, len(fake.applied))
		}
		policy.DefineRole(security.Role{Name: "rollback", Grants: []security.Grant{{
			Perm: security.PermRollback, Scope: security.Scope{Env: "prod", TargetRef: target},
		}}})
		policy.Bind("system:gitops:catalog", "rollback")
		fake.unhealthyChecksum = d.String()
		outcome := tick()
		r := outcome.Outcome.Rollout
		if r == nil || len(fake.applied) != 4 {
			t.Fatalf("automatic rollback candidate = %+v, writes %d", outcome, len(fake.applied))
		}
		reviewed, err := db.Plans().Get(ctx, identity.PlanID(r.ID))
		mustWatch(t, err)
		if !reviewed.Rollback.Automatic || reviewed.Rollback.ToRelease != userRelease.ID {
			t.Fatalf("stored rollback review = %+v", reviewed.Rollback)
		}
		// The driver now observes the candidate's bytes, but it has not passed verification.
		tick()
		unverified, err := db.Events().LatestForAggregate(ctx, event.AggregateEnvironment, string(env.ID))
		mustWatch(t, err)
		if unverified.Type != event.DriftDetected {
			t.Fatalf("watch closed the incident before verification: %s", unverified.Type)
		}
		policy.Bind("system:rolling-rollback", "rollback")
		api := catalogapi.New(ctx, eng, db, policy)
		defer api.Wait()
		api.RecoverAutomaticRollbacks(ctx)
		restored, err := eng.Status(ctx, r.ID)
		mustWatch(t, err)
		if restored.Phase != rollout.PhaseRolledBack || fake.fp.Value != userDigest.String() || len(fake.applied) != 5 {
			t.Fatalf("restore phase = %s, live fingerprint = %q, writes = %d", restored.Phase, fake.fp.Value, len(fake.applied))
		}
		restart()
		for i := range 2 {
			if i == 1 {
				fake.fp = rollout.Fingerprint{Value: "new external drift after rollback"}
			}
			if o := tick(); o.Err != nil || !o.Outcome.Drift || len(fake.applied) != 5 {
				t.Fatalf("restarted watch repeated failed intent: %+v, writes %d", o, len(fake.applied))
			}
		}
		last, err := db.Events().LatestForAggregate(ctx, event.AggregatePlan, r.ID)
		mustWatch(t, err)
		if last.Type != event.ReconcileFailed {
			t.Fatalf("reconcile outcome = %s", last.Type)
		}

		desired := fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q}`, userRelease.ID)
		mustWatch(t, os.WriteFile(filepath.Join(spec.URL, "rollops.yaml"), []byte(desired), 0600))
		gitRun(t, spec.URL, "commit", "-am", "Declare the restored release")
		if o := tick(); o.Err != nil || len(fake.applied) != 6 || fake.fp.Value != userDigest.String() {
			t.Fatalf("watch could not repair the newly declared release: %+v, writes %d", o, len(fake.applied))
		}
		t.Run("repair the same drift before a healthy tick", func(t *testing.T) {
			const drift = "repeatable external change"
			writes := len(fake.applied)
			fake.fp = rollout.Fingerprint{Value: drift}
			first := tick()
			if first.Err != nil || first.Outcome.Rollout == nil || first.Outcome.Rollout.Phase != rollout.PhasePromoted {
				t.Fatalf("first repair = %+v", first)
			}
			fake.fp = rollout.Fingerprint{Value: drift}
			recurrence := tick()
			if recurrence.Err != nil || recurrence.Outcome.Rollout == nil || recurrence.Outcome.Rollout.Phase != rollout.PhasePromoted {
				t.Fatalf("repeated drift was not repaired: %+v", recurrence)
			}
			if recurrence.Outcome.Rollout.ID == first.Outcome.Rollout.ID || len(fake.applied) != writes+2 {
				t.Fatalf("recurrence used rollout %s after %s with %d new writes",
					recurrence.Outcome.Rollout.ID, first.Outcome.Rollout.ID, len(fake.applied)-writes)
			}
			if outcome := tick(); outcome.Err != nil || outcome.Outcome.Drift || len(fake.applied) != writes+2 {
				t.Fatalf("healthy target was repaired again: %+v, writes %d", outcome, len(fake.applied)-writes)
			}
		})
	})
}

func mustWatch(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadDesiredReleaseExample(t *testing.T) {
	desired, err := loadDesiredRelease("../../examples/v1", "desired-release.example.json")
	mustWatch(t, err)
	if desired.Strategy != "rolling" {
		t.Fatalf("example strategy = %q, want rolling", desired.Strategy)
	}
}

const declaredBlock = `{"version":"0.31.0","source":{"provider":"git","repository":"https://github.com/Nox-HQ/nox-intelligence",` +
	`"revision":"b34b57205ffdc577f1bf8e47ff99bbf77764d28c"},"artifacts":[{"role":"app","kind":"oci-image",` +
	`"locator":"ghcr.io/klarlabs-studio/noxintel@sha256:0c96be47dfb2eab00591ffaa079c469ab09803f73e357aec9a42802909e232b5"}]}`

const declaredOnly = `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","release":` + declaredBlock + `}`

func TestLoadDeclaredDesiredReleaseExample(t *testing.T) {
	desired, err := loadDesiredRelease("../../examples/v1", "desired-release-declared.example.json")
	if err != nil {
		t.Fatalf("declared example does not load: %v", err)
	}
	if desired.ReleaseID != "" || desired.Release == nil || desired.Release.Version != "2.0.0" || desired.ImagePolicy == nil {
		t.Fatalf("declared example = %+v", desired)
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
		{name: "explicit rolling", file: document[:len(document)-1] + `,"strategy":"rolling"}`, valid: true},
		{name: "explicit canary", file: document[:len(document)-1] + `,"strategy":"canary"}`, valid: true},
		{name: "unavailable strategy", file: document[:len(document)-1] + `,"strategy":"recreate"}`},
		{name: "arbitrary target", file: document[:len(document)-1] + `,"target":"prod"}`},
		{name: "second document", file: document + document},
		{name: "mutable release", file: `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":"latest"}`},
		{name: "neither release ID nor release", file: `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease"}`},
		{name: "declared release", file: declaredOnly, valid: true},
		{name: "declared release and ID", file: document[:len(document)-1] + `,"release":` + declaredBlock + `}`, valid: true},
		{name: "unpinned declared release", file: strings.Replace(declaredOnly, "@sha256:", ":latest@sha:", 1)},
		{name: "unknown declared field", file: strings.Replace(declaredOnly, `"version"`, `"digest":"x","version"`, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWatch(t, os.WriteFile(filepath.Join(dir, "rollops.json"), []byte(tt.file), 0600))
			got, err := loadDesiredRelease(dir, "rollops.json")
			if tt.valid && (err != nil || got.ReleaseID != id && got.Release == nil) {
				t.Fatalf("release = %+v, error = %v", got, err)
			}
			if !tt.valid && err == nil {
				t.Fatalf("invalid declaration selected %+v", got)
			}
		})
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	mustWatch(t, os.WriteFile(outside, []byte(document), 0600))
	mustWatch(t, os.Symlink(outside, filepath.Join(dir, "rollops.json")))
	if id, err := loadDesiredRelease(dir, "rollops.json"); err == nil {
		t.Fatalf("checkout symlink selected %+v from outside the repository", id)
	}
}
