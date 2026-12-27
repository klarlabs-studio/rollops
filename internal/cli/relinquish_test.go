package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// relinquish is its own command, never a flag on retire: an older server
// must not be asked to retire when a person meant to relinquish (#417).
func TestTheRelinquishCommand(t *testing.T) {
	if !IsTypedCommand("relinquish") {
		t.Fatal("relinquish is not a typed command")
	}
	ops := &TypedOperations{}
	for _, args := range [][]string{
		{},
		{"plan"},
		{"plan", "dep_x", "--supersedes=pln_y"},
		{"apply", "pln_x"},
		{"status"},
		{"delete", "pln_x"},
	} {
		a, err := parseCommandArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ops.run(context.Background(), "relinquish", a)
		var cmdErr *commandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != "INVALID_ARGUMENT" {
			t.Errorf("relinquish %v = %v, want it refused before any request", args, err)
		}
	}
}

// A completed relinquishment reads as relinquished, so nobody takes it for
// a deletion; a retirement's line is unchanged.
func TestAReceiptSaysHowManagementEnded(t *testing.T) {
	done := timestamppb.Now()
	for _, tc := range []struct {
		receipt *pb.Retirement
		want    string
	}{
		{&pb.Retirement{PlanId: "pln_r", Ending: "retire", CompletedAt: done}, " completed\n"},
		{&pb.Retirement{PlanId: "pln_l", Ending: "relinquish", CompletedAt: done}, " relinquished\n"},
		{&pb.Retirement{PlanId: "pln_p", Ending: "retire"}, " pending\n"},
	} {
		var out strings.Builder
		writeResult(&out, tc.receipt)
		if !strings.HasSuffix(out.String(), tc.want) {
			t.Errorf("%s printed %q, want it to end with %q", tc.receipt.GetPlanId(), out.String(), tc.want)
		}
	}
}
