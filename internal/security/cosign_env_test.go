package security

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/provenance"
)

// probeToken is assembled at runtime so no credential-shaped literal sits in
// the source.
func probeToken() string { return strings.Join([]string{"registry", "probe", "value"}, "-") }

// stubCosign puts a cosign on PATH that records its environment and argv and
// exits successfully, so the real exec path is what is tested.
func stubCosign(t *testing.T) (envFile, argsFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the cosign stub is a POSIX shell script")
	}
	bin := t.TempDir()
	envFile = filepath.Join(bin, "env.txt")
	argsFile = filepath.Join(bin, "args.txt")
	script := "#!/bin/sh\nenv > '" + envFile + "'\nprintf '%s\\n' \"$@\" >> '" + argsFile + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "cosign"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return envFile, argsFile
}

func TestRegistryAuthWritesAPrivateDockerConfig(t *testing.T) {
	auth := RegistryAuth{Host: "ghcr.io", Username: "rollops-bot", Password: probeToken()}
	dir, err := auth.WriteDockerConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("config dir mode = %o, want 700", got)
	}
	file := filepath.Join(dir, "config.json")
	info, err = os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("config.json mode = %o, want 600", got)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auths) != 1 {
		t.Fatalf("credentials are offered to %d registries, want only ghcr.io", len(cfg.Auths))
	}
	decoded, err := base64.StdEncoding.DecodeString(cfg.Auths["ghcr.io"].Auth)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != "rollops-bot:"+probeToken() {
		t.Fatal("ghcr.io entry does not carry the configured credentials")
	}
}

func TestRegistryAuthRefusesAHostThatIsNotABareRegistry(t *testing.T) {
	for _, host := range []string{"", "https://ghcr.io", "ghcr.io/owner", "user@ghcr.io", "ghcr .io"} {
		auth := RegistryAuth{Host: host, Username: "u", Password: probeToken()}
		_, err := auth.WriteDockerConfig(t.TempDir())
		if err == nil {
			t.Fatalf("host %q accepted", host)
		}
		if strings.Contains(err.Error(), probeToken()) {
			t.Fatalf("error leaks the credential: %v", err)
		}
	}
}

// Declaration admission and the artifact gate shell out to cosign. A private
// image needs registry credentials, and they reach cosign only through a
// private DOCKER_CONFIG: never on argv, which any process can read, and never
// through the daemon's own environment.
func TestCosignRunsWithThePrivateDockerConfigAndNoSecretInItsArguments(t *testing.T) {
	t.Setenv("ROLLOPS_REGISTRY_TOKEN", probeToken())
	t.Setenv("ROLLOPS_ADMIN_TOKEN", probeToken())
	dir, err := RegistryAuth{Host: "ghcr.io", Username: "rollops-bot", Password: probeToken()}.WriteDockerConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"DOCKER_CONFIG=" + dir}

	for _, tt := range []struct {
		name string
		run  func(ctx context.Context)
	}{
		{name: "signature", run: func(ctx context.Context) {
			_, _, _ = CosignVerifier{KeyPath: "cosign.pub", Env: env}.Verify(ctx, fixtureLocator)
		}},
		{name: "provenance", run: func(ctx context.Context) {
			_, _ = ProvenanceVerifier{KeyPath: "cosign.pub", Env: env}.statements(ctx, fixtureLocator)
		}},
		{name: "provenance gate", run: func(ctx context.Context) {
			_, _, _ = ProvenanceVerifier{KeyPath: "cosign.pub", Env: env}.Verify(ctx, fixtureLocator)
		}},
		{name: "source gate", run: func(ctx context.Context) {
			_, _, _ = SourceGateVerifier{PublicKeys: []string{"k"}, Env: env}.Verify(ctx, fixtureLocator)
		}},
		{name: "admission", run: func(ctx context.Context) {
			a := DeclarationAdmission{
				Signature:  CosignVerifier{KeyPath: "cosign.pub", Env: env},
				Provenance: ProvenanceVerifier{KeyPath: "cosign.pub", Env: env, AllowedBuilders: []string{"b"}},
			}
			_, _ = a.Admit(ctx, fixtureLocator, provenance.SourceRevision{Repository: fixtureRepo, Revision: fixtureRevision})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			envFile, argsFile := stubCosign(t)
			tt.run(context.Background())

			args, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("cosign did not run: %v", err)
			}
			if strings.Contains(string(args), probeToken()) {
				t.Fatal("a credential is on cosign's command line")
			}
			got, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(got), "\n")
			if !hasLine(lines, "DOCKER_CONFIG="+dir) {
				t.Fatalf("cosign ran without DOCKER_CONFIG=%s", dir)
			}
			if strings.Contains(string(got), probeToken()) {
				t.Fatal("cosign inherited a credential through its environment")
			}
		})
	}
}

func hasLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}
