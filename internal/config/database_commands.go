package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/release"
)

// DatabaseCommandsEnv names the operator's database command registry.
const DatabaseCommandsEnv = "ROLLOPS_DATABASE_HOOKS"

// DatabaseHooksRequiredEnv names the operator's forward hook requirements.
const DatabaseHooksRequiredEnv = "ROLLOPS_DATABASE_HOOKS_REQUIRED"

// DatabaseCommands maps a command name to exact target references and argv.
type DatabaseCommands map[string]map[string][]string

// RequiredDatabaseHookError reports the reviewed name and timing a target requires.
type RequiredDatabaseHookError struct {
	command string
	when    release.DatabaseTiming
}

func (e *RequiredDatabaseHookError) Error() string {
	return fmt.Sprintf("target requires database hook %q at %s", e.command, e.when)
}

// CheckRequiredDatabaseHook checks the release against the operator's exact
// target-to-hook mapping.
func CheckRequiredDatabaseHook(ref string, hooks release.DatabaseHooks) error {
	raw := os.Getenv(DatabaseHooksRequiredEnv)
	if raw == "" {
		return nil
	}
	var requirements map[string]struct {
		Command string                 `json:"command"`
		When    release.DatabaseTiming `json:"when"`
	}
	invalid := fmt.Errorf("invalid %s registration", DatabaseHooksRequiredEnv)
	if err := json.Unmarshal([]byte(raw), &requirements); err != nil || requirements == nil {
		return invalid
	}
	for target, required := range requirements {
		expected := release.DatabaseHooks{Forward: release.DatabaseCommand{Command: required.Command}, When: required.When}
		if !validTargetReference(target) || required.Command == "" || expected.Validate() != nil {
			return invalid
		}
	}
	if required, ok := requirements[ref]; ok && (hooks.Forward.Command != required.Command || hooks.When != required.When) {
		return &RequiredDatabaseHookError{command: required.Command, when: required.When}
	}
	return nil
}

func ParseDatabaseCommands(raw string) (DatabaseCommands, error) {
	if raw == "" {
		return nil, nil
	}
	var commands DatabaseCommands
	if err := json.Unmarshal([]byte(raw), &commands); err != nil {
		return nil, errors.New("invalid database command registration")
	}
	for name, targets := range commands {
		if (release.DatabaseCommand{Command: name}).Validate() != nil || len(targets) == 0 {
			return nil, errors.New("invalid database command registration")
		}
		for ref, args := range targets {
			if !validTargetReference(ref) || len(args) == 0 || len(args) > 32 || !filepath.IsAbs(args[0]) || !validCommandArguments(args) {
				return nil, errors.New("invalid database command registration")
			}
		}
	}
	return commands, nil
}

// ResolveDatabaseCommand binds a named hook to the currently registered
// command on this exact target. Arguments remain in operator configuration.
func ResolveDatabaseCommand(ref string, hook release.DatabaseCommand) ([]string, digest.Digest, error) {
	if hook.Command == "" || hook.Validate() != nil {
		return nil, digest.Digest{}, errors.New("invalid database hook")
	}
	commands, err := ParseDatabaseCommands(os.Getenv(DatabaseCommandsEnv))
	if err != nil {
		return nil, digest.Digest{}, err
	}
	args, ok := commands[hook.Command][ref]
	if !ok {
		return nil, digest.Digest{}, errors.New("database command is not registered for this target")
	}
	value, err := json.Marshal(struct {
		Ref  string
		Hook release.DatabaseCommand
		Args []string
	}{ref, hook, args})
	if err != nil {
		return nil, digest.Digest{}, err
	}
	return args, digest.Of(value), nil
}
