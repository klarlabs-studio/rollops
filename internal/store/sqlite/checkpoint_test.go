package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/rollout"
)

func openCheckpointStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "checkpoint.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Renewing a lease means it was held without a break (#423): a lease that
// expired, or that another owner took and released, is not renewed.
func TestLease_RenewOnlyALeaseStillHeld(t *testing.T) {
	db := openCheckpointStore(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	if ok, err := db.RenewLease(ctx, "target:api", "a", time.Minute, now); err != nil || ok {
		t.Fatalf("renewed a lease nobody held: ok=%v err=%v", ok, err)
	}
	if ok, err := db.AcquireLease(ctx, "target:api", "a", time.Minute, now); err != nil || !ok {
		t.Fatalf("acquire ok=%v err=%v", ok, err)
	}
	if ok, err := db.RenewLease(ctx, "target:api", "a", time.Minute, now.Add(30*time.Second)); err != nil || !ok {
		t.Fatalf("renewing a held lease ok=%v err=%v", ok, err)
	}
	if ok, _ := db.RenewLease(ctx, "target:api", "b", time.Minute, now.Add(31*time.Second)); ok {
		t.Fatal("another owner renewed the lease")
	}
	if ok, _ := db.RenewLease(ctx, "target:api", "a", time.Minute, now.Add(3*time.Minute)); ok {
		t.Fatal("an expired lease was renewed")
	}

	// Taken by b and released in between: a's hold was broken.
	if ok, _ := db.AcquireLease(ctx, "target:api", "b", time.Minute, now.Add(4*time.Minute)); !ok {
		t.Fatal("b could not take the expired lease")
	}
	if err := db.ReleaseLease(ctx, "target:api", "b"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := db.RenewLease(ctx, "target:api", "a", time.Minute, now.Add(4*time.Minute)); ok {
		t.Fatal("a renewed a lease another owner had taken and released")
	}
}

// A hook checkpoint is written only for the run it belongs to, and nothing
// else in the rollout changes with it (#423).
func TestDatabaseCheckpoint_WritesOnlyForItsOwnRun(t *testing.T) {
	db := openCheckpointStore(t)
	ctx := context.Background()
	r := sampleRollout("plan-1", rollout.PhaseVerifying)
	r.ReviewedDatabase = []byte(`{"Forward":""}`)
	if err := db.SaveRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	before, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	write := func(checkpoint, expected string) bool {
		t.Helper()
		ok, err := db.SaveDatabaseCheckpoint(ctx, r.ID, []byte(checkpoint), "forward", expected)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	stored := func() string {
		t.Helper()
		got, err := db.LoadRollout(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Phase != before.Phase || !got.UpdatedAt.Equal(before.UpdatedAt) || got.Note != before.Note {
			t.Fatalf("a checkpoint write changed the rollout: phase %s->%s", before.Phase, got.Phase)
		}
		return string(got.ReviewedDatabase)
	}

	runA := `{"Forward":"started","ForwardRun":{"runId":"A"}}`
	if !write(runA, "") || stored() != runA {
		t.Fatal("the first run could not start")
	}
	if write(`{"Forward":"started","ForwardRun":{"runId":"X"}}`, "") || stored() != runA {
		t.Fatal("a run started although another run was recorded since")
	}
	runB := `{"Forward":"started","ForwardRun":{"runId":"B"}}`
	if !write(runB, "A") || stored() != runB {
		t.Fatal("run B could not take over from run A")
	}
	if write(`{"Forward":"completed","ForwardRun":{"runId":"A"}}`, "A") || stored() != runB {
		t.Fatal("run A's late result overwrote run B")
	}
	done := `{"Forward":"completed","ForwardRun":{"runId":"B"}}`
	if !write(done, "B") || stored() != done {
		t.Fatal("run B could not record its own result")
	}

	// A whole-row save never rolls a checkpoint back.
	r.ReviewedDatabase = []byte(`{"Forward":""}`)
	r.Note = "later save"
	if err := db.SaveRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadRollout(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.ReviewedDatabase) != done {
		t.Fatalf("SaveRollout rolled the checkpoint back to %s", got.ReviewedDatabase)
	}
}

// Lease expiry is compared as text. RFC 3339 with trimmed fractions sorts
// "12:00:01Z" after "12:00:01.5Z", so within a second a lease would read as
// unexpired after its end: renewable by its old owner, untakable by another.
func TestLease_ExpiryOrdersWithinTheSecond(t *testing.T) {
	db := openCheckpointStore(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	if ok, err := db.AcquireLease(ctx, "target:api", "a", time.Second, now); err != nil || !ok {
		t.Fatalf("acquire ok=%v err=%v", ok, err)
	}
	later := now.Add(1500 * time.Millisecond)
	if ok, _ := db.RenewLease(ctx, "target:api", "a", time.Second, later); ok {
		t.Fatal("a lease was renewed half a second after it expired")
	}
	if ok, err := db.AcquireLease(ctx, "target:api", "b", time.Second, later); err != nil || !ok {
		t.Fatalf("another owner could not take a lease half a second after it expired: ok=%v err=%v", ok, err)
	}
}
