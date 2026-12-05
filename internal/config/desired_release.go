package config

// CatalogMode controls how a typed desired-release watch responds to drift.
type CatalogMode string

const (
	CatalogOff       CatalogMode = "off"
	CatalogDetect    CatalogMode = "detect"
	CatalogAlert     CatalogMode = "alert"
	CatalogReconcile CatalogMode = "reconcile"
)

const KindDesiredRelease = "DesiredRelease"

// DesiredRelease identifies the immutable catalog release a GitOps watch tracks.
type DesiredRelease struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	ReleaseID  string `json:"releaseId,omitempty"`
}
