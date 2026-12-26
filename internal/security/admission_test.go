package security

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/provenance"
)

// The kiln contract fixture was built from this source.
const (
	fixtureRevision = "c3f7aca23fa4bfa8d65b3741f46c509713cd618e"
	fixtureRepo     = "https://github.com/felixgeelhaar/glossa"
	fixtureLocator  = "ghcr.io/felixgeelhaar/glossa@sha256:0c96be47dfb2eab00591ffaa079c469ab09803f73e357aec9a42802909e232b5"
)

// fakeCosign answers `cosign verify` and `cosign verify-attestation` the way
// the binary does, so admission is tested without a registry.
type fakeCosign struct {
	signatureErr error
	// signatureOut replaces cosign's output on a failed verify.
	signatureOut   string
	attestations   string
	attestationErr error
	calls          []string
}

func (f *fakeCosign) run(_ context.Context, name string, args ...string) (string, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	switch args[0] {
	case "verify":
		if f.signatureErr != nil {
			if f.signatureOut != "" {
				return f.signatureOut, f.signatureErr
			}
			return "Error: no matching signatures", f.signatureErr
		}
		return "verified", nil
	case "verify-attestation":
		if f.attestationErr != nil {
			return "Error: no matching attestations", f.attestationErr
		}
		return f.attestations, nil
	}
	return "", errors.New("unexpected cosign command " + args[0])
}

func admissionWith(f *fakeCosign, builders ...string) DeclarationAdmission {
	return DeclarationAdmission{
		Signature:  CosignVerifier{KeyPath: "cosign.pub", Run: f.run},
		Provenance: ProvenanceVerifier{KeyPath: "cosign.pub", AllowedBuilders: builders, Run: f.run},
	}
}

func TestDeclarationAdmission(t *testing.T) {
	source := provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision}
	for _, tt := range []struct {
		name     string
		cosign   func(t *testing.T) *fakeCosign
		builders []string
		source   func(provenance.SourceRevision) provenance.SourceRevision
		want     string // verdict substring when admitted, error substring otherwise
		admitted bool
	}{
		{
			name:     "kiln build of the declared commit",
			cosign:   func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			builders: []string{kilnBuilder},
			want:     "built by https://github.com/klarlabs-studio/kiln@v0.1.0 from c3f7aca",
			admitted: true,
		},
		{
			name:     "repository written as owner/name",
			cosign:   func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			builders: []string{kilnBuilder},
			source: func(s provenance.SourceRevision) provenance.SourceRevision {
				s.Repository = "felixgeelhaar/glossa"
				return s
			},
			want:     "built by",
			admitted: true,
		},
		{
			name:     "repository with .git suffix and different case",
			cosign:   func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			builders: []string{kilnBuilder},
			source: func(s provenance.SourceRevision) provenance.SourceRevision {
				s.Repository = "https://GitHub.com/FelixGeelhaar/glossa.git"
				return s
			},
			want:     "built by",
			admitted: true,
		},
		{
			name: "unsigned image",
			cosign: func(t *testing.T) *fakeCosign {
				return &fakeCosign{signatureErr: errors.New("exit 1"), attestations: envelope(t, kilnFixture(t))}
			},
			builders: []string{kilnBuilder},
			want:     "signature",
		},
		{
			name:     "no provenance",
			cosign:   func(*testing.T) *fakeCosign { return &fakeCosign{attestationErr: errors.New("exit 1")} },
			builders: []string{kilnBuilder},
			want:     "provenance",
		},
		{
			name:     "untrusted builder",
			cosign:   func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			builders: []string{"https://github.com/someone-else/builder@"},
			want:     "not an allowed builder",
		},
		{
			name:     "built from another commit",
			cosign:   func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			builders: []string{kilnBuilder},
			source: func(s provenance.SourceRevision) provenance.SourceRevision {
				s.Revision = "0123456789abcdef0123456789abcdef01234567"
				return s
			},
			want: "built from c3f7aca, not the declared 0123456",
		},
		{
			name:     "built from another repository",
			cosign:   func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			builders: []string{kilnBuilder},
			source: func(s provenance.SourceRevision) provenance.SourceRevision {
				s.Repository = "https://github.com/Nox-HQ/nox-intelligence"
				return s
			},
			want: "not the declared repository",
		},
		{
			name:   "no builder policy",
			cosign: func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			want:   "not configured",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := tt.cosign(t)
			src := source
			if tt.source != nil {
				src = tt.source(src)
			}
			verdict, err := admissionWith(fake, tt.builders...).Admit(t.Context(), fixtureLocator, src)
			if tt.admitted {
				if err != nil || !strings.Contains(verdict, tt.want) {
					t.Fatalf("Admit = %q, %v; want verdict containing %q", verdict, err, tt.want)
				}
				for _, call := range fake.calls {
					if !strings.HasSuffix(call, " "+fixtureLocator) {
						t.Errorf("cosign was asked about %q, not the pinned locator", call)
					}
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Admit = %q, %v; want refusal containing %q", verdict, err, tt.want)
			}
		})
	}
}

