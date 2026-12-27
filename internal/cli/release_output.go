package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
)

func printResult(out io.Writer, msg proto.Message) error {
	var text strings.Builder
	writeResult(&text, msg)
	_, err := io.WriteString(out, text.String())
	return err
}

func writeResult(out *strings.Builder, msg proto.Message) {
	switch v := msg.(type) {
	case *pb.FreezeState:
		if v.GetActive() {
			fmt.Fprintf(out, "frozen: %s\n", v.GetReason())
		} else {
			fmt.Fprintln(out, "unfrozen")
		}
	case *pb.Project:
		fmt.Fprintln(out, v.GetId(), v.GetName())
	case *pb.Environment:
		fmt.Fprintln(out, v.GetId(), v.GetName(), enumLabel(v.GetKind().String(), "ENVIRONMENT_KIND_"))
	case *pb.Artifact:
		fmt.Fprintln(out, v.GetId(), v.GetDigest(), enumLabel(v.GetKind().String(), "ARTIFACT_KIND_"))
	case *pb.Release:
		fmt.Fprintln(out, v.GetId(), v.GetVersion())
	case *pb.ListProjectsResponse:
		writePage(out, v.GetProjects(), v.GetNextPageToken())
	case *pb.ListEnvironmentsResponse:
		writePage(out, v.GetEnvironments(), v.GetNextPageToken())
	case *pb.ListArtifactsResponse:
		writePage(out, v.GetArtifacts(), v.GetNextPageToken())
	case *pb.ListReleasesResponse:
		writePage(out, v.GetReleases(), v.GetNextPageToken())
	case *pb.Retirement:
		state := "pending"
		switch {
		case v.GetCompletedAt() != nil && v.GetEnding() == "relinquish":
			state = "relinquished"
		case v.GetCompletedAt() != nil:
			state = "completed"
		}
		fmt.Fprintln(out, v.GetPlanId(), v.GetTargetRef(), v.GetDeploymentId(), state)
	case *pb.Deployment:
		fmt.Fprintln(out, v.GetId(), enumLabel(v.GetStatus().String(), "DEPLOYMENT_STATUS_"), v.GetReleaseId())
	case *pb.ListDeploymentsResponse:
		writePage(out, v.GetDeployments(), v.GetNextPageToken())
	case *pb.GetFleetStatusResponse:
		fmt.Fprintf(out, "%s: %d/%d promoted", v.GetName(), v.GetPromoted(), v.GetTotal())
		if v.GetActive() > 0 {
			fmt.Fprintf(out, " (%d active)", v.GetActive())
		}
		if v.GetDegraded() > 0 {
			fmt.Fprintf(out, " (%d degraded)", v.GetDegraded())
		}
		if v.GetAwaiting() > 0 {
			fmt.Fprintf(out, " (%d awaiting)", v.GetAwaiting())
		}
		fmt.Fprintln(out)
		for _, member := range v.GetMembers() {
			id := member.GetDeploymentId()
			if id == "" {
				id = member.GetRolloutId()
			}
			fmt.Fprintf(out, "  %s\t%s\t%s\n", member.GetTargetRef(), member.GetPhase(), id)
		}
		if v.GetNextPageToken() != "" {
			fmt.Fprintln(out, "Next page:", v.GetNextPageToken())
		}
	case *pb.RecentTargetActivity:
		id := v.GetDeploymentId()
		if id == "" {
			id = v.GetRolloutId()
		}
		fmt.Fprintln(out, v.GetUpdatedAt().AsTime().Format(time.RFC3339), v.GetTargetRef(), id, v.GetPhase())
	case *pb.ListRecentTargetActivityResponse:
		writePage(out, v.GetRecords(), v.GetNextPageToken())
	case *pb.TargetDrift:
		id := v.GetDeploymentId()
		if id == "" {
			id = v.GetRolloutId()
		}
		checked := "-"
		if v.GetObservedAt() != nil {
			checked = v.GetObservedAt().AsTime().UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "%s\t%s\t%s\tdrifted=%t\tobservation=%s\tchecked=%s\n", v.GetTargetRef(), v.GetPhase(), id, v.GetDrifted(), orDash(v.GetObservation()), checked)
	case *pb.ListTargetDriftResponse:
		writePage(out, v.GetTargets(), v.GetNextPageToken())
	case *pb.TargetHistoryRecord:
		id := v.GetDeploymentId()
		if id == "" {
			id = v.GetRolloutId()
		}
		fmt.Fprintln(out, v.GetAt().AsTime().Format(time.RFC3339), id, v.GetPhase(), v.GetActor().GetId())
	case *pb.ListTargetHistoryResponse:
		writePage(out, v.GetRecords(), v.GetNextPageToken())
	case *pb.Event:
		fmt.Fprintln(out, v.GetSequence(), v.GetType(), v.GetPrincipal().GetId())
	case *pb.ListDeploymentEventsResponse:
		writePage(out, v.GetEvents(), v.GetNextPageToken())
	case *pb.Plan:
		writePlan(out, v)
	case *pb.Approval:
		fmt.Fprintf(out, "%s  plan %s  granted %t\n", v.GetId(), v.GetPlanId(), v.GetGranted())
	case *pb.VerifyDeploymentResponse:
		run := v.GetRun()
		fmt.Fprintln(out, v.GetDeployment().GetId(), run.GetId(), enumLabel(run.GetVerdict().String(), "VERDICT_"))
	}
}

func writePage[T proto.Message](out *strings.Builder, items []T, next string) {
	if len(items) == 0 {
		fmt.Fprintln(out, "No results.")
	}
	for _, item := range items {
		writeResult(out, item)
	}
	if next != "" {
		fmt.Fprintln(out, "Next page:", next)
	}
}

func writePlan(out *strings.Builder, p *pb.Plan) {
	decision := p.GetPolicy()
	risk := enumLabel(decision.GetRisk().GetLevel().String(), "RISK_LEVEL_")
	fmt.Fprintf(out, "%s  %s\nEnvironment: %s  Release: %s\nPolicy allowed: %t  Risk: %s\n",
		p.GetId(), p.GetHash(), p.GetEnvironmentId(), p.GetReleaseId(), decision.GetAllowed(), risk)
	for _, requirement := range decision.GetRequirements() {
		fmt.Fprintf(out, "  Required: %s %s\n", enumLabel(requirement.GetType().String(), "REQUIREMENT_TYPE_"), requirement.GetDetail())
	}
	for _, op := range p.GetOperations() {
		fmt.Fprintln(out, op.GetTarget(), op.GetSummary())
		for _, change := range op.GetChanges() {
			if change.GetSensitive() {
				fmt.Fprintln(out, " ", change.GetPath(), "(sensitive)")
				continue
			}
			fmt.Fprintf(out, "  %s: %q → %q\n", change.GetPath(), change.GetFrom(), change.GetTo())
		}
	}
}

func enumLabel(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}

// orDash shows an empty field as "-" in text output.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
