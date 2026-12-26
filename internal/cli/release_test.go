package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/grpcapi"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

type releaseTarget struct {
	checksum atomic.Value
}

func (t *releaseTarget) Apply(_ context.Context, manifest rollout.Manifest) (targetv1.ApplyResult, error) {
	t.checksum.Store(manifest.Checksum)
	return targetv1.ApplyResult{Changed: true}, nil
}

func (t *releaseTarget) Observe(context.Context) (rollout.Fingerprint, error) {
	checksum, _ := t.checksum.Load().(string)
	return rollout.Fingerprint{Value: checksum}, nil
}

func (*releaseTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
}

func TestReleaseCLI(t *testing.T) {
	for _, mode := range []string{"local", "daemon"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, err := sqlite.Open(t.TempDir() + "/rollops.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			const ref = "checkout/dev/app"
			child := &releaseTarget{}
			reg := target.NewRegistry()
			reg.Register("kubernetes", testtarget.Factory("kubernetes", func(config.Target) (testtarget.Double, error) { return child, nil }))
			eng := engine.New(db, reg, engine.WithGuardrails(&security.Guardrails{
				Floor: security.PolicyFloor{CriticalTargets: map[string]struct{}{ref: {}}},
			}))
			actor := rollout.Identity{Kind: "human", Name: "admin"}
			reviewer := rollout.Identity{Kind: "human", Name: "reviewer"}
			policy := security.DefaultRBACPolicy()
			policy.DefineRole(security.Role{Name: "reviewer", Grants: []security.Grant{{Perm: security.PermApprove, Scope: security.Scope{TargetRef: ref}}}})
			policy.Bind("human:reviewer", "reviewer")
			svc := catalogapi.New(ctx, eng, db, policy)
			t.Cleanup(svc.Wait)
			var out, stderr bytes.Buffer
			app := &App{Out: &out, Typed: InProcess(svc, actor)}
			reviewOps := InProcess(svc, reviewer)
			if mode == "daemon" {
				lis, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				server := grpcapi.NewGRPCServer(svc, api.TokenAuth{"authorized": actor, "reviewer": reviewer})
				go func() { _ = server.Serve(lis) }()
				t.Cleanup(server.Stop)
				client, err := grpcapi.Dial(lis.Addr().String(), "authorized")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = client.Close() })
				app.Typed = Remote(client.Catalog())
				reviewClient, err := grpcapi.Dial(lis.Addr().String(), "reviewer")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = reviewClient.Close() })
				reviewOps = Remote(reviewClient.Catalog())
			}
			command := func(args ...string) error {
				t.Helper()
				out.Reset()
				stderr.Reset()
				return app.Run(ctx, append(args, "--output", "json"))
			}
			for _, args := range [][]string{
				{"retire", "plan", "malformed"},
				{"retire", "apply", "malformed", "--plan-hash", "malformed"},
				{"retire", "status", "malformed"},
			} {
				result, ok := command(args...).(*commandError)
				if !ok || result.Code != "INVALID_ARGUMENT" {
					t.Fatalf("%v returned %v", args, result)
				}
			}
			now := time.Now().UTC()
			original := rollout.Rollout{ID: "original", TargetRef: ref, Phase: rollout.PhasePromoted,
				Strategy: rollout.StrategyRolling, Initiator: actor, CreatedAt: now, UpdatedAt: now}
			if err := db.SaveRollout(ctx, original); err != nil {
				t.Fatal(err)
			}
			if err := command("recent-target-activity", "--page-size", "1"); err != nil {
				t.Fatal(err)
			}
			activity := new(pb.ListRecentTargetActivityResponse)
			if err := protojson.Unmarshal(out.Bytes(), activity); err != nil || len(activity.GetRecords()) != 1 ||
				activity.GetRecords()[0].GetRolloutId() != original.ID || activity.GetRecords()[0].GetTargetRef() != ref {
				t.Fatalf("recent target activity = %q, err = %v", out.String(), err)
			}
			if err := command("target-drift", "--page-size", "1"); err != nil {
				t.Fatal(err)
			}
			drift := new(pb.ListTargetDriftResponse)
			if err := protojson.Unmarshal(out.Bytes(), drift); err != nil || len(drift.GetTargets()) != 1 ||
				drift.GetTargets()[0].GetRolloutId() != original.ID || drift.GetTargets()[0].GetTargetRef() != ref {
				t.Fatalf("target drift output = %q, err = %v", out.String(), err)
			}
			if err := command("target-history", ref); err != nil {
				t.Fatal(err)
			}
			history := new(pb.ListTargetHistoryResponse)
			if err := protojson.Unmarshal(out.Bytes(), history); err != nil || len(history.GetRecords()) != 1 ||
				history.GetRecords()[0].GetRolloutId() != original.ID {
				t.Fatalf("target history output = %q, err = %v", out.String(), err)
			}
			if err := command("target-history", "--rollout-id", original.ID); err != nil {
				t.Fatal(err)
			}
			if err := protojson.Unmarshal(out.Bytes(), history); err != nil || len(history.GetRecords()) != 1 ||
				history.GetRecords()[0].GetRolloutId() != original.ID || history.GetRecords()[0].GetTargetRef() != ref {
				t.Fatalf("exact rollout history output = %q, err = %v", out.String(), err)
			}
			out.Reset()
			if err := app.Run(ctx, []string{"target-history", ref}); err != nil || !strings.Contains(out.String(), "original promoted admin") {
				t.Fatalf("text target history output = %q, err = %v", out.String(), err)
			}

			create := []string{"project", "create", "checkout", "--idempotency-key", "create-project"}
			if err := command(create...); err != nil {
				t.Fatal(err)
			}
			project := new(pb.Project)
			if err := protojson.Unmarshal(out.Bytes(), project); err != nil || project.GetName() != "checkout" || project.GetId() == "" {
				t.Fatalf("project output = %q, err = %v", out.String(), err)
			}
			id := project.GetId()
			if err := command(create...); err != nil {
				t.Fatal(err)
			}
			if err := protojson.Unmarshal(out.Bytes(), project); err != nil || project.GetId() != id {
				t.Fatalf("replayed project = %q, err = %v", out.String(), err)
			}
			if err := command("project", "list", "--page-size", "1"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), id) {
				t.Fatalf("project list = %q", out.String())
			}
			for _, tc := range []struct {
				args []string
				code string
				exit int
			}{
				{[]string{"plan", "legacy.yaml"}, "INVALID_ARGUMENT", 2},
				{[]string{"deploy", "--plan-id", "invalid", "--plan-hash", "invalid"}, "INVALID_ARGUMENT", 2},
				{[]string{"history", "invalid", "--page-size", "-1"}, "INVALID_ARGUMENT", 2},
			} {
				err := command(tc.args...)
				if err == nil || ReportError(&out, &stderr, err) != tc.exit || stderr.Len() != 0 {
					t.Fatalf("%v returned %v, stdout %q, stderr %q", tc.args, err, out.String(), stderr.String())
				}
				var result struct {
					Error struct{ Code string }
				}
				if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Error.Code != tc.code {
					t.Fatalf("error output = %q, err = %v", out.String(), err)
				}
			}
			runReleaseLifecycle(t, ctx, app, command, &out, &stderr, id, ref, reviewOps)
			if err := app.Run(context.Background(), []string{"rollout", "status", "missing"}); err == nil {
				t.Fatal("retired rollout status accepted a request")
			}
		})
	}
}

