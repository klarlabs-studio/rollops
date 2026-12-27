package cli

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/rollops/internal/domain/identity"
)

// --database-hook-ended confirms that a reviewed database hook nobody saw
// return has ended (#423). It is a yes/no value, it needs --reason, and it
// exists only for promote and rollback.
func TestTheDatabaseHookEndedFlag(t *testing.T) {
	id, err := identity.NewDeploymentID(identity.NewGenerator())
	if err != nil {
		t.Fatal(err)
	}
	ops := &TypedOperations{}
	for _, tc := range []struct {
		command string
		args    []string
	}{
		{"promote", []string{string(id), "--database-hook-ended=maybe", "--reason=job deleted"}},
		{"promote", []string{string(id), "--database-hook-ended=true"}},
		{"rollback", []string{string(id), "--database-hook-ended=true", "--reason= "}},
		{"pause", []string{string(id), "--database-hook-ended=true", "--reason=job deleted"}},
	} {
		a, err := parseCommandArgs(tc.args)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ops.deployment(context.Background(), tc.command, a)
		var cmdErr *commandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != "INVALID_ARGUMENT" {
			t.Errorf("%s %v = %v, want it refused before any request", tc.command, tc.args, err)
		}
	}
}
