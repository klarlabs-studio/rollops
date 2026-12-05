package verification

import (
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/domain/name"
)

// CommandCheck expects an exit code from an operator-registered smoke command.
type CommandCheck struct {
	Command    string
	ExpectExit int
	Timeout    time.Duration
}

// Validate checks the registration name, exit code and optional timeout.
func (c CommandCheck) Validate() error {
	if name.Validate("smoke command", c.Command) != nil ||
		c.ExpectExit < 0 || c.ExpectExit > 255 || c.Timeout < 0 || c.Timeout > time.Minute {
		return errors.New("verification: invalid smoke command name, exit code or timeout")
	}
	return nil
}
