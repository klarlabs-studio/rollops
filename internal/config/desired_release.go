package config

import (
	"go.klarlabs.de/rollops/internal/domain/deployment"
	"go.klarlabs.de/rollops/internal/domain/identity"
)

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
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	ReleaseID  identity.ReleaseID  `json:"releaseId,omitempty"`
	Strategy   deployment.Strategy `json:"strategy,omitempty"`
	// AutomaticRollback requests a reviewed restore to a distinct promoted baseline.
	AutomaticRollback bool `json:"automaticRollback,omitempty"`
	// ActivateAfterDeployment defers the watch until a matching scheduled deployment is promoted.
	ActivateAfterDeployment identity.DeploymentID `json:"activateAfterDeployment,omitempty"`
}
