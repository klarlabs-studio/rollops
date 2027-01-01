package config

import (
	"errors"
	"time"

	"go.klarlabs.de/rollops/internal/domain/release"
)

// DeclaredDatabase names reviewed commands and their timing in a Git release.
type DeclaredDatabase struct {
	Forward            DeclaredDatabaseCommand  `json:"forward"`
	Reverse            *DeclaredDatabaseCommand `json:"reverse,omitempty"`
	When               release.DatabaseTiming   `json:"when"`
	BackwardCompatible *bool                    `json:"backwardCompatible,omitempty"`
}

// DeclaredDatabaseCommand carries a registry name and an optional Go duration.
type DeclaredDatabaseCommand struct {
	Command string `json:"command"`
	Timeout string `json:"timeout,omitempty"`
}

// Hooks converts a declaration to the immutable catalog value.
func (d *DeclaredDatabase) Hooks() (release.DatabaseHooks, error) {
	if d == nil {
		return release.DatabaseHooks{}, nil
	}
	forward, err := d.Forward.hook()
	if err != nil {
		return release.DatabaseHooks{}, err
	}
	hooks := release.DatabaseHooks{Forward: forward, When: d.When, BackwardCompatible: d.BackwardCompatible != nil && *d.BackwardCompatible}
	if d.Reverse != nil {
		hooks.Reverse, err = d.Reverse.hook()
		if err != nil {
			return release.DatabaseHooks{}, err
		}
	}
	return hooks, hooks.Validate()
}

func (d DeclaredDatabaseCommand) hook() (release.DatabaseCommand, error) {
	if d.Command == "" {
		return release.DatabaseCommand{}, errors.New("declared database hook needs a command name")
	}
	var timeout time.Duration
	if d.Timeout != "" {
		var err error
		timeout, err = time.ParseDuration(d.Timeout)
		if err != nil {
			return release.DatabaseCommand{}, errors.New("invalid declared database hook timeout")
		}
	}
	return release.DatabaseCommand{Command: d.Command, Timeout: timeout}, nil
}

// DeclareDatabase renders the catalog value without resolving any commands.
func DeclareDatabase(hooks release.DatabaseHooks) *DeclaredDatabase {
	if hooks == (release.DatabaseHooks{}) {
		return nil
	}
	command := func(hook release.DatabaseCommand) DeclaredDatabaseCommand {
		d := DeclaredDatabaseCommand{Command: hook.Command}
		if hook.Timeout != 0 {
			d.Timeout = hook.Timeout.String()
		}
		return d
	}
	d := &DeclaredDatabase{Forward: command(hooks.Forward), When: hooks.When, BackwardCompatible: &hooks.BackwardCompatible}
	if hooks.Reverse.Command != "" {
		reverse := command(hooks.Reverse)
		d.Reverse = &reverse
	}
	return d
}
