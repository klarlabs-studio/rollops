package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/app/catalog"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/artifact"
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/domain/plan"
	"go.klarlabs.de/rollops/internal/domain/policy"
	"go.klarlabs.de/rollops/internal/domain/project"
	"go.klarlabs.de/rollops/internal/domain/provenance"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/domain/value"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
)

func TestPlanRetirementUsesTheStoredDeploymentAndPolicy(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "rollops.db")
	db, err := sqlite.Open(dbPath)
	must(err)
	t.Cleanup(func() { _ = db.Close() })
	clusterFile := filepath.Join(dir, "clusters.yaml")
	writeRegistry := func(namespaceUID string) {
		t.Helper()
		registry := "clusters:\n  - name: prod\n    context: reviewed-test\n    namespaceUIDs:\n      shop: " + namespaceUID + "\n"
		must(os.WriteFile(clusterFile, []byte(registry), 0o600))
	}
	writeRegistry("namespace-uid")
	t.Setenv(config.ClusterRegistryEnv, clusterFile)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	commands := filepath.Join(dir, "commands")
	t.Setenv("ROLLOPS_TEST_KUBECTL_COMMANDS", commands)
	t.Setenv("ROLLOPS_TEST_KUBECTL_VERSION", "42")
	t.Setenv("ROLLOPS_TEST_RETIREMENT_PENDING", "")
	t.Setenv("ROLLOPS_TEST_RETIRED_FILE", filepath.Join(dir, "retired"))
	const ref = "shop/prod/app"
	owner := digest.Of([]byte("rollops.release.owner.v1\x00" + ref + "\x00shop\x00deployment/app"))
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> "$ROLLOPS_TEST_KUBECTL_COMMANDS"
case "$*" in
  *"get namespace shop"*) printf namespace-uid ;;
  *"get deployments app"*)
    if test -f "$ROLLOPS_TEST_RETIRED_FILE"; then
      if test -n "$ROLLOPS_TEST_RETIREMENT_PENDING"; then
        printf '{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"app","namespace":"shop","uid":"workload-uid","resourceVersion":"44","deletionTimestamp":"2026-12-06T00:00:00Z","annotations":{"rollops.klarlabs.de/owner":"%[1]s"}}}\n'
      fi
      exit 0
    fi
    printf '{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"app","namespace":"shop","uid":"workload-uid","resourceVersion":"%%s","annotations":{"rollops.klarlabs.de/owner":"%[1]s"}}}\n' "$ROLLOPS_TEST_KUBECTL_VERSION" ;;
  *"delete --raw /apis/apps/v1/namespaces/shop/deployments/app -f -"*)
    test -f "$ROLLOPS_TEST_RETIRED_FILE" && exit 99
    cat > "$ROLLOPS_TEST_RETIRED_FILE"
    exit 1 ;;
  *) exit 99 ;;
esac
`, strings.TrimPrefix(owner.String(), "sha256:"))
	must(os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o700))
	cat := catalog.New(db)
	actor := identity.Principal{ID: "author", Type: identity.PrincipalHuman}
	p, err := cat.CreateProject(ctx, actor, project.Project{Name: "shop"})
	must(err)
	env, err := cat.CreateEnvironment(ctx, actor, environment.Environment{
		ProjectID: p.ID, Name: "prod", Kind: environment.KindProduction,
		Targets: []environment.TargetBinding{{Name: "app", Driver: "kubernetes", Config: map[string]value.Ref{
			"ref": value.Literal(ref), "namespace": value.Literal("shop"), "resource": value.Literal("deployment/app"), "cluster": value.Literal("prod"),
		}}},
	})
	must(err)
	manifest := []byte(`apiVersion: apps/v1
kind: Deployment
metadata: {name: app}
spec:
  template:
    spec:
      containers:
      - image: example.test/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
