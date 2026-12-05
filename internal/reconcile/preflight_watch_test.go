package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type refusingPreflightTarget struct {
	fakeTarget
	checks  int
	refuses bool
}

var errMiddlewareForbidden = errors.New("(Forbidden): cannot create middlewares in API group traefik.io")

func (tgt *refusingPreflightTarget) Preflight(context.Context, rollout.Manifest) error {
	tgt.checks++
	if tgt.refuses {
		return errMiddlewareForbidden
	}
	return nil
}

func (tgt *refusingPreflightTarget) Apply(ctx context.Context, manifest rollout.Manifest) (targetv1.ApplyResult, error) {
	if tgt.refuses {
		return targetv1.ApplyResult{}, errMiddlewareForbidden
	}
	return tgt.fakeTarget.Apply(ctx, manifest)
}

func TestWatcher_BatchPreflight(t *testing.T) {
	for _, optOut := range []bool{false, true} {
		name := "refuse batch and hold the refusal"
		if optOut {
			name = "apply sibling when the failing target opts out"
		}
		t.Run(name, func(t *testing.T) {
			middleware := strings.ReplaceAll(repoConfigV1, "demo/prod/app", "demo/prod/middleware")
			if optOut {
				middleware = strings.Replace(middleware, "spec:\n", "spec:\n  continueOnFailure: true\n", 1)
			}
			upstream := makeRepoFiles(t, map[string]string{
				"ingress.yaml":    repoConfigV1,
				"middleware.yaml": middleware,
			})
			db := openWatchTestStore(t)
			ingress := &fakeTarget{fp: rollout.Fingerprint{Value: "existing-ingress"}}
			rejected := &refusingPreflightTarget{refuses: true}
			reg := itarget.NewRegistry()
			reg.Register("fake", testtarget.Factory("fake", func(c config.Target) (testtarget.Double, error) {
				if c.Ref == "demo/prod/middleware" {
					return rejected, nil
				}
				return ingress, nil
			}))
			spec := RepoSpec{Name: "demo", URL: "file://" + upstream, Ref: config.RepoRef{Branch: "main", Path: "."}, Initiator: rollout.Identity{Kind: "ci", Name: "watcher"}}
			permanentLogs := 0
			w, err := NewWatcher(t.Context(), New(engine.New(db, reg), nil), t.TempDir(), []RepoSpec{spec}, WithLogger(func(format string, _ ...any) {
				if strings.Contains(format, "PERMANENT") {
					permanentLogs++
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC)
			now := start
			w.ensureOrphanState()
			w.failures.now = func() time.Time { return now }
			out := w.Tick(t.Context())
			w.logOutcomes(out)
			if optOut {
				if len(out) != 2 || out[0].Err != nil || !errors.Is(out[1].Err, errMiddlewareForbidden) || len(ingress.applied) != 1 || rejected.checks != 0 {
					t.Fatalf("tick = %+v, ingress applies = %d, middleware checks = %d", out, len(ingress.applied), rejected.checks)
				}
				return
			}
			if len(out) != 1 || out[0].Err == nil || !errors.Is(out[0].Err, errMiddlewareForbidden) {
				t.Fatalf("expected batch refusal naming required RBAC, got %+v", out)
			}
			now = start.Add(permanentHoldFor - time.Minute)
			w.logOutcomes(w.Tick(t.Context()))
			if rejected.checks != 1 || permanentLogs != 1 {
				t.Fatalf("held refusal: checks=%d logs=%d, want one each", rejected.checks, permanentLogs)
			}
			if len(ingress.applied) != 0 || ingress.fp.Value != "existing-ingress" || len(rejected.applied) != 0 {
				t.Fatalf("batch refusal changed a target: ingress=%+v middleware=%+v", ingress, rejected)
			}
			rejected.refuses = false
			now = start.Add(permanentHoldFor + time.Minute)
			out = w.Tick(t.Context())
			w.logOutcomes(out)
			if rejected.checks != 2 || len(out) != 2 || out[0].Err != nil || out[1].Err != nil {
				t.Fatalf("tick after the hold: checks=%d, outcomes=%+v", rejected.checks, out)
			}
			if len(ingress.applied) != 1 || len(rejected.applied) != 1 {
				t.Fatalf("batch did not recover: ingress=%+v middleware=%+v", ingress, rejected)
			}
		})
	}
}

func openWatchTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
