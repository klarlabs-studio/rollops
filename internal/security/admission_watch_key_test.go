package security

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/provenance"
)

var errNoMatch = errors.New("exit status 1")

var fixtureSource = provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision}

// ADR-0013: a watch's key authenticates that watch's declarations with that key
// alone. The fleet key and any keyless identity are not consulted, and the
// builder policy is unchanged.
func TestWithKeyVerifiesWithTheWatchKeyAlone(t *testing.T) {
	f := &fakeCosign{attestations: envelope(t, kilnFixture(t))}
	fleet := admissionWith(f, kilnBuilder)
	fleet.Signature.CertIdentity, fleet.Signature.CertOIDCIssuer = "someone", "https://issuer.example.test"
	fleet.Provenance.CertIdentity, fleet.Provenance.CertOIDCIssuer = "someone", "https://issuer.example.test"

	watch := fleet.WithKey("/etc/rollops/watch-keys/app.pub")
	if !watch.Configured() {
		t.Fatal("a watch key with the fleet builder policy is not configured")
	}
	if _, err := watch.Admit(t.Context(), fixtureLocator, fixtureSource); err != nil {
		t.Fatalf("Admit = %v", err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("cosign calls = %q, want signature and attestation", f.calls)
	}
	for _, call := range f.calls {
		if !strings.Contains(call, "--key /etc/rollops/watch-keys/app.pub") || strings.Contains(call, "cosign.pub") || strings.Contains(call, "--certificate-identity") {
			t.Errorf("cosign call %q does not verify with the watch key alone", call)
		}
	}
	if got := watch.Provenance.AllowedBuilders; len(got) != 1 || got[0] != kilnBuilder {
		t.Fatalf("builders = %q, want the fleet's", got)
	}
}

// The default path is unchanged: deriving a watch's admission does not alter
// the fleet admission other watches keep using.
func TestWithKeyLeavesTheFleetAdmissionUnchanged(t *testing.T) {
	f := &fakeCosign{attestations: envelope(t, kilnFixture(t))}
	fleet := admissionWith(f, kilnBuilder)
	fleet.SourceGate = &SourceGateVerifier{PublicKeys: []string{"gate"}, Provenance: &fleet.Provenance, Run: f.run}
	_ = fleet.WithKey("watch.pub")

	if fleet.Signature.KeyPath != "cosign.pub" || fleet.Provenance.KeyPath != "cosign.pub" || fleet.SourceGate.Provenance.KeyPath != "cosign.pub" {
		t.Fatalf("fleet admission changed: signature %q, provenance %q, gate provenance %q",
			fleet.Signature.KeyPath, fleet.Provenance.KeyPath, fleet.SourceGate.Provenance.KeyPath)
	}
}

// The source gate joins its verdict to the provenance the watch key verified,
// never to the fleet's.
func TestWithKeyJoinsTheSourceGateToTheWatchKeysProvenance(t *testing.T) {
	f := &fakeCosign{attestations: envelope(t, kilnFixture(t))}
	fleet := admissionWith(f, kilnBuilder)
	fleet.SourceGate = &SourceGateVerifier{PublicKeys: []string{"gate"}, Provenance: &fleet.Provenance, Run: f.run}

	watch := fleet.WithKey("watch.pub")
	if watch.SourceGate == fleet.SourceGate || watch.SourceGate.Provenance != &watch.Provenance {
		t.Fatal("the watch's source gate is not joined to the watch's own provenance")
	}
	if watch.SourceGate.Provenance.KeyPath != "watch.pub" {
		t.Fatalf("gate provenance key = %q, want the watch key", watch.SourceGate.Provenance.KeyPath)
	}
}

// A signature the watch key does not verify is refused. Nothing falls back to
// the fleet key.
func TestWithKeyRefusesAKeyMismatch(t *testing.T) {
	f := &fakeCosign{signatureErr: errNoMatch, attestations: envelope(t, kilnFixture(t))}
	watch := admissionWith(f, kilnBuilder).WithKey("watch.pub")

	if _, err := watch.Admit(t.Context(), fixtureLocator, fixtureSource); err == nil || !strings.Contains(err.Error(), "signature does not verify") {
		t.Fatalf("Admit = %v, want a signature refusal", err)
	}
	if _, _, err := watch.AdmitBuilt(t.Context(), fixtureLocator, fixtureRepo); err == nil || !strings.Contains(err.Error(), "signature does not verify") {
		t.Fatalf("AdmitBuilt = %v, want a signature refusal", err)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "cosign.pub") {
			t.Fatalf("cosign call %q fell back to the fleet key", call)
		}
	}
}

// A watch key is a public key in a file the operator mounts. A private key, an
// empty file or anything else is refused when the watch configuration loads.
func TestCheckPublicKeyFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	// Private keys are generated here, never written into the source.
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block := func(kind string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	for _, tt := range []struct {
		name, path, refusal string
	}{
		{"a public key", write("ok.pub", public), ""},
		{"an encrypted cosign private key", write("cosign.key", block("ENCRYPTED SIGSTORE PRIVATE KEY", pkcs8)), "private key"},
		{"a PKCS#8 private key", write("pkcs8.pem", block("PRIVATE KEY", pkcs8)), "private key"},
		{"a public key bundled with a private one", write("both.pem", public+block("EC PRIVATE KEY", pkcs8)), "private key"},
		{"no key", write("empty.pub", ""), "no PEM public key"},
		{"a certificate", write("cert.pem", block("CERTIFICATE", der)), "no PEM public key"},
		{"a malformed public key", write("bad.pub", block("PUBLIC KEY", []byte("not a key"))), "parse"},
		{"a missing file", filepath.Join(dir, "missing.pub"), "read"},
		{"a relative path", "keys/app.pub", "absolute path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckPublicKeyFile(tt.path)
			if tt.refusal == "" {
				if err != nil {
					t.Fatalf("CheckPublicKeyFile = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.refusal) {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tt.refusal)
			}
		})
	}
}
