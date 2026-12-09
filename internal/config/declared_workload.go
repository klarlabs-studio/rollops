package config

import (
	"errors"
	"path"
	"regexp"
	"strings"
)

// DeclaredWorkload names, in Git, the Kubernetes Deployment an OCI image
// release deploys into (ADR-0012). rollopsd reads Manifest from the same
// checkout and commit as the declaration and projects the Deployment that the
// environment's binding names onto that binding.
type DeclaredWorkload struct {
	// Manifest is a repository-relative path to a reviewed YAML file holding
	// the Deployment. Other documents in the file are not part of the workload.
	Manifest string `json:"manifest"`
	// Container names the container whose image the release replaces.
	Container string `json:"container"`
}

var containerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Validate checks the declaration before any file is read.
func (w DeclaredWorkload) Validate() error {
	p := w.Manifest
	if p == "" {
		return errors.New("workload manifest must name a file")
	}
	if path.IsAbs(p) || strings.Contains(p, `\`) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return errors.New("workload manifest must be a clean repository-relative path")
	}
	if ext := path.Ext(p); ext != ".yaml" && ext != ".yml" {
		return errors.New("workload manifest must be a .yaml or .yml file")
	}
	if !containerName.MatchString(w.Container) {
		return errors.New("workload container must be a Kubernetes container name")
	}
	return nil
}
