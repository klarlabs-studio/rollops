package migrate_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/app/migrate"
)

func TestTranslateSSHFileBinding(t *testing.T) {
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	pin := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.bin"), []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, change, loss string
		value              any
	}{
		{name: "ready"},
		{name: "invalid host key", change: "hostKey", value: "invalid", loss: "spec.target.spec.hostKey"},
		{name: "insecure host key check", change: "insecureSkipHostKeyCheck", value: true, loss: "spec.target.spec"},
		{name: "inline key path", change: "privateKeyPath", value: "/home/user/.ssh/key", loss: "spec.target.spec.privateKeyPath"},
		{name: "stamp overwrites payload", change: "stampPath", value: "/srv/./app.bin", loss: "spec.target.spec"},
		{name: "non-string port", change: "port", value: 2222, loss: "spec.target.spec.port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := minimal()
			cfg.Spec.Target.Kind = "ssh"
			cfg.Spec.Target.Spec = map[string]any{
				"host": "edge.example", "port": "2222", "user": "deploy",
				"deployPath": "/srv/app.bin", "stampPath": "/srv/app.stamp",
				"hostKey":        pin + " private inventory comment",
				"privateKeyPath": "secret:edge-key-path", "healthCmd": "systemctl is-active app",
			}
			if tc.change != "" {
				cfg.Spec.Target.Spec[tc.change] = tc.value
			}
			opts := options()
			opts.ConfigRoot = root
			opts.FileArtifactPath = "app.bin"
			bundle, err := migrate.TranslateRolloutConfig(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if tc.loss != "" {
				if len(bundle.Losses) != 1 || bundle.Losses[0].Field != tc.loss ||
					bundle.Artifact != nil || len(bundle.Environments[0].Targets) != 0 {
					t.Fatalf("expected blocking migration loss: %+v", bundle)
				}
				return
			}
			if len(bundle.Losses) != 0 || bundle.Artifact == nil || len(bundle.Environments[0].Targets) != 1 {
				t.Fatalf("expected a deployable SSH migration: %+v", bundle)
			}
			target := bundle.Environments[0].Targets[0]
			spec, err := deploy.FileTargetSpec(target)
			if err != nil || target.Driver != "ssh" || spec["hostKey"] != pin ||
				spec["privateKeyPath"] != "secret:edge-key-path" || spec["port"] != "2222" ||
				spec["healthCmd"] != "systemctl is-active app" || spec["stampPath"] != "/srv/app.stamp" {
				t.Fatalf("unexpected SSH target options: %+v, %v", spec, err)
			}
		})
	}
}
