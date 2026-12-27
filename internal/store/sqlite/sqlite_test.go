package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "rollops.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func sampleRollout(id string, phase rollout.Phase) rollout.Rollout {
	ts := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	return rollout.Rollout{
		ID:         id,
		TargetRef:  "petmed/prod/api",
		Phase:      phase,
		Strategy:   rollout.StrategyCanary,
		Desired:    rollout.Manifest{Kind: "ssh", Spec: []byte(`{"host":"x"}`), Checksum: "sha:abc"},
		RiskScore:  0.42,
		Initiator:  rollout.Identity{Kind: "agent", Name: "nomi"},
		StepIndex:  2,
		StepTotal:  3,
		StepWeight: 50,
		CreatedAt:  ts,
		UpdatedAt:  ts,
	}
}

// TestSaveLoadRollout_RenderedRoundTrip proves a referenced source's captured
// Rendered bytes survive JSON persistence of the desired manifest, so a rollback
// loaded from the store restores exactly what was deployed.
func TestSaveLoadRollout_RenderedRoundTrip(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	in := sampleRollout("r-rendered", rollout.PhaseDeploying)
	in.Desired = rollout.Manifest{
		Kind:     "kubernetes",
		Spec:     []byte(`{"manifestFrom":{"kustomize":"overlays/prod"}}`),
		Checksum: "sha:rendered",
		Rendered: []byte("kind: Deployment\nmetadata: {name: api}\n"),
	}
	if err := db.SaveRollout(ctx, in); err != nil {
		t.Fatalf("SaveRollout: %v", err)
	}
	got, err := db.LoadRollout(ctx, "r-rendered")
	if err != nil {
		t.Fatalf("LoadRollout: %v", err)
	}
	if string(got.Desired.Rendered) != string(in.Desired.Rendered) {
		t.Errorf("Rendered round-trip = %q, want %q", got.Desired.Rendered, in.Desired.Rendered)
	}
}

func TestOpen_Idempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r.db")
	db1, err := Open(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	_ = db1.Close()
	db2, err := Open(path) // re-run migrations on existing db
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	_ = db2.Close()
}

func TestStore_Interface(t *testing.T) {
	var _ store.Store = openTemp(t) // compile-time: *Store satisfies store.Store
}

func TestSaveLoadRollout_RoundTrip(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	in := sampleRollout("r1", rollout.PhaseDeploying)
	in.Note = "database rollback: succeeded"
	in.DeliveryTraffic = []byte(`{"provider":"gateway"}`)
	in.DeliveryFlag = []byte(`{"flag":"api"}`)
	in.Analysis = []byte(`{"provider":"prometheus","condition":"errorRate < 0.05"}`)
	if err := db.SaveRollout(ctx, in); err != nil {
		t.Fatalf("SaveRollout: %v", err)
	}
	got, err := db.LoadRollout(ctx, "r1")
	if err != nil {
		t.Fatalf("LoadRollout: %v", err)
	}
	if got.ID != in.ID || got.TargetRef != in.TargetRef || got.Phase != in.Phase {
		t.Errorf("core fields mismatch: %+v", got)
	}
	if got.Strategy != in.Strategy || got.RiskScore != in.RiskScore {
		t.Errorf("strategy/score mismatch: %+v", got)
	}
	if got.StepIndex != 2 || got.StepTotal != 3 || got.StepWeight != 50 {
		t.Errorf("step progress mismatch: %+v", got)
	}
	if got.Initiator.Kind != in.Initiator.Kind || got.Initiator.Name != in.Initiator.Name {
		t.Errorf("initiator = %+v want %+v", got.Initiator, in.Initiator)
	}
	if got.Desired.Kind != "ssh" || string(got.Desired.Spec) != `{"host":"x"}` || got.Desired.Checksum != "sha:abc" {
		t.Errorf("manifest mismatch: %+v", got.Desired)
	}
	if !got.CreatedAt.Equal(in.CreatedAt) {
		t.Errorf("createdAt = %v want %v", got.CreatedAt, in.CreatedAt)
	}
	if got.Note != "database rollback: succeeded" {
		t.Errorf("note = %q, want it persisted on the row", got.Note)
	}
	if string(got.DeliveryTraffic) != string(in.DeliveryTraffic) || string(got.DeliveryFlag) != string(in.DeliveryFlag) {
		t.Errorf("delivery descriptors not round-tripped: traffic=%q flag=%q", got.DeliveryTraffic, got.DeliveryFlag)
	}
	if string(got.Analysis) != string(in.Analysis) {
		t.Errorf("analysis = %q, want %q round-tripped", got.Analysis, in.Analysis)
	}
}