func TestDeclarationAdmissionUnauthenticatedIsNotConfigured(t *testing.T) {
	a := DeclarationAdmission{Provenance: ProvenanceVerifier{AllowedBuilders: []string{kilnBuilder}}}
	if a.Configured() {
		t.Fatal("admission without a key or identity reported itself configured")
	}
	_, err := a.Admit(t.Context(), fixtureLocator, provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision})
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("Admit = %v, want not configured", err)
	}
}

// Image automation knows the image and the repository it should come from, but
// not the commit: admission reports the commit the trusted build names.
func TestDeclarationAdmissionDiscoversTheBuiltCommit(t *testing.T) {
	for _, tt := range []struct {
		name       string
		cosign     func(t *testing.T) *fakeCosign
		repository string
		revision   string
		refusal    string
	}{
		{
			name:       "trusted build of the repository",
			cosign:     func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			repository: fixtureRepo,
			revision:   fixtureRevision,
		},
		{
			name:       "trusted build of another repository",
			cosign:     func(t *testing.T) *fakeCosign { return &fakeCosign{attestations: envelope(t, kilnFixture(t))} },
			repository: "https://github.com/Nox-HQ/nox-intelligence",
			refusal:    "not the declared repository",
		},
		{
			name: "unsigned",
			cosign: func(t *testing.T) *fakeCosign {
				return &fakeCosign{signatureErr: errors.New("exit 1"), attestations: envelope(t, kilnFixture(t))}
			},
			repository: fixtureRepo,
			refusal:    "signature",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			revision, verdict, err := admissionWith(tt.cosign(t), kilnBuilder).AdmitBuilt(t.Context(), fixtureLocator, tt.repository)
			if tt.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) {
					t.Fatalf("AdmitBuilt = %q, %q, %v; want refusal %q", revision, verdict, err, tt.refusal)
				}
				return
			}
			if err != nil || revision != tt.revision || !strings.Contains(verdict, "built by") {
				t.Fatalf("AdmitBuilt = %q, %q, %v; want revision %s", revision, verdict, err, tt.revision)
			}
		})
	}
}

// Image automation proposes only what registration will admit: with a source
// gate configured, a trusted build without a gate summary is not proposed.
func TestDeclarationAdmissionGatesTheBuiltCommitLikeTheDeclaredOne(t *testing.T) {
	f := &fakeCosign{attestations: envelope(t, kilnFixture(t))}
	a := admissionWith(f, kilnBuilder)
	a.SourceGate = &SourceGateVerifier{PublicKeys: []string{"E/ke5rX9+WmV4nRgD87kAwwfKDAiCx3mnRMfjHxFq0k="}, Run: f.run}

	revision, verdict, err := a.AdmitBuilt(t.Context(), fixtureLocator, fixtureRepo)
	if err == nil || !strings.Contains(err.Error(), "source gate") {
		t.Fatalf("AdmitBuilt = %q, %q, %v; want a source gate refusal", revision, verdict, err)
	}
	if _, err := a.Admit(t.Context(), fixtureLocator, provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision}); err == nil || !strings.Contains(err.Error(), "source gate") {
		t.Fatalf("Admit = %v; want the same source gate refusal", err)
	}
}

