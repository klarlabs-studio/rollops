package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	itarget "go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/testtarget"
	"go.klarlabs.de/rollops/internal/version"
	targetv1 "go.klarlabs.de/rollops/pkg/target/v1"
)

const cfgYAML = `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: demo
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: low
    spec:
      x: 1
  strategy:
    type: rolling
`

type fakeTarget struct {
	observe   func() rollout.Fingerprint
	applied   int
	manifests []rollout.Manifest
	// health is what Health reports; the zero value reads as healthy so tests
	// that never set it keep their behaviour.
	mu     sync.Mutex
	health targetv1.HealthStatus
	// failAfter > 0 makes every Health call after the first failAfter report
	// unhealthy — a deterministic "breaks mid-canary".
	failAfter   int
	healthCalls int
}

func (f *fakeTarget) Apply(_ context.Context, m rollout.Manifest) (targetv1.ApplyResult, error) {
	f.applied++
	f.manifests = append(f.manifests, m)
	return targetv1.ApplyResult{Changed: true}, nil
}
func (f *fakeTarget) Observe(context.Context) (rollout.Fingerprint, error) {
	if f.observe != nil {
		return f.observe(), nil
	}
	return rollout.Fingerprint{}, nil
}
func (f *fakeTarget) Health(context.Context) (targetv1.HealthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthCalls++
	if f.failAfter > 0 && f.healthCalls > f.failAfter {
		return targetv1.HealthStatus{State: targetv1.HealthUnhealthy, Reason: "CrashLoopBackOff"}, nil
	}
	if f.health.State == targetv1.HealthUnknown {
		return targetv1.HealthStatus{State: targetv1.HealthHealthy}, nil
	}
	return f.health, nil
}

func newApp(t *testing.T) (*App, *bytes.Buffer, string) {
	t.Helper()
	return newAppWithTarget(t, &fakeTarget{}, func() string { return "ro-cli" })
}

func newAppWithTarget(t *testing.T, fake *fakeTarget, idgen func() string) (*App, *bytes.Buffer, string) {
	t.Helper()
	clock := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	tick := 0
	return newAppWithClock(t, fake, idgen, func() time.Time {
		tick++
		return clock.Add(time.Duration(tick) * time.Second)
	})
}

// newAppWithClock is newAppWithTarget with the engine clock under the test's
// control.
func newAppWithClock(t *testing.T, fake *fakeTarget, idgen func() string, now func() time.Time) (*App, *bytes.Buffer, string) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := itarget.NewRegistry()
	reg.Register("fake", testtarget.Factory("fake", func(config.Target) (testtarget.Double, error) { return fake, nil }))
	eng := engine.New(db, reg, engine.WithClock(now), engine.WithIDGen(idgen))

	var buf bytes.Buffer
	actor := rollout.Identity{Kind: "human", Name: "felix"}
	app := &App{Ops: EngineOps{Engine: eng, Actor: actor}, Out: &buf, Actor: actor}

	cfgPath := filepath.Join(t.TempDir(), "rollops.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return app, &buf, cfgPath
}

func TestCLI_Plan(t *testing.T) {
	app, buf, cfg := newApp(t)
	if err := app.Run(context.Background(), []string{"rollout", "plan", cfg}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !strings.Contains(buf.String(), "demo/prod/app") {
		t.Errorf("plan output = %q", buf.String())
	}
}

func TestCLI_PlanPrintsRisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "risky.yaml")
	risky := `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: payments
spec:
  target:
    kind: fake
    ref: payments/prod/api
    criticality: critical
    env: prod
    spec:
      x: 1
  strategy:
    type: blue-green
  risk:
    threshold: 0.5
`
	if err := os.WriteFile(path, []byte(risky), 0o600); err != nil {
		t.Fatal(err)
	}
	app, buf, _ := newApp(t)
	if err := app.Run(context.Background(), []string{"rollout", "plan", path}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "needs_approval=true") || !strings.Contains(out, "risk: score=") {
		t.Fatalf("plan should print risk line, got %q", out)
	}
}

