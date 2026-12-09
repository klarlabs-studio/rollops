// Package boot assembles the production engine options shared by rollopsd and
// the one-shot CLI. The two paths must not diverge: a freeze, secret provider,
// audit trail, or governance gate that exists only on the daemon is a bypass.
package boot

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/secrets"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store"
)

// Getenv is os.Getenv, injectable in tests.
type Getenv func(string) string

// Config is the process-wide wiring for a production Engine.
type Config struct {
	Getenv Getenv
	Store  store.Store
	Log    io.Writer // startup notes; nil discards
	// CosignEnv is extra environment for every cosign run the artifact gate
	// and declaration admission make: the DOCKER_CONFIG from
	// CosignEnvironment. Nil leaves cosign on the user's own Docker config,
	// which is what the one-shot CLI wants.
	CosignEnv []string
}

func (c Config) getenv(key string) string {
	if c.Getenv == nil {
		return ""
	}
	return c.Getenv(key)
}

func (c Config) logf(format string, args ...any) {
	if c.Log == nil {
		return
	}
	_, _ = fmt.Fprintf(c.Log, format, args...)
}

// Options builds the engine option set the daemon and one-shot CLI share.
// It restores a persisted freeze so a restart cannot silently lift the
// kill-switch. Returns an error if the freeze row cannot be read.
func (c Config) Options(ctx context.Context) ([]engine.Option, error) {
	if c.Store == nil {
		return nil, fmt.Errorf("boot: store is required")
	}

	fz := security.NewFreeze()
	rec, err := c.Store.LoadFreeze(ctx)
	if err != nil {
		return nil, fmt.Errorf("boot: load freeze: %w", err)
	}
	if rec.Active {
		fz.Engage(rec.By, rec.Reason)
		c.logf("rollops: freeze restored (%s)\n", rec.Reason)
	}

	st := c.Store
	guard := &security.Guardrails{
		Floor:      security.DefaultPolicyFloor(),
		Freeze:     fz,
		AgentLimit: security.NewAgentLimiter(20, time.Minute),
		// The persisted row is the freeze; memory is only this process's copy.
		FreezeSource: func(ctx context.Context) (bool, string, error) {
			rec, err := st.LoadFreeze(ctx)
			return rec.Active, rec.Reason, err
		},
	}

	owner := c.getenv("ROLLOPS_INSTANCE_ID")
	if owner == "" {
		owner = "rollopsd"
	}

	prov, err := secrets.FromEnv(c.getenv)
	if err != nil {
		return nil, fmt.Errorf("boot: secrets: %w", err)
	}

	opts := []engine.Option{
		engine.WithAudit(audit.New(logOrDiscard(c.Log))),
		engine.WithGuardrails(guard),
		engine.WithSecrets(prov),
		engine.WithLeaseOwner(owner),
	}
	if c.getenv("VAULT_ADDR") != "" {
		c.logf("rollops: secret chain Vault+Env (%s)\n", c.getenv("VAULT_ADDR"))
	}
	if analysisEnabled(c.getenv("ROLLOPS_ANALYSIS")) {
		opts = append(opts, engine.WithMetricAnalysis())
		c.logf("rollops: metric analysis enabled (observability-free default is off)\n")
	}
	if gate, describe := c.artifactGate(); gate != nil {
		opts = append(opts, engine.WithArtifactGate(*gate))
		c.logf("rollops: artifact gate: %s\n", describe)
	} else if describe != "" {
		c.logf("rollops: artifact gate: %s\n", describe)
	}
	if n, _ := notify.FromEnv(c.getenv); n != nil {
		opts = append(opts, engine.WithNotifier(n))
	}
	if g := governance.FromEnv(c.getenv); g != nil {
		opts = append(opts, engine.WithGovernance(g))
		c.logf("rollops: external governance: %s (fail-closed)\n", c.getenv("ROLLOPS_GOVERNANCE_URL"))
	}
	confinement := security.ConfinementFromEnv(c.getenv)
	opts = append(opts, engine.WithConfinement(confinement))
	c.logf("rollops: multi-tenant confinement: %s\n", confinement.LogSummary())
	if !confinement.Active() {
		c.logf("rollops: multi-tenant confinement is OFF (trusted-repo mode); for untrusted/multi-tenant repos set ROLLOPS_ALLOWED_COMMANDS, ROLLOPS_ALLOWED_NAMESPACES, and/or ROLLOPS_CONFINE_TARGET_CLUSTER=1\n")
	}
	return opts, nil
}

