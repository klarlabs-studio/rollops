package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/rollops/internal/domain/name"
)

// Cluster is one entry in the daemon's cluster registry (ROLLOPS_CLUSTERS).
// RolloutSet cluster generators select from this list; kubeconfigs are paths
// to mounted credentials, never stored by Rollops.
type Cluster struct {
	Name          string            `yaml:"name"`
	Kubeconfig    string            `yaml:"kubeconfig,omitempty"`
	Context       string            `yaml:"context,omitempty"`
	Labels        map[string]string `yaml:"labels,omitempty"`
	NamespaceUIDs map[string]string `yaml:"namespaceUIDs,omitempty"`
}

var (
	registryMu sync.RWMutex
	registry   []Cluster
)

// SetClusterRegistry replaces the in-process registry used by RolloutSet
// cluster expansion. Pass nil or empty to clear. The daemon calls this at boot
// from ROLLOPS_CLUSTERS; tests inject a fixture.
func SetClusterRegistry(clusters []Cluster) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if len(clusters) == 0 {
		registry = nil
		return
	}
	registry = append([]Cluster(nil), clusters...)
}

// ClusterRegistry returns a copy of the current registry.
func ClusterRegistry() []Cluster {
	registryMu.RLock()
	defer registryMu.RUnlock()
	if len(registry) == 0 {
		return nil
	}
	out := make([]Cluster, len(registry))
	copy(out, registry)
	return out
}

// LoadClustersFile reads a cluster registry YAML file. Empty path → nil, nil.
// The path must be absolute and free of ".." after cleaning — ROLLOPS_CLUSTERS
// is operator config, never a caller-controlled relative path.
// Duplicate or empty names fail loudly.
func LoadClustersFile(path string) ([]Cluster, error) {
	if path == "" {
		return nil, nil
	}
	clean, err := safeConfigPath(path)
	if err != nil {
		return nil, fmt.Errorf("clusters: %w", err)
	}
	data, err := os.ReadFile(clean)
	if err != nil {
		return nil, fmt.Errorf("clusters: read %s: %w", clean, err)
	}
	return ParseClusters(data)
}

// safeConfigPath rejects relative paths and any input containing ".." before
// reading. ROLLOPS_CLUSTERS is operator-supplied; never a request parameter.
func safeConfigPath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.Contains(path, "..") {
		return "", fmt.Errorf("path %q must not contain dot-dot segments", path)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path %q must be absolute", path)
	}
	return filepath.Clean(path), nil
}

// ParseClusters decodes a registry document:
//
//	clusters:
//	  - { name: east, kubeconfig: /etc/rollops/east, context: east, labels: { tier: prod } }
func ParseClusters(data []byte) ([]Cluster, error) {
	var doc struct {
		Clusters []Cluster `yaml:"clusters"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("clusters: parse: %w", err)
	}
	if len(doc.Clusters) == 0 {
		return nil, fmt.Errorf("clusters: no clusters listed")
	}
	seen := make(map[string]bool, len(doc.Clusters))
	for i, c := range doc.Clusters {
		if c.Name == "" {
			return nil, fmt.Errorf("clusters: entry %d is missing name", i)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("clusters: duplicate name %q", c.Name)
		}
		seen[c.Name] = true
	}
	return doc.Clusters, nil
}

// SelectClusters returns registry entries matching matchLabels. An empty
// selector matches every cluster. Every label key must equal.
func SelectClusters(all []Cluster, matchLabels map[string]string) []Cluster {
	if len(matchLabels) == 0 {
		out := make([]Cluster, len(all))
		copy(out, all)
		return out
	}
	var out []Cluster
	for _, c := range all {
		ok := true
		for k, v := range matchLabels {
			if c.Labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

// LoadClusterRegistryEnv loads ROLLOPS_CLUSTERS into the in-process registry
// when the env var is set. Empty path is a no-op. Used by one-shot CLI and
// plan surfaces so cluster generators expand outside the daemon.
func LoadClusterRegistryEnv(getenv func(string) string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	path := getenv(ClusterRegistryEnv)
	if path == "" {
		return nil
	}
	clusters, err := LoadClustersFile(path)
	if err != nil {
		return err
	}
	SetClusterRegistry(clusters)
	return nil
}

// ClusterRegistryEnv points to the host-owned Kubernetes cluster registry.
const ClusterRegistryEnv = "ROLLOPS_CLUSTERS"

var namespaceUID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)

// NamespaceUID verifies the registration permits the named namespace and
// pins its live identity. Components selecting credentials stay host-local.
func (c Cluster) NamespaceUID(namespace string) (string, bool) {
	uid := c.NamespaceUIDs[namespace]
	_, pathErr := safeConfigPath(c.Kubeconfig)
	validPath := c.Kubeconfig == "" || pathErr == nil
	return uid, namespaceUID.MatchString(uid) && validPath &&
		name.Validate("cluster", c.Name) == nil &&
		(c.Kubeconfig != "" || c.Context != "") && !strings.ContainsAny(c.Context, "\x00\r\n")
}

// ResolveCluster returns the operator coordinates for a reviewed namespace.
func ResolveCluster(alias, namespace string) (Cluster, string, error) {
	clusters, err := LoadClustersFile(os.Getenv(ClusterRegistryEnv))
	if err != nil {
		return Cluster{}, "", fmt.Errorf("kubernetes cluster registry is unavailable")
	}
	for _, c := range clusters {
		if c.Name == alias {
			if uid, ok := c.NamespaceUID(namespace); ok {
				return c, uid, nil
			}
			break
		}
	}
	return Cluster{}, "", fmt.Errorf("kubernetes cluster and namespace are not registered")
}
