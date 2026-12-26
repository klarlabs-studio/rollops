package cli

import (
	"strings"
	"testing"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
)

// #353: the text output says what is known about a target's live state, so
// an unobserved target does not read as "drifted=false" and nothing else.
func TestTargetDriftTextShowsTheObservation(t *testing.T) {
	var out strings.Builder
	writeResult(&out, &pb.TargetDrift{TargetRef: "shop/prod/api", Phase: "promoted", DeploymentId: "dep_1", Observation: "unobserved"})
	writeResult(&out, &pb.TargetDrift{TargetRef: "shop/prod/web", Phase: "deploying", DeploymentId: "dep_2"})
	got := out.String()
	for _, want := range []string{
		"shop/prod/api\tpromoted\tdep_1\tdrifted=false\tobservation=unobserved\n",
		"shop/prod/web\tdeploying\tdep_2\tdrifted=false\tobservation=-\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("text output %q does not contain %q", got, want)
		}
	}
}