// artifactGate assembles the deploy-time artifact policy.
//
// Three claims by three authorities, each opt-in and each checkable on its
// own. A signature proves somebody holding the key vouched for these bytes and
// says nothing about where they came from, so an attacker who obtains that key
// can sign an arbitrary image and a signature-only gate deploys it. Build
// provenance pins the artifact to a commit and to the platform that built it.
// The source gate's verification summary says that commit passed its policy —
// carried from the gate itself rather than summarised by the builder, so the
// verdict names its verifier and the policy file it was measured against.
//
// Setting only ROLLOPS_COSIGN_KEY keeps the previous behaviour exactly.
//
// ROLLOPS_ARTIFACT_GATE=off switches it off while the same settings keep
// admitting declared releases (ADR-0010). The gate checks every image every
// watch deploys, third-party images included, so an operator may need to
// admit declarations before every image in the fleet is signed. Only an
// explicit "off" disables it.
func (c Config) artifactGate() (*security.ArtifactGate, string) {
	if strings.EqualFold(strings.TrimSpace(c.getenv("ROLLOPS_ARTIFACT_GATE")), "off") {
		return nil, "off (ROLLOPS_ARTIFACT_GATE=off); declared releases are still admitted by verification"
	}
	key := c.getenv("ROLLOPS_COSIGN_KEY")
	identity := c.getenv("ROLLOPS_COSIGN_IDENTITY")
	issuer := c.getenv("ROLLOPS_COSIGN_ISSUER")
	builders := splitList(c.getenv("ROLLOPS_PROVENANCE_BUILDERS"))
	gates := splitList(c.getenv("ROLLOPS_SOURCE_GATES"))
	gateKeys := splitList(c.getenv("ROLLOPS_SOURCE_KEYS"))

	authenticated := key != "" || (identity != "" && issuer != "")

	var verifiers []security.ArtifactVerifier
	var parts []string

	if authenticated {
		verifiers = append(verifiers, security.CosignVerifier{
			KeyPath: key, CertIdentity: identity, CertOIDCIssuer: issuer, Env: c.CosignEnv,
		})
		parts = append(parts, "signature")
	}

	var provenance *security.ProvenanceVerifier
	if len(builders) > 0 {
		if !authenticated {
			// A verifier with nothing to authenticate against fails every
			// deploy, which reads as a broken pipeline rather than the
			// misconfiguration it is.
			c.logf("rollops: ROLLOPS_PROVENANCE_BUILDERS is set but no cosign key or identity is; " +
				"provenance cannot be verified without one\n")
		} else {
			provenance = &security.ProvenanceVerifier{
				KeyPath: key, CertIdentity: identity, CertOIDCIssuer: issuer, Env: c.CosignEnv,
				AllowedBuilders: builders,
				RequireReproved: truthy(c.getenv("ROLLOPS_PROVENANCE_REQUIRE_REPROVED")),
			}
			verifiers = append(verifiers, *provenance)
			parts = append(parts, "provenance from "+strings.Join(builders, ", "))
		}
	}

	if len(gates) > 0 || len(gateKeys) > 0 {
		if len(gateKeys) == 0 {
			// The gate's summary is verified against the gate's own key, not
			// against cosign's. Without it there is nothing to check the
			// signature with, and accepting the summary anyway would mean
			// trusting whoever carried it.
			c.logf("rollops: ROLLOPS_SOURCE_GATES is set but ROLLOPS_SOURCE_KEYS is not; " +
				"the source summary is verified against the gate's own public key\n")
		} else {
			// Handing the source gate the provenance verifier is what lets it
			// check that the commit the gate vouched for is the commit the
			// artifact was built from. Without that join both attestations
			// verify alone while saying nothing about each other.
			verifiers = append(verifiers, security.SourceGateVerifier{
				PublicKeys:       gateKeys,
				AllowedVerifiers: gates,
				RequireLevels:    splitList(c.getenv("ROLLOPS_SOURCE_REQUIRE_LEVELS")),
				Provenance:       provenance,
				Env:              c.CosignEnv,
			})
			label := "source gate signature"
			if len(gates) > 0 {
				label = "source gated by " + strings.Join(gates, ", ")
			}
			parts = append(parts, label)
		}
	}

	if len(verifiers) == 0 {
		return nil, ""
	}
	return &security.ArtifactGate{
		Mode:     security.VerifyEnforce,
		Verifier: security.ChainVerifier{Verifiers: verifiers},
	}, "enforcing " + strings.Join(parts, " + ")
}

