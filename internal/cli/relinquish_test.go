package cli

import (
	"context"
	"errors"
	"testing"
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
