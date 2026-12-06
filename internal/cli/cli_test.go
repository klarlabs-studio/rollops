package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/version"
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

func newApp(t *testing.T) (*App, *bytes.Buffer, string) {
	t.Helper()
	var out bytes.Buffer
	path := filepath.Join(t.TempDir(), "rollops.yaml")
	if err := os.WriteFile(path, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return &App{Out: &out}, &out, path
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

func TestCLI_DoctorValidatesRolloutSet(t *testing.T) {
	app, buf, _ := newApp(t)
	path := filepath.Join(t.TempDir(), "web.yaml")
	if err := os.WriteFile(path, []byte(rolloutSetYAML), 0o644); err != nil {
		t.Fatal(err)
	}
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

func TestCLI_TopLevelDeliveryGuidesToV1(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    string
	}{
		{command: "apply", want: "rollops deploy"},
		{command: "approve", want: "rollops review"},
		{command: "reject", want: "rollops review"},
		{command: "abort", want: "rollops cancel"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			app := &App{}
			err := app.Run(t.Context(), []string{tt.command})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want guidance to %q", err, tt.want)
			}
		})
	}
}

func TestCLI_RetiredRolloutFleet(t *testing.T) {
	app := &App{}
	err := app.Run(t.Context(), []string{"rollout", "fleet", "web"})
	if err == nil || !strings.Contains(err.Error(), "use rollops fleet") {
		t.Fatalf("retired command failed without its v1 replacement: %v", err)
	}
}

func TestCLI_RetiresTheOriginalRolloutCommands(t *testing.T) {
	app, _, _ := newApp(t)
	for _, command := range []string{"plan", "apply", "status", "verify", "promote", "rollback", "approve", "reject", "pause", "resume", "abort"} {
		err := app.Run(t.Context(), []string{"rollout", command})
		if err == nil || !strings.Contains(err.Error(), "rollops migrate config") || !strings.Contains(err.Error(), "rollops target-history") {
			t.Errorf("rollout %s = %v, want the v1 migration and history commands", command, err)
		}
	}
}

func TestRootHelpTerminalBrand(t *testing.T) {
	for _, tt := range []struct {
		name        string
		args        []string
		interactive bool
		wantMark    bool
		wantUsage   bool
	}{
		{name: "interactive help", args: []string{"--help"}, interactive: true, wantMark: true, wantUsage: true},
		{name: "interactive without arguments", interactive: true, wantMark: true, wantUsage: true},
		{name: "redirected help", args: []string{"--help"}, wantUsage: true},
		{name: "interactive version", args: []string{"--version"}, interactive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			app := &App{Out: &out, Interactive: tt.interactive}
			if err := app.Run(t.Context(), tt.args); err != nil {
				t.Fatal(err)
			}
			if got := strings.HasPrefix(out.String(), "   ▄▄▄▄▄▄\n"); got != tt.wantMark {
				t.Errorf("logo shown = %v, want %v", got, tt.wantMark)
			}
			if got := strings.Contains(out.String(), "rollops <command> [args]\n"); got != tt.wantUsage {
				t.Errorf("root usage shown = %v, want %v", got, tt.wantUsage)
			}
			if !tt.wantUsage && out.String() != version.String()+"\n" {
				t.Errorf("version output = %q", out.String())
			}
		})
	}
}
