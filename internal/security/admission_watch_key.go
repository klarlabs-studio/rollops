package security

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WithKey returns the admission one watch uses when the operator gives that
// watch its own public key (ADR-0013). It authenticates the signature and the
// provenance with keyPath alone: the fleet key and any keyless identity are not
// consulted, so the watch key never widens what the fleet admits, and the
// fleet key never vouches for this watch. The builder policy and the source
// gate stay as configured, and the source gate joins its verdict to the
// provenance the watch key verified.
//
// The receiver is not changed; other watches keep the fleet admission.
func (a DeclarationAdmission) WithKey(keyPath string) *DeclarationAdmission {
	keyed := a
	keyed.Signature.KeyPath, keyed.Signature.CertIdentity, keyed.Signature.CertOIDCIssuer = keyPath, "", ""
	keyed.Provenance.KeyPath, keyed.Provenance.CertIdentity, keyed.Provenance.CertOIDCIssuer = keyPath, "", ""
	if a.SourceGate != nil {
		gate := *a.SourceGate
		gate.Provenance = &keyed.Provenance
		keyed.SourceGate = &gate
	}
	return &keyed
}

// CheckPublicKeyFile checks a watch admission key before the daemon trusts it:
// an absolute path to a readable file holding exactly one PEM "PUBLIC KEY"
// that parses, and no private key of any kind. The operator mounts it, for
// example from a ConfigMap; a declaration in Git can never name one.
func CheckPublicKeyFile(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("admission key %q must be an absolute path to a mounted public key", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read admission key: %w", err)
	}
	if strings.Contains(string(raw), "PRIVATE KEY") {
		return errors.New("admission key file holds a private key; mount the public key only")
	}
	var public *pem.Block
	for rest := raw; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "PUBLIC KEY" {
			continue
		}
		if public != nil {
			return errors.New("admission key file holds more than one public key; give a watch exactly one")
		}
		public = block
	}
	if public == nil {
		return fmt.Errorf("admission key %s holds no PEM public key", path)
	}
	if _, err := x509.ParsePKIXPublicKey(public.Bytes); err != nil {
		return fmt.Errorf("admission key %s: parse public key: %w", path, err)
	}
	return nil
}
