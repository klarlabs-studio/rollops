package cli

import (
	"context"
	"errors"
	"strings"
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

// deploy takes the same confirmation, with --detail as its reason (#428).
func TestDeployTakesTheDatabaseHookEndedFlag(t *testing.T) {
	ops := &TypedOperations{}
	for _, args := range [][]string{
		{"--plan-id=pln_x", "--plan-hash=sha256:x", "--database-hook-ended=maybe", "--detail=backup host rebooted"},
		{"--plan-id=pln_x", "--plan-hash=sha256:x", "--database-hook-ended=true"},
		{"--plan-id=pln_x", "--plan-hash=sha256:x", "--database-hook-ended=true", "--detail= "},
	} {
		a, err := parseCommandArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ops.deploy(context.Background(), a)
		var cmdErr *commandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != "INVALID_ARGUMENT" || !strings.Contains(cmdErr.Message, "database-hook-ended") ||
			strings.Contains(cmdErr.Message, "unknown option") {
			t.Errorf("deploy %v = %v, want it refused before any request, naming the flag", args, err)
		}
	}
}

// The flag also takes the run id the refusal named (#430): a confirmation
// for exactly that run. Anything else that is not true or false is refused.
func TestTheDatabaseHookEndedFlagTakesARunID(t *testing.T) {
	for _, tc := range []struct {
		value, wantRun string
		confirmed, ok  bool
	}{
		{value: "true", confirmed: true, ok: true},
		{value: "false", ok: true},
		{value: "ro-20261227T150405.123456789", wantRun: "ro-20261227T150405.123456789", confirmed: true, ok: true},
		{value: "maybe"},
		{value: "ro-latest"},
		{value: "ro-20261227T150405.123456789 extra"},
	} {
		a, err := parseCommandArgs([]string{"--database-hook-ended=" + tc.value, "--reason=job deleted"})
		if err != nil {
			t.Fatal(err)
		}
		confirmed, run, err := databaseHookEnded(a, "job deleted", "--reason")
		if (err == nil) != tc.ok || confirmed != tc.confirmed || run != tc.wantRun {
			t.Errorf("%q = (%v, %q, %v), want (%v, %q, ok=%v)", tc.value, confirmed, run, err, tc.confirmed, tc.wantRun, tc.ok)
		}
	}
}
