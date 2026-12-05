// Package target contains deployment engine values and persisted rollout data.
// Deployment targets implement go.klarlabs.de/rollops/pkg/target/v1.
package target

// Manifest is the desired state for a single target, reconstructed from Git.
// Kind selects the target implementation; Spec is the opaque, target-specific
// payload (validated against the published schema before it reaches here).
type Manifest struct {
	Kind     string            // e.g. "kubernetes", "ssh", "ftp"
	Spec     []byte            // target-specific desired state (already schema-valid)
	Labels   map[string]string // operator metadata, used for audit attribution
	Checksum string            // content hash stamped for dumb-target drift checks

	// Root is the local filesystem directory that RELATIVE referenced sources
	// resolve against — the directory of the config file this manifest came from
	// (the Git checkout for the daemon, the config file's dir for the CLI). It is
	// ambient execution context, not desired state: it is deliberately excluded
	// from Checksum and never persisted or sent over the wire (json:"-"), so a
	// prior manifest loaded from history re-roots against the current checkout.
	Root string `json:"-"`

	// Rendered holds the concrete manifest bytes produced from a referenced
	// source (manifestFrom) at apply time. It is persisted with the rollout so a
	// later rollback restores EXACTLY what was deployed instead of re-rendering
	// the source — which could differ (or be unavailable) if the referenced
	// Kustomize/Helm/path files changed since, or if the rollback runs where no
	// checkout is at hand (the manual CLI/UI/API path has no Root). Empty for
	// inline manifests and the legacy flat keys, which render deterministically
	// from Spec; omitted from JSON when empty so those manifests are unchanged.
	Rendered []byte `json:"rendered,omitempty"`

	// FileArtifact marks Rendered as a verified file payload and Checksum as
	// its artifact digest. Spec retains the binding needed to reopen the target.
	FileArtifact bool `json:"fileArtifact,omitempty"`

	// ManifestArtifact marks Rendered as a verified Kubernetes manifest bundle.
	ManifestArtifact bool `json:"manifestArtifact,omitempty"`
}

// IsStagedArtifact reports whether Rendered holds a digest-verified artifact.
func (m Manifest) IsStagedArtifact() bool { return m.FileArtifact || m.ManifestArtifact }

// Result reports what an Apply did, for audit and plan/diff surfacing.
type Result struct {
	Changed bool   // false when Apply was a no-op (already at desired state)
	Detail  string // human/agent-readable summary of what changed
}

// Fingerprint is an opaque, comparable snapshot of observed state.
// Drift is defined as desired fingerprint != observed fingerprint.
type Fingerprint struct {
	Value string            // stable hash/marker of observed state
	Meta  map[string]string // optional diagnostic detail (never secrets)
}

// HealthState is the coarse readiness verdict feeding verify + auto-rollback.
type HealthState int

const (
	HealthUnknown HealthState = iota
	HealthHealthy
	HealthDegraded
	HealthUnhealthy
)

// HealthStatus carries the verdict plus a reason for the audit trail.
type HealthStatus struct {
	State  HealthState
	Reason string
}

// Resource is one live object a target manages. Parent (the name of the owning
// resource, empty for a top-level object) lets the UI render an ownership tree
// — Deployment → Pods, etc.
type Resource struct {
	Kind      string
	Name      string
	Namespace string
	Status    string // ready/healthy summary, target-defined
	Parent    string // owner resource name; empty = root
}