func TestSaveLoadRollout_StepperSnapRoundTrip(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	in := sampleRollout("r-stepper", rollout.PhaseDeploying)
	in.StepperSnap = []byte(`{"plan":{"strategy":"canary"},"entered_at":"2026-06-08T12:00:00Z"}`)
	if err := db.SaveRollout(ctx, in); err != nil {
		t.Fatalf("SaveRollout: %v", err)
	}
	got, err := db.LoadRollout(ctx, "r-stepper")
	if err != nil {
		t.Fatalf("LoadRollout: %v", err)
	}
	if string(got.StepperSnap) != string(in.StepperSnap) {
		t.Errorf("stepper snap = %q, want %q", got.StepperSnap, in.StepperSnap)
	}
}

// TestOpen_MigratesExistingDBForAnalysis proves the 0008 migration is
// re-runnable: a database opened before the analysis column existed (simulated
// by a second Open on the same file) upgrades cleanly and round-trips a rollout
// carrying an Analysis descriptor.
func TestOpen_MigratesExistingDBForAnalysis(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing.db")
	ctx := context.Background()

	db1, err := Open(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := db1.SaveRollout(ctx, sampleRollout("r0", rollout.PhaseDeploying)); err != nil {
		t.Fatalf("save before reopen: %v", err)
	}
	_ = db1.Close()

	db2, err := Open(path) // re-runs migrations (incl. 0008) on the existing db
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	in := sampleRollout("r1", rollout.PhaseVerifying)
	in.Analysis = []byte(`{"provider":"prometheus"}`)
	if err := db2.SaveRollout(ctx, in); err != nil {
		t.Fatalf("save after reopen: %v", err)
	}
	got, err := db2.LoadRollout(ctx, "r1")
	if err != nil {
		t.Fatalf("load after reopen: %v", err)
	}
	if string(got.Analysis) != string(in.Analysis) {
		t.Errorf("analysis after migration = %q, want %q", got.Analysis, in.Analysis)
	}
}

func TestOpen_MigratesExistingDBForSmokeTest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing.db")
	ctx := context.Background()

	db1, err := Open(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := db1.SaveRollout(ctx, sampleRollout("r0", rollout.PhaseDeploying)); err != nil {
		t.Fatalf("save before reopen: %v", err)
	}
	_ = db1.Close()

	db2, err := Open(path) // re-runs migrations (incl. 0009) on the existing db
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	// A row written before 0009 reads back with no captured smoke test, so the
	// len()==0 guard in the manual gate holds for pre-upgrade rollouts.
	old, err := db2.LoadRollout(ctx, "r0")
	if err != nil {
		t.Fatalf("load pre-migration row: %v", err)
	}
	if len(old.SmokeTest) != 0 {
		t.Errorf("pre-migration rollout SmokeTest = %q, want empty", old.SmokeTest)
	}

	in := sampleRollout("r1", rollout.PhaseVerifying)
	in.SmokeTest = []byte(`{"command":["./smoke.sh"],"expectExit":0}`)
	if err := db2.SaveRollout(ctx, in); err != nil {
		t.Fatalf("save after reopen: %v", err)
	}
	got, err := db2.LoadRollout(ctx, "r1")
	if err != nil {
		t.Fatalf("load after reopen: %v", err)
	}
	if string(got.SmokeTest) != string(in.SmokeTest) {
		t.Errorf("smoke test after migration = %q, want %q", got.SmokeTest, in.SmokeTest)
	}
}

func TestLoadRollout_NotFound(t *testing.T) {
	db := openTemp(t)
	_, err := db.LoadRollout(context.Background(), "nope")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got: %v", err)
	}
}

