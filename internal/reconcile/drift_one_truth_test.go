package reconcile

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/environment"
	"go.klarlabs.de/rollops/internal/domain/event"
	"go.klarlabs.de/rollops/internal/domain/identity"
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
	"go.klarlabs.de/rollops/internal/ui"
)

// #353: the dashboard, the API (gRPC, REST and MCP share its view), the
// unobserved alert and the catalog's drift events must say the same thing
// about a target. Before, the catalog judged with the watch's check while
// the dashboard compared a fingerprint taken before the deploy, so a target
// read drifted on one and fine on the other.
func TestDriftReportSaysWhatTheDriftEventsSay(t *testing.T) {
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
	reg.Register("ftp", testtarget.Factory("ftp", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	eng := engine.New(db, reg)
	policy := security.NewPolicy()
	policy.DefineRole(security.Role{Name: "observe", Grants: []security.Grant{{
		Perm: security.PermStatus, Scope: security.Scope{Env: "prod", TargetRef: target},
	}}})
	policy.Bind("system:gitops:catalog", "observe")
	policy.DefineRole(security.Role{Name: "fleet-reader", Grants: []security.Grant{{Perm: security.PermStatus}}})
	policy.Bind("human:reader", "fleet-reader")
	dir := makeRepo(t, fmt.Sprintf(`{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":%q}`, rel.ID))
	w, err := NewWatcher(ctx, nil, t.TempDir(), []RepoSpec{{Name: "catalog", URL: dir, CatalogEnvironment: env.ID}},
		WithCatalogDrift(deploy.New(eng, db), policy))
	mustWatch(t, err)

	// The target's last rollout settled a minute ago.
	mustWatch(t, db.SaveRollout(ctx, rollout.Rollout{
		ID: "ro-files", TargetRef: target, Phase: rollout.PhasePromoted,
		Desired: rollout.Manifest{Kind: "ftp", Checksum: d.String()}, CreatedAt: time.Now().Add(-2 * time.Minute), UpdatedAt: time.Now().Add(-time.Minute),
	}))

	reader := rollout.Identity{Kind: "human", Name: "reader"}
	api := catalogapi.New(ctx, eng, db, policy)
	t.Cleanup(api.Wait)
	dashboard := ui.New(eng, ui.WithPolicy(policy)).Handler()

	agree := func(when string, wantDrifted bool, wantEvent event.Type) {
		t.Helper()
		events, err := db.Events().ForAggregate(ctx, event.AggregateEnvironment, string(env.ID), port.Page{})
		mustWatch(t, err)
		latest := events[len(events)-1]
		if latest.Type != wantEvent {
			t.Fatalf("%s: latest drift event %s, want %s", when, latest.Type, wantEvent)
		}
		var said struct{ Expected, Observed string }
		mustWatch(t, json.Unmarshal(latest.Payload, &said))
		wantObservation := "in_sync"
		if wantDrifted {
			wantObservation = "drifted"
		}

		report, err := eng.DriftReport(ctx)
		mustWatch(t, err)
		if len(report) != 1 || report[0].Drifted != wantDrifted || string(report[0].Observation) != wantObservation {
			t.Fatalf("%s: drift report %+v, want drifted=%t (%s), as the event says", when, report, wantDrifted, wantObservation)
		}

		page, err := api.ListTargetDrift(catalogapi.WithCaller(ctx, reader), &pb.ListTargetDriftRequest{})
		mustWatch(t, err)
		if rows := page.GetTargets(); len(rows) != 1 || rows[0].GetDrifted() != wantDrifted || rows[0].GetObservation() != wantObservation ||
			rows[0].GetDesiredFingerprintDigest() != "sha256:"+said.Expected || rows[0].GetObservedFingerprintDigest() != "sha256:"+said.Observed {
			t.Fatalf("%s: API drift %v, want drifted=%t (%s) and the event's digests %+v", when, rows, wantDrifted, wantObservation, said)
		}

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard", nil).WithContext(ui.WithIdentity(ctx, reader))
		dashboard.ServeHTTP(rr, req)
		var dash struct {
			Drift []struct {
				Target      string `json:"target"`
				Drifted     bool   `json:"drifted"`
				Observation string `json:"observation"`
			} `json:"drift"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &dash); err != nil {
			t.Fatalf("%s: dashboard: %v (%s)", when, err, rr.Body.String())
		}
		if len(dash.Drift) != 1 || dash.Drift[0].Drifted != wantDrifted || dash.Drift[0].Observation != wantObservation {
			t.Fatalf("%s: dashboard drift %+v, want drifted=%t (%s)", when, dash.Drift, wantDrifted, wantObservation)
		}

		if unobserved := unobservedTargets(report); len(unobserved) != 0 {
			t.Fatalf("%s: a checked target fed the unobserved alert: %v", when, unobserved)
		}
	}

	fake.fp = rollout.Fingerprint{Value: "driver-private-marker"}
	if o := w.Tick(ctx); len(o) != 1 || o[0].Err != nil || !o[0].Outcome.Drift {
		t.Fatalf("drift tick = %+v", o)
	}
	agree("after a check that found drift", true, event.DriftDetected)

	fake.fp = rollout.Fingerprint{Value: d.String()}
	if o := w.Tick(ctx); len(o) != 1 || o[0].Err != nil || o[0].Outcome.Drift {
		t.Fatalf("restored tick = %+v", o)
	}
	agree("after a check that found it restored", false, event.DriftResolved)
}

// #353: every watch the daemon runs is a catalog watch, whose checks are
// recorded for the drift report. A watch without a catalog environment, the
// shape of a v0 RolloutConfig watch, is refused at start; it cannot run
// unrecorded checks. Since v1.0.0 no v0 path observes a target.
func TestAWatchWithoutACatalogEnvironmentIsRefused(t *testing.T) {
	dir := makeRepo(t, `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":"rel-1"}`)
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "w.db"))
	mustWatch(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = NewWatcher(t.Context(), nil, t.TempDir(), []RepoSpec{{Name: "legacy", URL: dir}},
		WithCatalogDrift(deploy.New(engine.New(db, itarget.NewRegistry()), db), security.NewPolicy()))
	if err == nil || !strings.Contains(err.Error(), `"legacy"`) || !strings.Contains(err.Error(), "catalog environment") {
		t.Fatalf("NewWatcher = %v, want the watch without a catalog environment refused by name", err)
	}
}
