package boot

import (
	"testing"
)

func TestDeclarationAdmissionFromEnvironment(t *testing.T) {
	const builder = "https://builder.example.test/slsa@"
	for _, tt := range []struct {
		name       string
		env        map[string]string
		configured bool
		sourceGate bool
	}{
		{name: "nothing configured", env: nil},
		{name: "signature key without builders", env: map[string]string{"ROLLOPS_COSIGN_KEY": "cosign.pub"}},
		{name: "builders without a key", env: map[string]string{"ROLLOPS_PROVENANCE_BUILDERS": builder}},
		{name: "half a keyless identity", env: map[string]string{
			"ROLLOPS_COSIGN_IDENTITY": "ci@example.test", "ROLLOPS_PROVENANCE_BUILDERS": builder,
		}},
		{name: "key and builders", configured: true, env: map[string]string{
			"ROLLOPS_COSIGN_KEY": "cosign.pub", "ROLLOPS_PROVENANCE_BUILDERS": builder,
		}},
		{name: "keyless identity and builders", configured: true, env: map[string]string{
			"ROLLOPS_COSIGN_IDENTITY": "ci@example.test", "ROLLOPS_COSIGN_ISSUER": "https://token.actions.githubusercontent.com",
			"ROLLOPS_PROVENANCE_BUILDERS": builder,
		}},
		{name: "with a source gate", configured: true, sourceGate: true, env: map[string]string{
			"ROLLOPS_COSIGN_KEY": "cosign.pub", "ROLLOPS_PROVENANCE_BUILDERS": builder,
			"ROLLOPS_SOURCE_GATES": "https://source-verifier.example.test", "ROLLOPS_SOURCE_KEYS": "E/ke5rX9+WmV4nRgD87kAwwfKDAiCx3mnRMfjHxFq0k=",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{Getenv: func(k string) string { return tt.env[k] }}
			got := c.DeclarationAdmission()
			if (got != nil) != tt.configured {
				t.Fatalf("DeclarationAdmission() = %+v, want configured=%v", got, tt.configured)
			}
			if got == nil {
				return
			}
			if !got.Configured() {
				t.Fatal("returned admission does not report itself configured")
			}
			if got.Signature.KeyPath != tt.env["ROLLOPS_COSIGN_KEY"] || got.Provenance.KeyPath != tt.env["ROLLOPS_COSIGN_KEY"] {
				t.Fatalf("signature and provenance authenticate differently: %+v", got)
			}
			if (got.SourceGate != nil) != tt.sourceGate {
				t.Fatalf("source gate = %+v, want present=%v", got.SourceGate, tt.sourceGate)
			}
			if got.SourceGate != nil && got.SourceGate.Provenance == nil {
				t.Fatal("source gate is not joined to the provenance verifier")
			}
		})
	}
}

// Admission decides on standard SLSA fields only. A builder's private
// extensions (here kiln's "reproved" flag, which the deploy-time gate can
// still require) never make a declaration admissible or inadmissible.
func TestDeclarationAdmissionIgnoresBuilderExtensions(t *testing.T) {
	env := map[string]string{
		"ROLLOPS_COSIGN_KEY": "cosign.pub", "ROLLOPS_PROVENANCE_BUILDERS": "https://builder.example.test/slsa@",
		"ROLLOPS_PROVENANCE_REQUIRE_REPROVED": "1",
	}
	got := Config{Getenv: func(k string) string { return env[k] }}.DeclarationAdmission()
	if got == nil {
		t.Fatal("admission not configured")
	}
	if got.Provenance.RequireReproved {
		t.Fatal("declaration admission requires a builder-specific extension")
	}
}