func TestSaveRollout_UpsertsAndRecordsHistory(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	if err := db.SaveRollout(ctx, sampleRollout("r1", rollout.PhaseValidating)); err != nil {
		t.Fatal(err)
	}
	next := sampleRollout("r1", rollout.PhaseDeploying)
	next.Note = "analysis passed"
	if err := db.SaveRollout(ctx, next); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadRollout(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != rollout.PhaseDeploying {
		t.Errorf("upsert: phase = %q want deploying", got.Phase)
	}
	hist, err := db.History(ctx, "petmed/prod/api")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("history len = %d want 2", len(hist))
	}
	if hist[0].Phase != rollout.PhaseDeploying { // newest first
		t.Errorf("history[0].phase = %q want deploying (newest first)", hist[0].Phase)
	}
	if hist[0].Note != "analysis passed" {
		t.Errorf("history[0].note = %q", hist[0].Note)
	}
}

func TestLease_AcquireRenewReleaseAndExpire(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "lease.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	ok, err := db.AcquireLease(ctx, "target:api", "a", time.Minute, now)
	if err != nil || !ok {
		t.Fatalf("first acquire ok=%v err=%v", ok, err)
	}
	ok, err = db.AcquireLease(ctx, "target:api", "b", time.Minute, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("different owner must not acquire unexpired lease")
	}
	ok, err = db.AcquireLease(ctx, "target:api", "a", time.Minute, now.Add(2*time.Second))
	if err != nil || !ok {
		t.Fatalf("same owner renew ok=%v err=%v", ok, err)
	}
	if err := db.ReleaseLease(ctx, "target:api", "b"); err != nil {
		t.Fatal(err)
	}
	ok, _ = db.AcquireLease(ctx, "target:api", "b", time.Minute, now.Add(3*time.Second))
	if ok {
		t.Fatal("non-owner release must not free lease")
	}
	if err := db.ReleaseLease(ctx, "target:api", "a"); err != nil {
		t.Fatal(err)
	}
	ok, _ = db.AcquireLease(ctx, "target:api", "b", time.Minute, now.Add(4*time.Second))
	if !ok {
		t.Fatal("owner release should free lease")
	}

	ok, _ = db.AcquireLease(ctx, "target:db", "a", time.Second, now)
	if !ok {
		t.Fatal("lease target:db")
	}
	ok, _ = db.AcquireLease(ctx, "target:db", "b", time.Minute, now.Add(2*time.Second))
	if !ok {
		t.Fatal("expired lease should be acquirable by another owner")
	}
}

func TestObservedState_RoundTrip(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	if _, err := db.ObservedState(ctx, "petmed/prod/api"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound before any observe, got: %v", err)
	}
	ts := rollout.TargetState{
		TargetRef:  "petmed/prod/api",
		Observed:   rollout.Fingerprint{Value: "fp1", Meta: map[string]string{"rev": "9"}},
		ObservedAt: time.Now().UTC(),
	}
	if err := db.SaveObservedState(ctx, ts); err != nil {
		t.Fatalf("SaveObservedState: %v", err)
	}
	fp, err := db.ObservedState(ctx, "petmed/prod/api")
	if err != nil {
		t.Fatalf("ObservedState: %v", err)
	}
	if fp.Value != "fp1" || fp.Meta["rev"] != "9" {
		t.Errorf("fingerprint mismatch: %+v", fp)
	}
	// upsert
	ts.Observed.Value = "fp2"
	if err := db.SaveObservedState(ctx, ts); err != nil {
		t.Fatal(err)
	}
	fp, _ = db.ObservedState(ctx, "petmed/prod/api")
	if fp.Value != "fp2" {
		t.Errorf("upsert observed: %q want fp2", fp.Value)
	}
}

