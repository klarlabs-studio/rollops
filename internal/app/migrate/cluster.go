package migrate

import "go.klarlabs.de/rollops/internal/config"

func registeredCluster(target config.Target, clusters []config.Cluster) string {
	if target.Kind != "kubernetes" {
		return ""
	}
	kubeconfig, validFile := clusterCoordinate(target.Spec, "kubeconfig")
	context, validContext := clusterCoordinate(target.Spec, "context")
	if !validFile || !validContext || (context == "" && kubeconfig == "") {
		return ""
	}
	namespace, _ := target.Spec["namespace"].(string)
	var alias string
	for _, c := range clusters {
		_, scoped := c.NamespaceUID(namespace)
		if !scoped || c.Context != context || c.Kubeconfig != kubeconfig {
			continue
		}
		if alias != "" {
			return ""
		}
		alias = c.Name
	}
	return alias
}

func clusterCoordinate(spec map[string]any, key string) (string, bool) {
	raw, present := spec[key]
	text, valid := raw.(string)
	return text, !present || valid
}
