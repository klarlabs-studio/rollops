package release

import (
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/domain/name"
)

// DatabaseTiming specifies where the forward hook runs in the release lifecycle.
type DatabaseTiming string

const (
	DatabasePreDeploy   DatabaseTiming = "pre-deploy"
	DatabasePostPromote DatabaseTiming = "post-promote"
)

// DatabaseCommand identifies an operator-registered, target-scoped migration.
type DatabaseCommand struct {
	Command string
	Timeout time.Duration
}

func (c DatabaseCommand) Validate() error {
	if c == (DatabaseCommand{}) {
		return nil
	}
	if name.Validate("database command", c.Command) != nil || c.Timeout < 0 || c.Timeout > 30*time.Minute {
		return errors.New("release: invalid database command")
	}
	return nil
}

// DatabaseHooks describes the immutable migration behavior for a release.
type DatabaseHooks struct {
	Forward            DatabaseCommand
	Reverse            DatabaseCommand
	When               DatabaseTiming
	BackwardCompatible bool
}

func (h DatabaseHooks) Validate() error {
	if err := h.Forward.Validate(); err != nil {
		return err
	}
	if err := h.Reverse.Validate(); err != nil {
		return err
	}
	if h.Forward.Command == "" {
		if h.When != "" || h.BackwardCompatible {
			return errors.New("release: database timing and compatibility require a forward hook")
		}
		return nil
	}
	if h.When != DatabasePreDeploy && h.When != DatabasePostPromote {
		return errors.New("release: invalid database timing")
	}
	return nil
}