func TestCLI_ApplyThenStatus(t *testing.T) {
	app, buf, cfg := newApp(t)
	if err := app.Run(context.Background(), []string{"rollout", "apply", cfg}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(buf.String(), "ro-cli") {
		t.Errorf("apply output = %q", buf.String())
	}
	buf.Reset()
	if err := app.Run(context.Background(), []string{"rollout", "status", "ro-cli"}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(buf.String(), "verifying") {
		t.Errorf("status output = %q", buf.String())
	}
	if !strings.Contains(buf.String(), "steps\t4/4 (100%)") {
		t.Errorf("status should show step progress, got %q", buf.String())
	}
}

func TestCLI_StatusShowsLatestHistoryNote(t *testing.T) {
	var buf bytes.Buffer
	app := &App{Ops: statusNoteOps{}, Out: &buf}
	buf.Reset()
	if err := app.Run(context.Background(), []string{"rollout", "status", "ro-cli"}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(buf.String(), "database rollback: succeeded") {
		t.Fatalf("status output = %q", buf.String())
	}
}

type statusNoteOps struct{}

func (statusNoteOps) Plan(context.Context, *config.Config) (*engine.Plan, error) { return nil, nil }
func (statusNoteOps) Apply(context.Context, engine.ApplyRequest) (*rollout.Rollout, error) {
	return nil, nil
}
func (statusNoteOps) Status(context.Context, string) (rollout.Rollout, error) {
	return rollout.Rollout{ID: "ro-cli", TargetRef: "demo/prod/app", Phase: rollout.PhaseRolledBack, Strategy: rollout.StrategyRolling}, nil
}
func (statusNoteOps) Promote(context.Context, string, bool) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) Verify(context.Context, string) (engine.VerifyReport, error) {
	return engine.VerifyReport{}, nil
}
func (statusNoteOps) Approve(context.Context, string) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) Reject(context.Context, string) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) Pause(context.Context, string) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) Resume(context.Context, string) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) Abort(context.Context, string) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) RollbackLast(context.Context, string, bool) (rollout.Rollout, error) {
	return rollout.Rollout{}, nil
}
func (statusNoteOps) History(context.Context, string) ([]rollout.RolloutRecord, error) {
	return []rollout.RolloutRecord{{RolloutID: "ro-cli", Note: "database rollback: succeeded"}}, nil
}

type fleetOps struct{ statusNoteOps }

func (fleetOps) FleetStatus(_ context.Context, filter string) (engine.FleetReport, error) {
	if filter == "" {
		return engine.FleetReport{}, fmt.Errorf("filter required")
	}
	return engine.FleetReport{
		Name: "web", Total: 2, Promoted: 1, Active: 1,
		Members: []engine.FleetMember{
			{ID: "r1", Target: "web@east", Phase: rollout.PhasePromoted},
			{ID: "r2", Target: "web@west", Phase: rollout.PhaseDeploying},
		},
	}, nil
}