func runReleaseLifecycle(t *testing.T, ctx context.Context, app *App, command func(...string) error, out, stderr *bytes.Buffer, project, ref string, reviewOps *TypedOperations) {
	t.Helper()
	run := func(reply proto.Message, args ...string) {
		t.Helper()
		if err := command(args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if err := protojson.Unmarshal(out.Bytes(), reply); err != nil {
			t.Fatalf("%v: %v in %s", args, err, out)
		}
	}
	failure := func(code string, exit int, args ...string) {
		t.Helper()
		err := command(args...)
		if err == nil || ReportError(out, stderr, err) != exit || stderr.Len() != 0 || !strings.Contains(out.String(), code) {
			t.Fatalf("%v: %v, stdout %q, stderr %q", args, err, out, stderr)
		}
	}
	dir := t.TempDir()
	write := func(name string, req proto.Message) string {
		t.Helper()
		data, err := protojson.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	literal := func(v string) *pb.Value { return &pb.Value{Value: &pb.Value_Literal{Literal: v}} }
	env := new(pb.Environment)
	run(env, "environment", "create", write("environment", &pb.CreateEnvironmentRequest{
		ProjectId: project, Name: "dev", Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_DEVELOPMENT,
		Targets: []*pb.TargetSpec{{Name: "app", Driver: "kubernetes", Config: map[string]*pb.Value{
			"ref": literal(ref), "namespace": literal("checkout"), "resource": literal("deployment/app"), "manifest": literal(cliDeployment),
		}}},
		Variables: map[string]*pb.Value{"DB": {Value: &pb.Value_Secret{Secret: "private-db-reference"}}},
	}))
	run(new(pb.Environment), "environment", "get", env.GetId())
	if strings.Contains(out.String(), "private-db-reference") {
		t.Fatalf("environment contains a secret reference: %s", out)
	}
	run(new(pb.ListEnvironmentsResponse), "environment", "list", project)

	// ADR-0011 item 2: the canary limit is set in the request file as an
	// operator writes it, shows on a read, and cannot be switched off.
	canaryEnv := func(name, limit string) string {
		t.Helper()
		path := filepath.Join(dir, name+".json")
		body := `{"projectId":"` + project + `","name":"` + name + `","kind":"ENVIRONMENT_KIND_STAGING","targets":[{"name":"app","driver":"kubernetes",` +
			`"config":{"ref":{"literal":"` + ref + `-` + name + `"},"namespace":{"literal":"checkout"}},` +
			`"canarySteps":[{"weight":50,"pause":"60s"},{"weight":100}],"canaryInconclusiveTimeout":"` + limit + `"}]}`
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	limited := new(pb.Environment)
	run(limited, "environment", "create", canaryEnv("canary", "1800s"))
	run(new(pb.Environment), "environment", "get", limited.GetId())
	if !strings.Contains(out.String(), `"canary_inconclusive_timeout":"1800s"`) {
		t.Fatalf("environment get does not show the canary limit: %s", out)
	}
	failure("INVALID_ARGUMENT", 2, "environment", "create", canaryEnv("too-short", "30s"))

	img := digest.Of([]byte("image")).String()
	art := new(pb.Artifact)
	run(art, "artifact", "register", write("artifact", &pb.RegisterArtifactRequest{ProjectId: project,
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: img, Locator: "oci://example.com/checkout@" + img}))
	run(new(pb.Artifact), "artifact", "get", art.GetId())
	run(new(pb.ListArtifactsResponse), "artifact", "list", project)

	rel := new(pb.Release)
	run(rel, "release", "create", write("release", &pb.CreateReleaseRequest{ProjectId: project, Version: "1.0.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: art.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("a", 40)},
	}))
	run(new(pb.Release), "release", "get", rel.GetId())
	run(new(pb.ListReleasesResponse), "release", "list", project)

	p := new(pb.Plan)
	planArgs := []string{"--strategy", "rolling", env.GetId(), "--release", rel.GetId(), "--idempotency-key=proposal"}
	run(p, append([]string{"plan"}, planArgs...)...)
	preview := new(pb.Plan)
	run(preview, append([]string{"diff"}, planArgs...)...)
	if !proto.Equal(p, preview) || p.GetHash() == "" || len(p.GetPolicy().GetRequirements()) == 0 {
		t.Fatalf("preview = %v, plan = %v", preview, p)
	}
	run(new(pb.Plan), "plan", "show", p.GetId())
	out.Reset()
	if err := app.Run(ctx, []string{"plan", "show", p.GetId()}); err != nil || !strings.Contains(out.String(), "Required: approval") {
		t.Fatalf("human plan = %q, err = %v", out, err)
	}

	action := []string{"deploy", env.GetId(), "--plan-id", p.GetId(), "--plan-hash", p.GetHash(), "--idempotency-key", "apply"}
	failure("APPROVAL_REQUIRED", 4, action...)
	invalidEnv := append([]string(nil), action...)
	invalidEnv[1] = "other-environment"
	failure("INVALID_ARGUMENT", 2, invalidEnv...)
	beforeAdmission := new(pb.ListDeploymentEventsResponse)
	run(beforeAdmission, "timeline", p.GetId())
	if events := beforeAdmission.GetEvents(); len(events) != 1 || events[0].GetAggregateId() != p.GetId() {
		t.Fatalf("plan timeline before admission = %v", events)
	}
	failure("POLICY_DENIED", 3, "review", p.GetId(), "--plan-hash", p.GetHash(), "--decision", "grant")
	operator := app.Typed
	app.Typed = reviewOps
	run(new(pb.Approval), "review", p.GetId(), "--plan-hash", p.GetHash(), "--decision", "grant")
	app.Typed = operator
	dep := new(pb.Deployment)
	run(dep, action...)
	if dep.GetId() == "" || dep.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_VERIFYING || dep.GetActor().GetId() != "admin" {
		t.Fatalf("deployment = %v", dep)
	}
	run(new(pb.Deployment), action...)
	run(new(pb.Deployment), "status", dep.GetId())
	verify := new(pb.VerifyDeploymentResponse)
	run(verify, "verify", dep.GetId(), "--idempotency-key", "verify")
	if verify.GetRun().GetVerdict() != pb.Verdict_VERDICT_PASS {
		t.Fatalf("verification = %v", verify)
	}
	run(dep, "promote", dep.GetId())
	if dep.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_SUCCEEDED {
		t.Fatalf("promotion = %v", dep)
	}
	history := new(pb.ListDeploymentsResponse)
	run(history, "history", env.GetId())
	if len(history.GetDeployments()) != 1 || history.GetDeployments()[0].GetId() != dep.GetId() {
		t.Fatalf("history = %v", history)
	}
	fleet := new(pb.GetFleetStatusResponse)
	run(fleet, "fleet", ref)
	if len(fleet.GetMembers()) != 1 || fleet.GetPromoted() != 1 || fleet.GetMembers()[0].GetDeploymentId() != dep.GetId() {
		t.Fatalf("fleet = %v", fleet)
	}
	out.Reset()
	if err := app.Run(ctx, []string{"fleet", ref}); err != nil || !strings.Contains(out.String(), "1/1 promoted") ||
		!strings.Contains(out.String(), dep.GetId()) {
		t.Fatalf("human fleet = %q, err = %v", out, err)
	}
	timeline := new(pb.ListDeploymentEventsResponse)
	run(timeline, "timeline", dep.GetId(), "--page-size", "1")
	if len(timeline.GetEvents()) != 1 || timeline.GetNextPageToken() == "" {
		t.Fatalf("timeline = %v", timeline)
	}
	first := timeline.GetEvents()[0].GetId()
	run(timeline, "timeline", dep.GetId(), "--page-size", "1", "--page-token", timeline.GetNextPageToken())
	if len(timeline.GetEvents()) != 1 || timeline.GetEvents()[0].GetId() == first {
		t.Fatalf("timeline continuation = %v", timeline)
	}
	failure("CONFLICT", 2, "rollback", env.GetId())
	failure("CONFLICT", 2, "cancel", dep.GetId(), "--reason", "already promoted")
	failure("CONFLICT", 2, "pause", dep.GetId())
	failure("CONFLICT", 2, "resume", dep.GetId())

	secondDigest := digest.Of([]byte("second image")).String()
	run(art, "artifact", "register", write("second-artifact", &pb.RegisterArtifactRequest{ProjectId: project,
		Kind: pb.ArtifactKind_ARTIFACT_KIND_OCI_IMAGE, Digest: secondDigest, Locator: "oci://example.com/checkout@" + secondDigest}))
	run(rel, "release", "create", write("second-release", &pb.CreateReleaseRequest{ProjectId: project, Version: "1.1.0",
		Artifacts: []*pb.ReleaseArtifact{{Role: "app", ArtifactId: art.GetId()}},
		Source:    &pb.Source{Provider: "git", Repository: "checkout", Revision: strings.Repeat("b", 40)},
	}))
	run(p, "plan", env.GetId(), "--strategy", "rolling", "--release", rel.GetId())
	app.Typed = reviewOps
	run(new(pb.Approval), "review", p.GetId(), "--plan-hash", p.GetHash(), "--decision", "grant")
	app.Typed = operator
	run(dep, "deploy", "--plan-id", p.GetId(), "--plan-hash", p.GetHash())
	rollback := new(pb.Deployment)
	run(rollback, "rollback", env.GetId(), "--reason", "restore promoted release", "--idempotency-key", "rollback")
	if rollback.GetId() != dep.GetId() || rollback.GetStatus() != pb.DeploymentStatus_DEPLOYMENT_STATUS_ROLLED_BACK {
		t.Fatalf("rollback = %v", rollback)
	}
}

const cliDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: checkout
spec:
  selector:
    matchLabels: {app: checkout}
  template:
    metadata:
      labels: {app: checkout}
    spec:
      containers:
        - name: app
          image: example.com/checkout:baseline
`