// otherBuilder is a second, independent SLSA v1 producer. Its statement is
// built here from the spec, with none of kiln's extensions, so the test shows
// that admission depends on the standard fields alone.
const otherBuilder = "https://github.com/slsa-framework/slsa-github-generator/.github/workflows/generator_container_slsa3.yml@refs/tags/v2.1.0"

func otherProducerStatement(t *testing.T) []byte {
	t.Helper()
	stmt := map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"predicateType": SLSAPredicateType,
		"subject": []map[string]any{{
			"name":   "ghcr.io/felixgeelhaar/glossa",
			"digest": map[string]string{"sha256": strings.TrimPrefix(fixtureLocator[strings.Index(fixtureLocator, "@")+1:], "sha256:")},
		}},
		"predicate": map[string]any{
			"buildDefinition": map[string]any{
				"buildType": "https://slsa-framework.github.io/github-actions-buildtypes/workflow/v1",
				"resolvedDependencies": []map[string]any{{
					"uri":    "git+https://github.com/felixgeelhaar/glossa@refs/tags/v1.0.0",
					"digest": map[string]string{"gitCommit": fixtureRevision},
				}},
			},
			"runDetails": map[string]any{"builder": map[string]string{"id": otherBuilder}},
		},
	}
	data, err := json.Marshal(stmt)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Admission trusts builders by configuration only: each producer is admitted
// when its builder ID is configured and refused when only the other is.
func TestDeclarationAdmissionIsBuilderNeutral(t *testing.T) {
	source := provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision}
	for _, tt := range []struct {
		name      string
		statement func(*testing.T) []byte
		builders  []string
		refusal   string
	}{
		{name: "other producer, its builder configured", statement: otherProducerStatement, builders: []string{otherBuilder}},
		{name: "other producer, only kiln configured", statement: otherProducerStatement, builders: []string{kilnBuilder}, refusal: "not an allowed builder"},
		{name: "kiln, only the other producer configured", statement: kilnFixture, builders: []string{otherBuilder}, refusal: "not an allowed builder"},
		{name: "other producer, both configured", statement: otherProducerStatement, builders: []string{kilnBuilder, otherBuilder}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCosign{attestations: envelope(t, tt.statement(t))}
			verdict, err := admissionWith(f, tt.builders...).Admit(t.Context(), fixtureLocator, source)
			if tt.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) {
					t.Fatalf("Admit = %q, %v; want refusal %q", verdict, err, tt.refusal)
				}
				return
			}
			if err != nil || !strings.Contains(verdict, "from c3f7aca") {
				t.Fatalf("Admit = %q, %v; want admitted", verdict, err)
			}
			revision, _, err := admissionWith(f, tt.builders...).AdmitBuilt(t.Context(), fixtureLocator, fixtureRepo)
			if err != nil || revision != fixtureRevision {
				t.Fatalf("AdmitBuilt = %q, %v; want %s", revision, err, fixtureRevision)
			}
		})
	}
}

