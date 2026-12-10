package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadWatchSpecs_TokenFileAndDeployKey(t *testing.T) {
	dir := t.TempDir()
	tokenFile := writeFile(t, dir, "token", "  ghp_secret\n")
	watch := writeFile(t, dir, "watch.json", `[
	  {"name":"a","url":"https://x/a","catalogEnvironmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003","tokenFile":"`+tokenFile+`"},
	  {"name":"b","url":"git@x:b","catalogEnvironmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d004","deployKeyPath":"/keys/b"}
	]`)
	specs, err := loadWatchSpecs(watch)
	if err != nil {
		t.Fatalf("loadWatchSpecs: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("want 2 specs, got %d", len(specs))
	}
	if specs[0].Auth.Token != "ghp_secret" { // trimmed
		t.Errorf("tokenFile token = %q", specs[0].Auth.Token)
	}
	if specs[1].Auth.DeployKeyPath != "/keys/b" {
		t.Errorf("deployKeyPath = %q", specs[1].Auth.DeployKeyPath)
	}
}

func TestLoadWatchSpecs_GitHubApp(t *testing.T) {
	dir := t.TempDir()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	keyFile := writeFile(t, dir, "app.pem", string(keyPEM))
	watch := writeFile(t, dir, "watch.json", `[
	  {"name":"a","url":"https://x/a","catalogEnvironmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003","githubAppId":"123","githubInstallationId":"456","githubAppPrivateKeyFile":"`+keyFile+`"}
	]`)
	specs, err := loadWatchSpecs(watch)
	if err != nil {
		t.Fatalf("loadWatchSpecs: %v", err)
	}
	if specs[0].Auth.TokenSource == nil {
		t.Fatal("github app config must set a TokenSource provider")
	}
	if specs[0].Auth.Token != "" {
		t.Errorf("github app must not set a static token, got %q", specs[0].Auth.Token)
	}
}

func TestLoadWatchSpecs_GitHubAppRequiresAllFields(t *testing.T) {
	dir := t.TempDir()
	watch := writeFile(t, dir, "watch.json", `[
	  {"name":"a","url":"https://x/a","catalogEnvironmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003","githubAppId":"123"}
	]`)
	if _, err := loadWatchSpecs(watch); err == nil {
		t.Fatal("partial github app config must error")
	}
}

func TestLoadWatchSpecsCatalogEnvironment(t *testing.T) {
	for _, tt := range []struct {
		name, environment string
		valid             bool
	}{
		{name: "catalog scope", environment: "env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003", valid: true},
		{name: "invalid catalog scope", environment: "prod"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := writeFile(t, t.TempDir(), "watch.json", `[{"name":"app","url":"https://example.test/rollouts","catalogEnvironmentId":"`+tt.environment+`","catalogMarkerOnly":true}]`)
			specs, err := loadWatchSpecs(file)
			if !tt.valid {
				if err == nil {
					t.Fatal("invalid environment ID enabled a Git watch")
				}
				return
			}
			if err != nil || len(specs) != 1 || string(specs[0].CatalogEnvironment) != tt.environment || !specs[0].CatalogMarkerOnly {
				t.Fatalf("watch config = %+v, error = %v", specs, err)
			}
		})
	}
}

func TestLoadWatchSpecsCatalogBatch(t *testing.T) {
	file := writeFile(t, t.TempDir(), "watch.json", `[{
		"name":"apps","url":"https://example.test/rollouts","catalogMode":"reconcile",
		"catalogBatch":[
			{"environmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003","path":"web.json"},
			{"environmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d004","path":"assets.json","catalogMode":"alert","catalogMarkerOnly":true}
		]
	}]`)
	specs, err := loadWatchSpecs(file)
	if err != nil || len(specs) != 1 {
		t.Fatalf("watch config = %+v, error = %v", specs, err)
	}
	members := specs[0].CatalogBatch
	if len(members) != 2 || members[0].Path != "web.json" ||
		members[1].Mode != "alert" || members[1].MarkerOnly == nil || !*members[1].MarkerOnly {
		t.Fatalf("batch watch did not retain member scope: %+v", members)
	}
}

func TestLoadWatchSpecsRejectsOriginalConfigWatch(t *testing.T) {
	file := writeFile(t, t.TempDir(), "watch.json", `[{
		"name":"checkout","url":"https://example.test/rollouts","path":"rollops.yaml"
	}]`)
	if _, err := loadWatchSpecs(file); err == nil || !strings.Contains(err.Error(), "catalogEnvironmentId") || !strings.Contains(err.Error(), "rollops migrate config") {
		t.Fatalf("load original watch = %v, want migration guidance", err)
	}
}

// ADR-0013: a watch's admission key comes from the operator's watch config as
// a mounted public key. It is checked when the config loads, and a private key
// stops the load rather than being trusted.
func TestLoadWatchSpecsAdmissionKeyFile(t *testing.T) {
	dir := t.TempDir()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public := writeFile(t, dir, "app.pub", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})))
	private := writeFile(t, dir, "app.key", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	spec := func(file string) string {
		return writeFile(t, dir, "watch.json", `[
		  {"name":"a","url":"https://x/a","catalogEnvironmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d003","admissionKeyFile":"`+file+`"},
		  {"name":"b","url":"https://x/b","catalogEnvironmentId":"env_0199f3c1-8a2e-7b3d-9f10-2c5ab4e7d004"}
		]`)
	}

	specs, err := loadWatchSpecs(spec(public))
	if err != nil {
		t.Fatalf("loadWatchSpecs: %v", err)
	}
	if specs[0].AdmissionKeyFile != public || specs[1].AdmissionKeyFile != "" {
		t.Fatalf("admission keys = %q, %q; want the key on watch a only", specs[0].AdmissionKeyFile, specs[1].AdmissionKeyFile)
	}
	for _, tt := range []struct{ name, file, refusal string }{
		{"a private key", private, "private key"},
		{"a missing key", filepath.Join(dir, "missing.pub"), "read admission key"},
		{"a relative path", "keys/app.pub", "absolute path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadWatchSpecs(spec(tt.file))
			if err == nil || !strings.Contains(err.Error(), `watch repo "a": admissionKeyFile`) || !strings.Contains(err.Error(), tt.refusal) {
				t.Fatalf("err = %v, want watch a's admissionKeyFile refused for %q", err, tt.refusal)
			}
		})
	}
}
