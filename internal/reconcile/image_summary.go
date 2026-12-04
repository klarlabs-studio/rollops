package reconcile

import (
	"fmt"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
)

func (w *Watcher) logImageSummary(repo string, configs []config.NamedConfig, imageStatuses []ImageStatus, outcomes []RepoOutcome) {
	reconcileStates := make(map[string]string, len(outcomes))
	for _, o := range outcomes {
		reconcileStates[o.Repo] = reconcileState(o)
	}
	decisions := make([]string, 0, len(configs))
	for i, nc := range configs {
		name := nc.Config.Metadata.Name
		if name == "" {
			name = nc.Path
		}
		image := imageStatuses[i]
		imageState := string(image.Outcome)
		if image.Outcome == ImageOutcomeCurrent {
			imageState = "git-current"
		}
		state := reconcileStates[repo+"/"+nc.Path]
		if state == "" {
			state = "blocked"
		}
		decisions = append(decisions, fmt.Sprintf("%s{image=%s%s,reconcile=%s}", name, imageState, image.Short(), state))
	}
	w.logf("image automation %s: %d config(s) [%s]", repo, len(decisions), strings.Join(decisions, " "))
}

// A successful apply may still be awaiting verification or have rolled back.
func reconcileState(o RepoOutcome) string {
	switch {
	case o.Err != nil:
		return "failed"
	case o.WaitingOn != "":
		return "waiting-dependency"
	case o.Outcome.Rollout != nil:
		return string(o.Outcome.Rollout.Phase)
	case o.Outcome.Drift:
		return "drift"
	case o.Outcome.Plan != nil:
		return "in-sync"
	default:
		return "blocked"
	}
}