`)
	pin := digest.Of(manifest)
	a, err := cat.RegisterArtifact(ctx, actor, artifact.Artifact{
		ProjectID: p.ID, Kind: artifact.KindManifestBundle, Digest: pin, Locator: "file:bundle.yaml", Size: int64(len(manifest)),
	})
	must(err)
	rel, err := cat.CreateRelease(ctx, actor, release.Release{
		ProjectID: p.ID, Version: "1.0.0",
		Source:    provenance.SourceRevision{Provider: "git", Repository: "https://example.test/shop", Revision: strings.Repeat("a", 40)},
		Artifacts: []release.Artifact{{ArtifactID: a.ID, Role: "app"}},
	})
	must(err)
	eng := engine.New(db, target.Builtin(), engine.WithGuardrails(&security.Guardrails{Freeze: security.NewFreeze()}))
	svc := New(eng, db)
	prior, err := plan.New(svc.ids, svc.clock, actor, time.Hour, plan.DeploymentPlan{
		ProjectID: p.ID, EnvironmentID: env.ID, ReleaseID: rel.ID, BaseRevision: env.Revision,
		Strategy: deployment.StrategyRolling, Policy: policy.Decision{Allowed: true, Risk: policy.RiskAssessment{Level: policy.RiskLow}},
		Operations: []plan.PlannedOperation{{
			ID: "apply", Target: "app", Kind: plan.OperationApply, Summary: "Deploy bundle",
			Diff: plan.Diff{Changes: []plan.Change{{Path: manifestChecksumPath, To: pin.String()}}},
		}},
	})
	must(err)
	must(db.Plans().Create(ctx, prior))
	active := rollout.Rollout{ID: string(prior.ID), Phase: rollout.PhasePromoted, Strategy: rollout.StrategyRolling, TargetRef: ref,
		CreatedAt: prior.CreatedAt, Desired: rollout.Manifest{
			Kind: "kubernetes", ManifestArtifact: true, Checksum: pin.String(), Rendered: manifest,
			Spec: []byte(`{"cluster":"prod","clusterNamespaceUID":"namespace-uid","namespace":"shop","releaseManifest":true,"resource":"deployment/app"}`),
		},
	}
	must(db.SaveRollout(ctx, active))
	id, err := identity.DeploymentIDForPlan(prior.ID)
	must(err)
	cmd := RetirementCommand{DeploymentID: id, Actor: actor, Lifetime: time.Hour}
	denied := errors.New("outside the target scope")
	if _, err := svc.PlanRetirement(ctx, cmd, func(config.Target) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("denied plan returned %v", err)
	}
	if _, err := os.Stat(commands); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("denied plan contacted Kubernetes: %v", err)
	}
	authorize := func(scoped config.Target) error {
		if scoped.Ref != ref || scoped.Env != "prod" {
			return fmt.Errorf("authorization got scope %s/%s", scoped.Env, scoped.Ref)
		}
		return nil
	}
	preview, err := svc.PlanRetirement(ctx, cmd, authorize)
	must(err)
	stored, err := db.Plans().Get(ctx, preview.ID)
	must(err)
	must(stored.VerifyHash())
	if stored.Strategy != deployment.StrategyDirect || stored.Policy.Satisfied() || len(stored.Operations) != 1 ||
		stored.Operations[0].Kind != plan.OperationRetire || stored.ReleaseID != rel.ID {
		t.Fatalf("unexpected stored plan: %+v", stored)
	}
	changes := stored.Operations[0].Diff.Changes
	if len(changes) != 3 || changes[0].From != string(id) || changes[1].From != pin.String() || !strings.Contains(changes[2].From, "workload-uid") {
		t.Fatalf("unbound reviewed inventory: %+v", changes)
	}
	created, err := db.Events().LatestForAggregate(ctx, event.AggregatePlan, string(stored.ID))
	must(err)
	if created.Type != event.DeploymentPlanCreated {
		t.Fatalf("unexpected plan event: %+v", created)
	}
	admission := RetirementAdmission{PlanID: stored.ID, Hash: stored.Hash, Actor: actor}
	if _, err := svc.AdmitRetirement(ctx, admission, authorize); !errors.Is(err, ErrPolicyRefused) {
		t.Fatalf("unapproved retirement admission returned %v", err)
	}
	reviewer := identity.Principal{ID: "reviewer", Type: identity.PrincipalHuman}
	approval, err := svc.RecordApproval(ctx, ApprovalCommand{
		PlanID: stored.ID, Hash: stored.Hash, Actor: reviewer, Decision: policy.ApprovalGranted,
	}, authorize)
	must(err)
	must(stored.Policy.SatisfiedBy(planSubject(stored), []policy.Approval{approval}, time.Now()))
	if _, err := svc.ApplyStoredPlan(ctx, stored.ID, rollout.Identity{Kind: "human", Name: "author"}, authorize); !errors.Is(err, ErrUnsupportedPlan) {
		t.Fatalf("ordinary apply accepted retirement: %v", err)
	}
	writeRegistry("replacement-namespace-uid")
	if _, err := svc.PlanRetirement(ctx, cmd, authorize); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("changed namespace identity returned %v", err)
	}
	writeRegistry("namespace-uid")
	log, err := os.ReadFile(commands)
	must(err)
	if strings.Count(string(log), "get ") != 2 || strings.Contains(string(log), "delete") {
		t.Fatalf("unexpected live calls: %s", log)
	}
	if err := eng.WithTargetLease(ctx, ref, func() error {
		_, err := svc.PlanRetirement(ctx, cmd, authorize)
		return err
	}); !errors.Is(err, engine.ErrTargetBusy) {
		t.Fatalf("held lease did not block review: %v", err)
	}
	wrongHash := admission
	wrongHash.Hash = prior.Hash
	if _, err := svc.AdmitRetirement(ctx, wrongHash, authorize); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("retirement with the wrong plan hash returned %v", err)
	}
	operator := rollout.Identity{Kind: "human", Name: actor.ID}
	_, _, err = eng.Freeze(ctx, true, operator, "test freeze")
	must(err)
	if _, err := svc.AdmitRetirement(ctx, admission, authorize); !errors.Is(err, security.ErrFrozen) {
		t.Fatalf("retirement during a freeze returned %v", err)
	}
	_, _, err = eng.Freeze(ctx, false, operator, "")
	must(err)
	t.Setenv("ROLLOPS_TEST_KUBECTL_VERSION", "43")
	if _, err := svc.AdmitRetirement(ctx, admission, authorize); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("retirement with a changed resource version returned %v", err)
	}
	must(eng.CheckTargetDeployable(ctx, ref))
	t.Setenv("ROLLOPS_TEST_KUBECTL_VERSION", "42")
	admitted, err := svc.AdmitRetirement(ctx, admission, authorize)
	must(err)
	if admitted.PlanID != stored.ID || admitted.PreviousPlanID != prior.ID || admitted.Hash != stored.Hash || admitted.AdmittedAt.IsZero() {
		t.Fatalf("unexpected retirement intent: %+v", admitted)
	}
	admittedEvent, err := db.Events().LatestForAggregate(ctx, event.AggregatePlan, string(stored.ID))
	must(err)
	if admittedEvent.Type != event.DeploymentOperationStarted || admittedEvent.Metadata["operation"] != string(plan.OperationRetire) {
		t.Fatalf("unexpected retirement event: %+v", admittedEvent)
	}
	replayed, err := svc.AdmitRetirement(ctx, admission, authorize)
	must(err)
	if replayed != admitted {
		t.Fatalf("retirement replay returned %+v, want %+v", replayed, admitted)
	}
	if _, err := svc.AdmitRetirement(ctx, admission, func(config.Target) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("retirement replay skipped authorization: %v", err)
	}
	if _, err := svc.RecordApproval(ctx, ApprovalCommand{
		PlanID: stored.ID, Hash: stored.Hash, Actor: identity.Principal{ID: "second-reviewer", Type: identity.PrincipalHuman},
		Decision: policy.ApprovalDenied, Reason: "workload still needed",
	}, authorize); !errors.Is(err, ErrApprovalClosed) {
		t.Fatalf("new approval after retirement admission returned %v", err)
	}
	afterReplay, err := db.Events().LatestForAggregate(ctx, event.AggregatePlan, string(stored.ID))
	must(err)
	if afterReplay.ID != admittedEvent.ID {
		t.Fatalf("retirement replay duplicated the audit event: %+v", afterReplay)
	}
	if _, err := svc.PlanRetirement(context.Background(), RetirementCommand{DeploymentID: id}, authorize); !errors.Is(err, identity.ErrInvalidPrincipal) {
		t.Fatalf("unauthenticated retirement returned %v", err)
	}
	log, err = os.ReadFile(commands)
	must(err)
	if got := strings.Count(string(log), "get "); got != 6 || strings.Contains(string(log), "delete") {
		t.Fatalf("admission unexpectedly contacted or changed the target: %s", log)
	}

	t.Setenv("ROLLOPS_TEST_KUBECTL_VERSION", "43")
	if _, err := svc.ExecuteRetirement(ctx, admission, authorize); !errors.Is(err, engine.ErrDeploymentState) {
		t.Fatalf("changed inventory used its original approval: %v", err)
	}
	if _, err := svc.PlanRetirement(ctx, cmd, authorize); !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("replacement review without the predecessor returned %v", err)
	}
	replacement := cmd
	replacement.Supersedes = stored.ID
	next, err := svc.PlanRetirement(ctx, replacement, authorize)
	must(err)
	if next.ID == stored.ID || next.Hash == stored.Hash {
		t.Fatalf("replacement reused the original approval subject: %+v", next)
	}
	nextAdmission := RetirementAdmission{PlanID: next.ID, Hash: next.Hash, Actor: actor}
	if _, err := svc.ExecuteRetirement(ctx, nextAdmission, authorize); !errors.Is(err, ErrPolicyRefused) {
		t.Fatalf("replacement inherited the original approval: %v", err)
	}
	_, err = svc.RecordApproval(ctx, ApprovalCommand{
		PlanID: next.ID, Hash: next.Hash, Actor: reviewer, Decision: policy.ApprovalGranted,
	}, authorize)
	must(err)
	nextIntent, err := svc.AdmitRetirement(ctx, nextAdmission, authorize)
	must(err)
	if nextIntent.Supersedes != admitted.PlanID {
		t.Fatalf("replacement did not record its predecessor: %+v", nextIntent)
	}
	if _, err := svc.ExecuteRetirement(ctx, admission, authorize); !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("superseded plan could execute: %v", err)
	}
	if err := eng.CheckTargetDeployable(ctx, ref); !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("replacement released the deployment fence: %v", err)
	}
	admission, admitted, stored = nextAdmission, nextIntent, next

	// A started retirement may already have deleted part of the workload. A
	// relinquishment ("leave it running as it is") must not take it over and
	// record the fence complete over a half-deleted target: the person
	// finishes or renews the retirement first (#417).
	takeOver := cmd
	takeOver.Supersedes = stored.ID
	if _, err := svc.PlanRelinquishment(ctx, takeOver, authorize); !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("a relinquishment superseding a pending retirement returned %v", err)
	}
	if _, err := svc.PlanRelinquishment(ctx, cmd, authorize); !errors.Is(err, engine.ErrTargetRetired) {
		t.Fatalf("a relinquishment beside a pending retirement returned %v", err)
	}

	t.Setenv("ROLLOPS_TEST_RETIREMENT_PENDING", "true")
	if _, err := svc.ExecuteRetirement(ctx, admission, authorize); !errors.Is(err, engine.ErrTargetUnavailable) {
		t.Fatalf("retirement with a pending resource returned %v", err)
	}
	pending, err := db.Retirements().Active(ctx, ref)
	must(err)
	if pending != admitted {
		t.Fatalf("pending retirement changed its admission: %+v", pending)
	}
	must(db.Close())
	db, err = sqlite.Open(dbPath)
	must(err)
	eng = engine.New(db, target.Builtin())
	svc = New(eng, db)
	if _, err := svc.ExecuteRetirement(ctx, admission, authorize); !errors.Is(err, engine.ErrTargetUnavailable) {
		t.Fatalf("reopened retirement with a pending resource returned %v", err)
	}
	t.Setenv("ROLLOPS_TEST_RETIREMENT_PENDING", "")
	finished, err := svc.ExecuteRetirement(ctx, admission, authorize)
	must(err)
	if finished.PlanID != admitted.PlanID || finished.CompletedAt.IsZero() {
		t.Fatalf("retirement did not finish: %+v", finished)
	}
	completedEvent, err := db.Events().LatestForAggregate(ctx, event.AggregatePlan, string(stored.ID))
	must(err)
	if completedEvent.Type != event.DeploymentOperationCompleted || completedEvent.Metadata["operation"] != string(plan.OperationRetire) {
		t.Fatalf("unexpected completion event: %+v", completedEvent)
	}
	finishedReplay, err := svc.ExecuteRetirement(ctx, admission, authorize)
	must(err)
	if finishedReplay != finished {
		t.Fatalf("completed retry changed the receipt: %+v", finishedReplay)
	}
	log, err = os.ReadFile(commands)
	must(err)
	if got := strings.Count(string(log), "delete --raw"); got != 1 {
		t.Fatalf("expected one deletion, calls were %s", log)
	}
	newer := active
	newer.ID = "newer-deployment"
	newer.CreatedAt = active.CreatedAt.Add(time.Minute)
	must(db.SaveRollout(ctx, newer))
	if _, err := svc.PlanRetirement(ctx, cmd, authorize); !errors.Is(err, plan.ErrPlanStale) {
		t.Fatalf("superseded deployment returned %v", err)
	}

}
