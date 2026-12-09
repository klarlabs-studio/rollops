package boot

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/security"
)

func probeToken() string { return strings.Join([]string{"registry", "probe", "value"}, "-") }

// cosign gets registry credentials on the scanner's terms: only for the one
// credential host, and only if that host is a registry the catalog trusts.
func TestCosignRegistryAuthIsScopedLikeTheScanner(t *testing.T) {
	for _, tt := range []struct {
		name     string
		env      map[string]string
		wantHost string
		wantWarn bool
	}{
		{name: "no credentials", env: nil},
		{name: "credentials without a host", wantWarn: true, env: map[string]string{
			"ROLLOPS_REGISTRY_USER": "bot", "ROLLOPS_REGISTRY_TOKEN": probeToken(),
		}},
		{name: "host the catalog does not trust", wantWarn: true, env: map[string]string{
			"ROLLOPS_REGISTRY_USER": "bot", "ROLLOPS_REGISTRY_TOKEN": probeToken(),
			"ROLLOPS_REGISTRY_CREDENTIAL_HOST": "registry.example.test", "ROLLOPS_CATALOG_IMAGE_REGISTRIES": "ghcr.io",
		}},
		{name: "host in the catalog registries", wantHost: "ghcr.io", env: map[string]string{
			"ROLLOPS_REGISTRY_USER": "bot", "ROLLOPS_REGISTRY_TOKEN": probeToken(),
			"ROLLOPS_REGISTRY_CREDENTIAL_HOST": "ghcr.io", "ROLLOPS_CATALOG_IMAGE_REGISTRIES": "docker.io, ghcr.io",
		}},
		{name: "host with no catalog list", wantHost: "ghcr.io", env: map[string]string{
			"ROLLOPS_REGISTRY_TOKEN": probeToken(), "ROLLOPS_REGISTRY_CREDENTIAL_HOST": " ghcr.io ",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var log bytes.Buffer
			c := Config{Getenv: func(k string) string { return tt.env[k] }, Log: &log}
			env, cleanup, err := c.CosignEnvironment(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if strings.Contains(log.String(), probeToken()) {
				t.Fatal("the startup log carries the credential")
			}
			if tt.wantWarn != strings.Contains(log.String(), "warning") {
				t.Fatalf("log = %q, want a warning: %v", log.String(), tt.wantWarn)
			}
			if tt.wantHost == "" {
				if len(env) != 0 {
					t.Fatalf("cosign env = %v, want none", env)
				}
				return
			}
			if len(env) != 1 || !strings.HasPrefix(env[0], "DOCKER_CONFIG=") {
				t.Fatalf("cosign env = %v, want one DOCKER_CONFIG", env)
			}
			raw, err := os.ReadFile(filepath.Join(strings.TrimPrefix(env[0], "DOCKER_CONFIG="), "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"`+tt.wantHost+`"`) {
				t.Fatalf("docker config does not name %s", tt.wantHost)
			}
		})
	}
}

func TestCosignEnvironmentCleanupRemovesTheCredentials(t *testing.T) {
	env := map[string]string{"ROLLOPS_REGISTRY_TOKEN": probeToken(), "ROLLOPS_REGISTRY_CREDENTIAL_HOST": "ghcr.io"}
	c := Config{Getenv: func(k string) string { return env[k] }}
	got, cleanup, err := c.CosignEnvironment(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := strings.TrimPrefix(got[0], "DOCKER_CONFIG=")
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("credentials still on disk after cleanup: %v", err)
	}
}

// Every cosign run that admission and the artifact gate make carries the
// environment, so a private image verifies the same way on each path.
func TestCosignEnvReachesEveryVerifier(t *testing.T) {
	env := map[string]string{
		"ROLLOPS_COSIGN_KEY": "cosign.pub", "ROLLOPS_PROVENANCE_BUILDERS": "https://builder.example.test/slsa@",
		"ROLLOPS_SOURCE_KEYS": "E/ke5rX9+WmV4nRgD87kAwwfKDAiCx3mnRMfjHxFq0k=",
	}
	cosignEnv := []string{"DOCKER_CONFIG=/tmp/rollops-cosign-auth-test"}
	c := Config{Getenv: func(k string) string { return env[k] }, CosignEnv: cosignEnv}

	a := c.DeclarationAdmission()
	if a == nil {
		t.Fatal("admission not configured")
	}
	for name, got := range map[string][]string{
		"signature": a.Signature.Env, "provenance": a.Provenance.Env, "source gate": a.SourceGate.Env,
	} {
		if len(got) != 1 || got[0] != cosignEnv[0] {
			t.Errorf("admission %s env = %v, want %v", name, got, cosignEnv)
		}
	}

	gate, _ := c.artifactGate()
	if gate == nil {
		t.Fatal("artifact gate not configured")
	}
	if got := gateEnvs(gate.Verifier); len(got) != 3 {
		t.Fatalf("artifact gate verifiers carrying the env = %d, want 3", len(got))
	}
}

func gateEnvs(v security.ArtifactVerifier) [][]string {
	var out [][]string
	chain, ok := v.(security.ChainVerifier)
	if !ok {
		return nil
	}
	for _, v := range chain.Verifiers {
		switch v := v.(type) {
		case security.CosignVerifier:
			out = appendIf(out, v.Env)
		case security.ProvenanceVerifier:
			out = appendIf(out, v.Env)
		case security.SourceGateVerifier:
			out = appendIf(out, v.Env)
		}
	}
	return out
}

func appendIf(out [][]string, env []string) [][]string {
	if len(env) > 0 {
		out = append(out, env)
	}
	return out
}
