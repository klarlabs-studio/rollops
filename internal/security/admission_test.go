package security

import (
	"context"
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
	signatureErr   error
	attestations   string
	attestationErr error
	calls          []string
}

func (f *fakeCosign) run(_ context.Context, name string, args ...string) (string, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	switch args[0] {
	case "verify":
		if f.signatureErr != nil {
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