// Keyless admission passes the configured signer identity and OIDC issuer to
// every cosign call, and never a key.
func TestDeclarationAdmissionKeyless(t *testing.T) {
	const (
		identity = "https://github.com/felixgeelhaar/glossa/.github/workflows/release.yml@refs/tags/v1.0.0"
		issuer   = "https://token.actions.githubusercontent.com"
	)
	f := &fakeCosign{attestations: envelope(t, otherProducerStatement(t))}
	a := DeclarationAdmission{
		Signature:  CosignVerifier{CertIdentity: identity, CertOIDCIssuer: issuer, Run: f.run},
		Provenance: ProvenanceVerifier{CertIdentity: identity, CertOIDCIssuer: issuer, AllowedBuilders: []string{otherBuilder}, Run: f.run},
	}
	if !a.Configured() {
		t.Fatal("keyless admission with a builder policy is not configured")
	}
	if _, err := a.Admit(t.Context(), fixtureLocator, provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision}); err != nil {
		t.Fatalf("Admit = %v", err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("cosign calls = %q, want signature and attestation", f.calls)
	}
	for _, call := range f.calls {
		if !strings.Contains(call, "--certificate-identity "+identity) || !strings.Contains(call, "--certificate-oidc-issuer "+issuer) || strings.Contains(call, "--key") {
			t.Errorf("cosign call %q does not verify the keyless identity alone", call)
		}
	}
}

// #397: an expired registry credential was reported as "signature does not
// verify", but nothing was verified: the registry refused access. The release
// is still refused, as what it is, with the likely cause.
func TestDeclarationAdmissionNamesARegistryRefusal(t *testing.T) {
	source := provenance.SourceRevision{Provider: "git", Repository: fixtureRepo, Revision: fixtureRevision}
	for _, tt := range []struct {
		name    string
		out     string
		refused bool
	}{
		{"denied token", "Error: GET https://ghcr.io/token?scope=repository%3Afelixgeelhaar%2Fglossa%3Apull&service=ghcr.io: DENIED: denied\nerror during command execution: GET https://ghcr.io/token?scope=repository%3Afelixgeelhaar%2Fglossa%3Apull&service=ghcr.io: DENIED: denied", true},
		{"unauthorized", "Error: GET https://registry.example.test/v2/shop/manifests/sha256:0c96: UNAUTHORIZED: authentication required; [map[Action:pull Class: Name:shop Type:repository]]", true},
		{"401 without a body", "Error: GET https://registry.example.test/v2/shop/manifests/sha256:0c96: unexpected status code 401 Unauthorized (HEAD responses have no body, use GET for details)", true},
		{"403 without a body", "Error: GET https://registry.example.test/v2/shop/manifests/sha256:0c96: unexpected status code 403 Forbidden (HEAD responses have no body, use GET for details)", true},
		{"no signature", "Error: no matching signatures: invalid signature when validating ASN.1 encoded signature", false},
		{"unsigned image", "Error: no signatures found", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeCosign{signatureErr: errors.New("exit status 1"), signatureOut: tt.out, attestations: envelope(t, kilnFixture(t))}
			a := admissionWith(fake, kilnBuilder)
			_, admitErr := a.Admit(t.Context(), fixtureLocator, source)
			_, _, builtErr := a.AdmitBuilt(t.Context(), fixtureLocator, fixtureRepo)
			for name, err := range map[string]error{"Admit": admitErr, "AdmitBuilt": builtErr} {
				if err == nil {
					t.Fatalf("%s admitted an image cosign could not verify", name)
				}
				if got := errors.Is(err, ErrRegistryRefused); got != tt.refused {
					t.Fatalf("%s: errors.Is(%v, ErrRegistryRefused) = %v, want %v", name, err, got, tt.refused)
				}
				msg := err.Error()
				if tt.refused {
					for _, want := range []string{"the registry refused access", "credential"} {
						if !strings.Contains(msg, want) {
							t.Errorf("%s: %q does not say %q", name, msg, want)
						}
					}
					if strings.Contains(msg, "signature does not verify") {
						t.Errorf("%s: %q still blames the signature", name, msg)
					}
				} else if !strings.Contains(msg, "signature does not verify") {
					t.Errorf("%s: %q, want a signature failure", name, msg)
				}
			}
		})
	}
}
