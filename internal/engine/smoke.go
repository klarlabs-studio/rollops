package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"go.klarlabs.de/rollops/internal/procgroup"
	"go.klarlabs.de/rollops/internal/security"
)

// SmokeRunner runs a post-deploy smoke test command and reports its exit code.
// The observability-free auto-rollback contract: "run this, expect exit 0".
type SmokeRunner interface {
	Run(ctx context.Context, command []string) (exitCode int, err error)
}

// execSmoke runs the command locally via os/exec. It is the single exec
// chokepoint for config-sourced smoke commands: the confinement policy is
// consulted before any process is spawned, so a poisoned tenant repo cannot run
// an arbitrary command on the daemon host when an allowlist is configured.
type execSmoke struct {
	confinement security.Confinement
}

func (e execSmoke) Run(ctx context.Context, command []string) (int, error) {
	if len(command) == 0 {
		return 0, nil
	}
	if err := e.confinement.CheckCommand(command); err != nil {
		return -1, err
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	// The command comes from repo config, which is untrusted: confine its
	// environment so it cannot read the daemon's secrets out of its own env.
	cmd.Env = e.confinement.CommandEnv(os.Environ())
	err := runGroup(ctx, cmd)
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if !errors.Is(err, errCommandStopped) && errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return -1, err
}

// execDBRollback runs a database migrate/rollback hook via os/exec. Like
// execSmoke it enforces the command allowlist before spawning a process.
type execDBRollback struct {
	confinement security.Confinement
}

func (e execDBRollback) Run(ctx context.Context, command []string) error {
	if len(command) == 0 {
		return nil
	}
	if err := e.confinement.CheckCommand(command); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Env = e.confinement.CommandEnv(os.Environ()) // untrusted config-sourced command
	if key, ok := ctx.Value(databaseOperationKey{}).(string); ok {
		forward, _ := ctx.Value(databaseForwardOperationKey{}).(string)
		cmd.Env = append(cmd.Env, databaseOperationEnv+"="+key, databaseForwardOperationEnv+"="+forward)
	}
	return runGroup(ctx, cmd)
}

// errCommandStopped reports a command that Rollops stopped, by its timeout or
// because its caller went away, rather than one that ended by itself. Whatever
// it was doing may not have finished: a database may still complete the
// statement it was sent (#423).
var errCommandStopped = errors.New("the command was stopped before it ended by itself")

// commandWaitDelay bounds the wait for a stopped command's output pipes.
const commandWaitDelay = 5 * time.Second

// runGroup runs cmd in its own process group. Stopping it, by ctx, kills the
// whole group, so a child a hook script started (psql, pg_dump) does not keep
// working after Rollops has given up on the run; exec.CommandContext alone
// kills only the direct child (see internal/procgroup). Once the command
// has ended, anything it left running in its group is killed too.
func runGroup(ctx context.Context, cmd *exec.Cmd) error {
	procgroup.Isolate(cmd)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			procgroup.Kill(cmd.Process.Pid)
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = commandWaitDelay
	err := cmd.Run()
	if cmd.Process != nil {
		procgroup.KillGroup(cmd.Process.Pid)
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("%w: %w", errCommandStopped, context.Cause(ctx))
	}
	return err
}