// #353: the watch records the result of its check, not only a fingerprint,
// so the report says what the catalog's drift events say. A check that
// started earlier than the recorded one never replaces it: a slow poll must
// not overwrite a newer result.
func TestWatchObservations_KeepTheLatestStartedCheck(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	save := func(o rollout.WatchObservation) bool {
		t.Helper()
		saved, err := db.SaveWatchObservation(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	first := rollout.WatchObservation{TargetRef: "shop/prod/api", Drifted: true, PayloadCompared: true, Expected: "sha256:e", Observed: "sha256:o", StartedAt: t0.Add(500 * time.Millisecond)}
	if !save(first) {
		t.Fatal("first check not stored")
	}
	if save(rollout.WatchObservation{TargetRef: "shop/prod/api", Expected: "sha256:e", Observed: "sha256:e", StartedAt: t0}) {
		t.Error("a check that started earlier replaced a later one")
	}
	newer := rollout.WatchObservation{TargetRef: "shop/prod/api", Expected: "sha256:e", Observed: "sha256:e", StartedAt: t0.Add(time.Second)}
	if !save(newer) {
		t.Error("a check that started later was not stored")
	}
	save(rollout.WatchObservation{TargetRef: "blog/prod/site", Drifted: true, Expected: "sha256:x", Observed: "sha256:y", StartedAt: t0})
	got, err := db.WatchObservations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("WatchObservations = %+v, want two targets", got)
	}
	api := got["shop/prod/api"]
	if api.Drifted || api.PayloadCompared || api.Observed != "sha256:e" || !api.StartedAt.Equal(newer.StartedAt) {
		t.Errorf("shop/prod/api = %+v, want the newer check", api)
	}
	if blog := got["blog/prod/site"]; !blog.Drifted || blog.Observed != "sha256:y" {
		t.Errorf("blog/prod/site = %+v", blog)
	}
}

// #353: a rollout settles when it enters its current phase. Later saves of the
// same phase (checkpoints, notes) must not move that time, a phase entered
// again counts from its latest entry, and times are ordered by history
// sequence, not by their text.
func TestPhaseEnteredAt(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	save := func(id string, phase rollout.Phase, at time.Time) {
		t.Helper()
		r := rollout.Rollout{ID: id, TargetRef: "shop/prod/" + id, Phase: phase, CreatedAt: t0, UpdatedAt: at}
		if err := db.SaveRollout(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	save("a", rollout.PhaseDeploying, t0)
	save("a", rollout.PhasePromoted, t0.Add(time.Minute))
	save("a", rollout.PhasePromoted, t0.Add(time.Hour)) // a later save, same phase
	save("b", rollout.PhasePromoted, t0)
	save("b", rollout.PhaseRolledBack, t0.Add(time.Minute))
	save("b", rollout.PhasePromoted, t0.Add(2*time.Minute+500*time.Millisecond)) // promoted again
	save("b", rollout.PhasePromoted, t0.Add(3*time.Minute))

	// c and d share a target, and c's rows interleave with d's: only the
	// rollout asked about counts.
	share := func(id string, phase rollout.Phase, at time.Time) {
		t.Helper()
		r := rollout.Rollout{ID: id, TargetRef: "shop/prod/shared", Phase: phase, CreatedAt: t0, UpdatedAt: at}
		if err := db.SaveRollout(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	share("d", rollout.PhasePromoted, t0)
	share("c", rollout.PhaseDeploying, t0.Add(time.Minute))
	share("d", rollout.PhasePromoted, t0.Add(2*time.Minute)) // d saved again meanwhile
	share("c", rollout.PhasePromoted, t0.Add(3*time.Minute))
	share("d", rollout.PhasePromoted, t0.Add(4*time.Minute))

	latest, err := db.LatestRollouts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.PhaseEnteredAt(ctx, latest)
	if err != nil {
		t.Fatal(err)
	}
	if d := got["d"]; d.Phase != rollout.PhasePromoted || !d.Since.Equal(t0) {
		t.Errorf("d = %+v, want promoted since %s despite c's rows between", d, t0)
	}
	if _, asked := got["c"]; asked {
		t.Errorf("c is not its target's latest rollout and was not asked about: %+v", got)
	}
	if a := got["a"]; a.Phase != rollout.PhasePromoted || !a.Since.Equal(t0.Add(time.Minute)) {
		t.Errorf("a = %+v, want promoted since %s", a, t0.Add(time.Minute))
	}
	if b := got["b"]; b.Phase != rollout.PhasePromoted || !b.Since.Equal(t0.Add(2*time.Minute+500*time.Millisecond)) {
		t.Errorf("b = %+v, want promoted since its latest entry %s", b, t0.Add(2*time.Minute+500*time.Millisecond))
	}
}

// #353: the drift report reads one rollout per target, the latest by
// update, newest first, without reading every rollout ever made.
func TestLatestRollouts(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	for i, r := range []rollout.Rollout{
		{ID: "a1", TargetRef: "shop/prod/a", Phase: rollout.PhasePromoted, UpdatedAt: t0},
		{ID: "a2", TargetRef: "shop/prod/a", Phase: rollout.PhaseDeploying, UpdatedAt: t0.Add(2 * time.Minute)},
		{ID: "b1", TargetRef: "shop/prod/b", Phase: rollout.PhasePromoted, UpdatedAt: t0.Add(3 * time.Minute)},
		{ID: "b0", TargetRef: "shop/prod/b", Phase: rollout.PhaseRolledBack, UpdatedAt: t0.Add(time.Minute)},
	} {
		r.CreatedAt = t0.Add(time.Duration(i) * time.Second)
		if err := db.SaveRollout(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.LatestRollouts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	if fmt.Sprint(ids) != "[b1 a2]" {
		t.Fatalf("LatestRollouts = %v, want [b1 a2]: one per target, newest first", ids)
	}
}

func TestFreeze_RoundTripAndMissingIsInactive(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()

	got, err := db.LoadFreeze(ctx)
	if err != nil {
		t.Fatalf("LoadFreeze empty: %v", err)
	}
	if got.Active {
		t.Fatal("missing freeze row must be inactive")
	}

	at := time.Date(2026, 8, 14, 15, 0, 0, 0, time.UTC)
	in := store.FreezeState{
		Active: true,
		Reason: "incident-42",
		By:     rollout.Identity{Kind: "human", Name: "felix"},
		At:     at,
	}
	if err := db.SaveFreeze(ctx, in); err != nil {
		t.Fatalf("SaveFreeze: %v", err)
	}
	got, err = db.LoadFreeze(ctx)
	if err != nil {
		t.Fatalf("LoadFreeze: %v", err)
	}
	if !got.Active || got.Reason != "incident-42" || got.By.Name != "felix" || !got.At.Equal(at) {
		t.Errorf("got %+v", got)
	}

	in.Active = false
	in.Reason = ""
	if err := db.SaveFreeze(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, _ = db.LoadFreeze(ctx)
	if got.Active {
		t.Error("lifted freeze must persist inactive")
	}
}

func TestOpen_MigratesExistingDBForFreeze(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing.db")
	ctx := context.Background()

	db1, err := Open(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := db1.SaveRollout(ctx, sampleRollout("r0", rollout.PhaseDeploying)); err != nil {
		t.Fatal(err)
	}
	_ = db1.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	got, err := db2.LoadFreeze(ctx)
	if err != nil {
		t.Fatalf("LoadFreeze after migrate: %v", err)
	}
	if got.Active {
		t.Error("pre-0010 database must load as inactive freeze")
	}
	if err := db2.SaveFreeze(ctx, store.FreezeState{Active: true, Reason: "cutover"}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewedPruneSurvivesRolloutReload(t *testing.T) {
	db := openTemp(t)
	plan := sampleRollout("prune-plan", rollout.PhaseVerifying)
	plan.ReviewedPrune = []byte(`{"objects":[{"uid":"original","resourceVersion":"42"}],"started":true}`)
	if err := db.SaveRollout(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	saved, err := db.LoadRollout(t.Context(), plan.ID)
	if err != nil || string(saved.ReviewedPrune) != string(plan.ReviewedPrune) {
		t.Fatalf("read checkpoint %q: %v", saved.ReviewedPrune, err)
	}
	history, err := db.ListRollouts(t.Context(), 1)
	if err != nil || len(history) != 1 || string(history[0].ReviewedPrune) != string(plan.ReviewedPrune) {
		t.Fatalf("missing list checkpoint: %v, %v", history, err)
	}
}

// A lease is an instant, whatever zone the caller's clock reports it in.
// Expiry is compared as text, so two zones for one instant must not read as
// two different times (#422).
func TestLease_ExpiryDoesNotDependOnTheCallersTimeZone(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "lease.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	east := time.FixedZone("UTC+1", 60*60)

	ok, err := db.AcquireLease(ctx, "target:api", "a", time.Minute, now)
	if err != nil || !ok {
		t.Fatalf("first acquire ok=%v err=%v", ok, err)
	}
	ok, err = db.AcquireLease(ctx, "target:api", "b", time.Minute, now.Add(time.Second).In(east))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("a second owner took an unexpired lease because its clock reports another zone")
	}

	ok, err = db.AcquireLease(ctx, "target:other", "a", time.Minute, now.In(east))
	if err != nil || !ok {
		t.Fatalf("acquire with a zoned clock ok=%v err=%v", ok, err)
	}
	ok, err = db.AcquireLease(ctx, "target:other", "b", time.Minute, now.Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("a lease taken with a zoned clock expired early for a UTC caller")
	}
}