// DeclarationAdmission assembles the verification that admits a release
// declared in Git (ADR-0010) from the same settings as the artifact gate. It
// returns nil unless a signature key or keyless identity and a builder policy
// are both set; a watch without admission refuses declared releases.
//
// Admission is vendor-neutral: it decides on cosign signatures and the
// standard SLSA v1 provenance fields only, never on a builder's private
// extensions. ROLLOPS_PROVENANCE_REQUIRE_REPROVED stays a deploy-time
// setting of the artifact gate. The optional source gate is a SLSA
// Verification Summary Attestation from whichever verifier is configured.
func (c Config) DeclarationAdmission() *security.DeclarationAdmission {
	key := c.getenv("ROLLOPS_COSIGN_KEY")
	identity := c.getenv("ROLLOPS_COSIGN_IDENTITY")
	issuer := c.getenv("ROLLOPS_COSIGN_ISSUER")
	builders := splitList(c.getenv("ROLLOPS_PROVENANCE_BUILDERS"))
	admission := &security.DeclarationAdmission{
		Signature: security.CosignVerifier{KeyPath: key, CertIdentity: identity, CertOIDCIssuer: issuer, Env: c.CosignEnv},
		Provenance: security.ProvenanceVerifier{
			KeyPath: key, CertIdentity: identity, CertOIDCIssuer: issuer, Env: c.CosignEnv,
			AllowedBuilders: builders,
		},
	}
	if !admission.Configured() {
		return nil
	}
	if gateKeys := splitList(c.getenv("ROLLOPS_SOURCE_KEYS")); len(gateKeys) > 0 {
		admission.SourceGate = &security.SourceGateVerifier{
			PublicKeys:       gateKeys,
			AllowedVerifiers: splitList(c.getenv("ROLLOPS_SOURCE_GATES")),
			RequireLevels:    splitList(c.getenv("ROLLOPS_SOURCE_REQUIRE_LEVELS")),
			Provenance:       &admission.Provenance,
			Env:              c.CosignEnv,
		}
	}
	return admission
}

// CosignEnvironment gives cosign the registry credentials, so admission and
// the artifact gate can verify private images. It writes them to a private
// Docker config under dir and returns the DOCKER_CONFIG entry for CosignEnv,
// with a cleanup that removes the file.
//
// The scope is the image scanner's: ROLLOPS_REGISTRY_USER and
// ROLLOPS_REGISTRY_TOKEN go to ROLLOPS_REGISTRY_CREDENTIAL_HOST only, and when
// ROLLOPS_CATALOG_IMAGE_REGISTRIES is set the host must be one of them.
// Credentials without such a host are not used, and a warning says so: cosign
// then reads public images only, and a private one is refused.
//
// The log names the host, never the credential.
func (c Config) CosignEnvironment(dir string) ([]string, func(), error) {
	noop := func() {}
	auth := security.RegistryAuth{
		Host:     strings.TrimSpace(c.getenv("ROLLOPS_REGISTRY_CREDENTIAL_HOST")),
		Username: c.getenv("ROLLOPS_REGISTRY_USER"),
		Password: c.getenv("ROLLOPS_REGISTRY_TOKEN"),
	}
	if !auth.Configured() {
		return nil, noop, nil
	}
	if auth.Host == "" {
		c.logf("rollops: warning: registry credentials are not given to cosign: " +
			"set ROLLOPS_REGISTRY_CREDENTIAL_HOST; private images will not verify\n")
		return nil, noop, nil
	}
	if trusted := splitList(c.getenv("ROLLOPS_CATALOG_IMAGE_REGISTRIES")); len(trusted) > 0 && !slices.Contains(trusted, auth.Host) {
		c.logf("rollops: warning: registry credentials are not given to cosign: "+
			"%s is not in ROLLOPS_CATALOG_IMAGE_REGISTRIES\n", auth.Host)
		return nil, noop, nil
	}
	configDir, err := auth.WriteDockerConfig(dir)
	if err != nil {
		return nil, noop, fmt.Errorf("boot: cosign registry credentials: %w", err)
	}
	c.logf("rollops: cosign authenticates to %s with the registry credentials\n", auth.Host)
	return []string{"DOCKER_CONFIG=" + configDir}, func() { _ = os.RemoveAll(configDir) }, nil
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func logOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func analysisEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
