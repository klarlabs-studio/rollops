package plan

import "go.klarlabs.de/rollops/internal/domain/identity"

// ReactivatesRetirement returns the completed retirement named by a deployment
// plan, if the deployment requests reactivation.
func (p DeploymentPlan) ReactivatesRetirement() identity.PlanID {
	if len(p.Operations) != 1 || p.Operations[0].Kind != OperationApply {
		return ""
	}
	for _, change := range p.Operations[0].Diff.Changes {
		if change.Path == ReactivatesRetirementPath {
			return identity.PlanID(change.From)
		}
	}
	return ""
}
