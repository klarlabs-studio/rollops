package plugin

// Capability and tool names, plus the JSON tool payloads shared by the SDK
// (plugin side) and the host adapters. Keeping them in one public file makes
// the wire contract a single source of truth for plugin authors.

// Contract kinds. A contract is a typed gRPC service; a capability is a group
// of JSON tools on the generic one. They are named separately because a plugin
// may serve the typed contract for a kind without exposing any tool of the
// same name, and the host reaches the two through different wires.
const ContractTarget = "target"

// ContractTargetVersion is the version of the typed target gRPC contract.
const ContractTargetVersion = 1

// Capability names.
const (
	CapabilityTarget         = "target"
	CapabilityFeatureFlag    = "featureflag"
	CapabilityMetricProvider = "metricprovider"
)

// metricprovider capability tool.
const ToolQueryMetric = "query_metric"

// MetricQuery is the metricprovider.query_metric payload: a single provider-
// specific query string resolving to one scalar value.
type MetricQuery struct {
	Query string `json:"query"`
}

// MetricResult is the metricprovider.query_metric result.
type MetricResult struct {
	Value float64 `json:"value"`
}