func TestCLI_Fleet(t *testing.T) {
	var buf strings.Builder
	app := &App{Ops: fleetOps{}, Out: &buf}
	if err := app.Run(context.Background(), []string{"rollout", "fleet", "web"}); err != nil {
		t.Fatalf("fleet: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "web: 1/2 promoted") || !strings.Contains(out, "web@east") {
		t.Fatalf("output = %q", out)
	}
	if err := app.Run(context.Background(), []string{"rollout", "fleet"}); err == nil {
		t.Fatal("expected missing filter error")
	}
}

func TestCLI_RollbackLast(t *testing.T) {
	fake := &fakeTarget{}
	n := 0
	app, buf, cfg := newAppWithTarget(t, fake, func() string {
		n++
		return "ro-cli-" + string(rune('0'+n))
	})

	if err := app.Run(context.Background(), []string{"rollout", "apply", cfg}); err != nil {
		t.Fatalf("apply first: %v", err)
	}
	first := fake.manifests[len(fake.manifests)-1]

	data := strings.Replace(cfgYAML, "x: 1", "x: 2", 1)
	cfg2 := filepath.Join(t.TempDir(), "rollops-2.yaml")
	if err := os.WriteFile(cfg2, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := app.Run(context.Background(), []string{"rollout", "apply", cfg2}); err != nil {
		t.Fatalf("apply second: %v", err)
	}

	buf.Reset()
	if err := app.Run(context.Background(), []string{"rollout", "rollback", "demo/prod/app"}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !strings.Contains(buf.String(), "rolled-back") {
		t.Errorf("rollback output = %q", buf.String())
	}
	last := fake.manifests[len(fake.manifests)-1]
	if last.Checksum != first.Checksum {
		t.Errorf("rollback applied checksum %q, want previous %q", last.Checksum, first.Checksum)
	}
}

func TestCLI_UnknownCommand(t *testing.T) {
	app, _, _ := newApp(t)
	if err := app.Run(context.Background(), []string{"frobnicate"}); err == nil {
		t.Fatal("unknown command should error")
	}
}

func TestCLI_Version(t *testing.T) {
	app, buf, _ := newApp(t)
	if err := app.Run(context.Background(), []string{"version"}); err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.Contains(buf.String(), "rollops ") {
		t.Errorf("version output = %q", buf.String())
	}
}

func TestCLI_StatusRequiresID(t *testing.T) {
	app, _, _ := newApp(t)
	if err := app.Run(context.Background(), []string{"rollout", "status"}); err == nil {
		t.Fatal("status without id should error")
	}
}

func TestCLI_RollbackRequiresTargetRef(t *testing.T) {
	app, _, _ := newApp(t)
	if err := app.Run(context.Background(), []string{"rollout", "rollback"}); err == nil {
		t.Fatal("rollback without target ref should error")
	}
}

func TestCLI_DoctorLocal(t *testing.T) {
	app, buf, cfg := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "config: ok") || !strings.Contains(out, "database: ok") {
		t.Errorf("doctor output = %q", out)
	}
}

func TestCLI_DoctorHonestStrategy(t *testing.T) {
	app, buf, _ := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	canary := filepath.Join(t.TempDir(), "canary.yaml")
	if err := os.WriteFile(canary, []byte(`
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: demo
spec:
  target:
    kind: fake
    ref: demo/prod/app
    criticality: low
    spec: {x: 1}
  strategy:
    type: canary
    steps:
      - weight: 10
        pause: 1s
      - weight: 100
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := app.Run(context.Background(), []string{"doctor", canary}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !strings.Contains(buf.String(), "health-gated bake") {
		t.Errorf("doctor output = %q, want health-gated bake", buf.String())
	}
}

func TestCLI_DoctorFailsInvalidConfig(t *testing.T) {
	app, buf, _ := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("not: rollops\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := app.Run(context.Background(), []string{"doctor", bad}); err == nil {
		t.Fatal("doctor must fail invalid config")
	}
	if !strings.Contains(buf.String(), "config: fail") {
		t.Errorf("doctor output = %q", buf.String())
	}
}

type fakeNotifier struct {
	got *notify.Event
	err error
}

func (f *fakeNotifier) Notify(_ context.Context, e notify.Event) error {
	f.got = &e
	return f.err
}

// k8sCfgYAML builds a Kubernetes rollout config with the given target spec body
// (indented under spec.target.spec) for doctor render-tool probing tests.
func writeK8sConfig(t *testing.T, specBody string) string {
	t.Helper()
	yaml := `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutConfig
metadata:
  name: k8s
spec:
  target:
    kind: kubernetes
    ref: shop/prod/api
    criticality: medium
    spec:
      namespace: shop
      resource: deployment/api
` + specBody + `
  strategy:
    type: rolling
`
	p := filepath.Join(t.TempDir(), "rollops.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCLI_DoctorProbesKubectlOnly(t *testing.T) {
	app, buf, _ := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	var probed []string
	app.Doctor.ToolProbe = func(_ context.Context, name string, _ ...string) (string, error) {
		probed = append(probed, name)
		return name + " v1.0", nil
	}
	cfg := writeK8sConfig(t, "      manifestFrom:\n        kustomize: k8s/overlays/prod")
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "kubectl: ok (kubectl v1.0)") {
		t.Errorf("kubectl not probed: %q", out)
	}
	for _, p := range probed {
		if p == "helm" {
			t.Errorf("helm must not be probed for a kustomize-only config: %v", probed)
		}
	}
}

func TestCLI_DoctorProbesHelmWhenUsed(t *testing.T) {
	app, buf, _ := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	app.Doctor.ToolProbe = func(_ context.Context, name string, _ ...string) (string, error) {
		return name + " ok", nil
	}
	cfg := writeK8sConfig(t, "      manifestFrom:\n        helm:\n          chart: ./charts/api")
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "kubectl: ok") || !strings.Contains(out, "helm: ok") {
		t.Errorf("both kubectl and helm must be probed for a helm config: %q", out)
	}
}

func TestCLI_DoctorFailsMissingRenderTool(t *testing.T) {
	app, buf, _ := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	app.Doctor.ToolProbe = func(_ context.Context, name string, _ ...string) (string, error) {
		if name == "helm" {
			return "", errors.New("helm not found on PATH")
		}
		return name + " ok", nil
	}
	cfg := writeK8sConfig(t, "      helm:\n        chart: nginx\n        repo: https://charts.bitnami.com/bitnami")
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err == nil {
		t.Fatal("doctor must fail when a required render tool is missing")
	}
	if !strings.Contains(buf.String(), "helm: fail") {
		t.Errorf("doctor output = %q", buf.String())
	}
}

func TestCLI_DoctorNotify(t *testing.T) {
	app, buf, cfg := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	fn := &fakeNotifier{}
	app.Doctor.Notifier = fn
	app.Doctor.NotifyChannels = []string{"email"}
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fn.got == nil || fn.got.Kind != notify.Test {
		t.Fatalf("test event not sent, got %+v", fn.got)
	}
	if !strings.Contains(buf.String(), "notify: ok (email)") {
		t.Errorf("doctor output = %q", buf.String())
	}
}

func TestCLI_DoctorNotifyFails(t *testing.T) {
	app, buf, cfg := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	app.Doctor.Notifier = &fakeNotifier{err: errors.New("smtp connection refused")}
	app.Doctor.NotifyChannels = []string{"email"}
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err == nil {
		t.Fatal("doctor must fail when a notify channel fails")
	}
	if !strings.Contains(buf.String(), "notify: fail") {
		t.Errorf("doctor output = %q", buf.String())
	}
}

func TestCLI_DoctorNotifySkippedWhenUnconfigured(t *testing.T) {
	app, buf, cfg := newApp(t)
	app.Doctor.DBPath = filepath.Join(t.TempDir(), "doctor.db")
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !strings.Contains(buf.String(), "notify: skipped") {
		t.Errorf("doctor output = %q", buf.String())
	}
}

func TestCLI_DoctorDaemon(t *testing.T) {
	app, buf, cfg := newApp(t)
	var gotAddr, gotToken string
	app.Doctor = Doctor{
		DaemonAddr: "127.0.0.1:8090",
		Token:      "devtoken",
		Probe: func(_ context.Context, addr, token string) (string, error) {
			gotAddr, gotToken = addr, token
			return version.Version, nil
		},
	}
	if err := app.Run(context.Background(), []string{"doctor", cfg}); err != nil {
		t.Fatalf("doctor daemon: %v", err)
	}
	if gotAddr != "127.0.0.1:8090" || gotToken != "devtoken" {
		t.Fatalf("probe got addr=%q token=%q", gotAddr, gotToken)
	}
	if !strings.Contains(buf.String(), "daemon: ok") {
		t.Errorf("doctor output = %q", buf.String())
	}
}

const rolloutSetYAML = `
apiVersion: rollops.klarlabs.de/v1
kind: RolloutSet
metadata: { name: web }
generators:
  - list:
      elements:
        - { name: east }
        - { name: west }
template:
  spec:
    target:
      kind: fake
      ref: "web@{{name}}"
      criticality: low
      spec: { x: 1 }
    strategy: { type: rolling }
`

func TestCLI_PlanRolloutSetAndRefuseApply(t *testing.T) {
	app, buf, _ := newApp(t)
	path := filepath.Join(t.TempDir(), "web.yaml")
	if err := os.WriteFile(path, []byte(rolloutSetYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := app.Run(context.Background(), []string{"rollout", "plan", path}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "RolloutSet → 2 targets") || !strings.Contains(out, "web@east") || !strings.Contains(out, "web@west") {
		t.Fatalf("plan output = %q", out)
	}
	if err := app.Run(context.Background(), []string{"rollout", "apply", path}); err == nil || !strings.Contains(err.Error(), "RolloutSet") {
		t.Fatalf("apply want refuse, got %v", err)
	}
	buf.Reset()
	if err := app.Run(context.Background(), []string{"doctor", path}); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !strings.Contains(buf.String(), "2 rollout(s)") {
		t.Fatalf("doctor = %q", buf.String())
	}
}

// The daemon runs the rollouts, so a daemon on another version means this
// client's behaviour is not what is deploying. doctor fails on that, and says
// plainly when the daemon is too old to report a version at all.
func TestCLI_DoctorReportsDaemonVersionSkew(t *testing.T) {
	for name, tc := range map[string]struct {
		daemon string
		want   string
	}{
		"same version": {version.Version, "daemon: ok"},
		"skew":         {"v0.34.3", "daemon: fail"},
		"no version":   {"", "version not reported"},
	} {
		t.Run(name, func(t *testing.T) {
			app, buf, cfg := newApp(t)
			app.Doctor = Doctor{
				DaemonAddr: "127.0.0.1:8090",
				Probe:      func(_ context.Context, _, _ string) (string, error) { return tc.daemon, nil },
			}
			err := app.Run(context.Background(), []string{"doctor", cfg})
			if !strings.Contains(buf.String(), tc.want) {
				t.Fatalf("doctor output = %q, want %q", buf.String(), tc.want)
			}
			if wantErr := strings.Contains(tc.want, "fail"); wantErr != (err != nil) {
				t.Errorf("doctor err = %v, want failure=%v", err, wantErr)
			}
			if tc.daemon == version.Version && !strings.Contains(buf.String(), version.Version) {
				t.Errorf("a matching daemon should still report its version: %q", buf.String())
			}
		})
	}
}

func TestCLIApplyRefusesChangedPlan(t *testing.T) {
	var observations int
	target := &fakeTarget{observe: func() rollout.Fingerprint {
		observations++
		if observations > 1 {
			return rollout.Fingerprint{Value: "another-deployment"}
		}
		return rollout.Fingerprint{}
	}}
	app, _, path := newAppWithTarget(t, target, func() string { return "ro-stale" })
	err := app.Run(context.Background(), []string{"rollout", "apply", path})
	if !errors.Is(err, engine.ErrPlanChanged) {
		t.Fatalf("apply error = %v, want stale plan", err)
	}
	if target.applied != 0 {
		t.Fatalf("applied %d times after plan went stale", target.applied)
	}
}

func TestCLI_TopLevelDeliveryGuidesToV1(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    string
	}{
		{command: "apply", want: "rollops deploy"},
		{command: "approve", want: "rollops review"},
		{command: "reject", want: "rollops review"},
		{command: "abort", want: "rollops cancel"},
		{command: "fleet", want: "rollops history"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			app := &App{Ops: fleetOps{}}
			err := app.Run(t.Context(), []string{tt.command})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want guidance to %q", err, tt.want)
			}
		})
	}
}
