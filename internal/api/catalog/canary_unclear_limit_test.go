package catalog_test

import (
	"testing"
	"time"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

// ADR-0011 item 2 over the API: a binding sets how long an inconclusive
// canary may hold its weight; reads show it; it cannot be switched off.
func TestTheCanaryUnclearLimitIsSetAndReadOverTheAPI(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/rollops.db")
	must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	svc := catalogapi.New(t.Context(), engine.New(db, itarget.NewRegistry()), db, security.DefaultRBACPolicy())
	admin := catalogapi.WithCaller(t.Context(), rollout.Identity{Kind: "human", Name: "admin"})
	project, err := svc.CreateProject(admin, &pb.CreateProjectRequest{Name: "store"})
	must(t, err)
	create := func(name string, limit *durationpb.Duration) (*pb.Environment, error) {
		return svc.CreateEnvironment(admin, &pb.CreateEnvironmentRequest{ProjectId: project.GetId(), Name: name, IdempotencyKey: "create-" + name,
			Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION, Targets: []*pb.TargetSpec{{Name: "app", Driver: "kubernetes",
				Config:                    map[string]*pb.Value{"ref": literal("store/" + name + "/app"), "namespace": literal(name)},
				CanarySteps:               []*pb.CanaryStep{{Weight: 50, Pause: durationpb.New(time.Minute)}, {Weight: 100}},
				CanaryInconclusiveTimeout: limit}}})
	}

	created, err := create("prod", durationpb.New(30*time.Minute))
	must(t, err)
	loaded, err := svc.GetEnvironment(admin, &pb.GetEnvironmentRequest{Id: created.GetId()})
	must(t, err)
	if got := loaded.GetTargets()[0].GetCanaryInconclusiveTimeout().AsDuration(); got != 30*time.Minute {
		t.Fatalf("read limit = %s, want 30m", got)
	}
	if js, _ := protojson.Marshal(loaded); !contains(string(js), `"canaryInconclusiveTimeout":"1800s"`) {
		t.Fatalf("JSON read does not show the limit: %s", js)
	}
	env, err := db.Environments().Get(t.Context(), identity.EnvironmentID(created.GetId()))
	must(t, err)
	if env.Targets[0].CanaryInconclusiveTimeout != 30*time.Minute {
		t.Fatalf("stored limit = %s, want 30m", env.Targets[0].CanaryInconclusiveTimeout)
	}

	unset, err := create("stage", nil)
	must(t, err)
	if got := unset.GetTargets()[0].GetCanaryInconclusiveTimeout().AsDuration(); got != 10*time.Minute {
		t.Fatalf("an unset limit reads as %s, want the 10m default", got)
	}

	for name, limit := range map[string]*durationpb.Duration{
		"short":    durationpb.New(30 * time.Second),
		"long":     durationpb.New(25 * time.Hour),
		"negative": durationpb.New(-time.Minute),
		"off":      {Seconds: 0, Nanos: -1},
	} {
		if _, err := create(name, limit); err == nil {
			t.Errorf("limit %s (%v) was accepted", name, limit)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
