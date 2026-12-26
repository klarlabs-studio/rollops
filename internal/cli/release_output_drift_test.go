package cli

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
)

// #353: the text output says what is known about a target's live state, so
// an unobserved target does not read as "drifted=false" and nothing else.
func TestTargetDriftTextShowsTheObservation(t *testing.T) {
	var out strings.Builder
	writeResult(&out, &pb.TargetDrift{TargetRef: "shop/prod/api", Phase: "promoted", DeploymentId: "dep_1", Observation: "unobserved"})
	writeResult(&out, &pb.TargetDrift{TargetRef: "shop/prod/db", Phase: "promoted", DeploymentId: "dep_3", Drifted: true, Observation: "drifted",
		ObservedAt: timestamppb.New(time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC))})
	writeResult(&out, &pb.TargetDrift{TargetRef: "shop/prod/web", Phase: "deploying", DeploymentId: "dep_2"})
	got := out.String()
	for _, want := range []string{
		"shop/prod/api\tpromoted\tdep_1\tdrifted=false\tobservation=unobserved\tchecked=-\n",
		"shop/prod/web\tdeploying\tdep_2\tdrifted=false\tobservation=-\tchecked=-\n",
		// A drift reading says how old the check behind it is.
		"shop/prod/db\tpromoted\tdep_3\tdrifted=true\tobservation=drifted\tchecked=2026-12-23T09:00:00Z\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("text output %q does not contain %q", got, want)
		}
	}
}
