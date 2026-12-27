package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/release"
	"go.klarlabs.de/rollops/internal/rollout"
)

type recordingDatabaseRunner struct {
	keys []string
	err  error
}

func (r *recordingDatabaseRunner) Run(ctx context.Context, _ []string) error {
	key, _ := ctx.Value(databaseOperationKey{}).(string)
	r.keys = append(r.keys, key)
	return r.err
}

func TestReviewedDatabaseResolvesBeforeExecutionAndRetainsOperationKey(t *testing.T) {
	const registry = `{"expand":{"prod/core/api":["/usr/bin/migrate","private-arguments"]}}`
	t.Setenv(config.DatabaseCommandsEnv, registry)
	ctx := context.Background()
	runner := &recordingDatabaseRunner{err: errors.New("private-subprocess-output")}
	e, db := newEngine(t, &fakeTarget{}, WithDatabaseRollbackRunner(runner))
	r := rollout.Rollout{ID: "record", TargetRef: "prod/core/api", Phase: rollout.PhaseDeploying}
	// A hook runs for a rollout the engine has stored (#423: it writes only
	// its own checkpoint).
	if err := db.SaveRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	hooks := release.DatabaseHooks{Forward: release.DatabaseCommand{Command: "expand"}, When: release.DatabasePreDeploy}
	review, err := ReviewDatabase(r.TargetRef, hooks)
	if err != nil {
		t.Fatal(err)
	}
	p := reviewedDatabaseProgress{Review: *review}
	if err := e.runReviewedDatabase(ctx, &r, &p, false); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected a redacted hook failure, got %v", err)
	}
	stored, err := db.LoadRollout(ctx, r.ID)
	if err != nil || strings.Contains(string(stored.ReviewedDatabase), "private") {
		t.Fatalf("invalid stored checkpoint, error = %v", err)
	}
	restarted, err := loadReviewedDatabase(stored)
	if err != nil || restarted.Forward != databaseStarted {
		t.Fatalf("invalid resumed checkpoint = %+v, error = %v", restarted, err)
	}
	t.Setenv(config.DatabaseCommandsEnv, `{"expand":{"prod/core/api":["/usr/bin/migrate","changed"]}}`)
	if err := e.runReviewedDatabase(ctx, &stored, restarted, false); err == nil || len(runner.keys) != 1 {
		t.Fatalf("changed registration reached the runner: %v", err)
	}
	t.Setenv(config.DatabaseCommandsEnv, registry)
	runner.err = nil
	for range 2 {
		if err := e.runReviewedDatabase(ctx, &stored, restarted, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(runner.keys) != 2 || runner.keys[0] == "" || runner.keys[0] != runner.keys[1] {
		t.Fatalf("retry keys = %#v", runner.keys)
	}
}
