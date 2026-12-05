package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"go.klarlabs.de/rollops/internal/domain/digest"
	"go.klarlabs.de/rollops/internal/domain/verification"
)

// SmokeCommandsEnv names the operator's JSON map of approved command vectors.
const SmokeCommandsEnv = "ROLLOPS_SMOKE_COMMANDS"

// SmokeCommands decodes registered commands. Only absolute executable paths
// are accepted so local PATH cannot change which command a review selected.
func SmokeCommands(raw string) (map[string][]string, error) {
	if raw == "" {
		return nil, nil
	}
	var commands map[string][]string
	if err := json.Unmarshal([]byte(raw), &commands); err != nil {
		return nil, errors.New("invalid smoke command registration")
	}
	for name, args := range commands {
		if (verification.CommandCheck{Command: name}).Validate() != nil ||
			len(args) == 0 || len(args) > 32 || !filepath.IsAbs(args[0]) {
			return nil, errors.New("invalid smoke command registration")
		}
		if !validCommandArguments(args) {
			return nil, errors.New("invalid smoke command argument")
		}
	}
	return commands, nil
}

func validCommandArguments(args []string) bool {
	for _, arg := range args {
		if len(arg) > 4096 || strings.ContainsRune(arg, 0) {
			return false
		}
	}
	return true
}

// CommandSnapshot retains the exact reviewed configuration by digest. The
// operator registry supplies argv at runtime so it stays out of stored state.
type CommandSnapshot struct {
	Check  verification.CommandCheck
	Digest string
}

// ResolveSmokeCommand returns the current operator command and a digest over
// its exact arguments and check parameters.
func ResolveSmokeCommand(check verification.CommandCheck) ([]string, digest.Digest, error) {
	if err := check.Validate(); err != nil {
		return nil, digest.Digest{}, err
	}
	commands, err := SmokeCommands(os.Getenv(SmokeCommandsEnv))
	if err != nil {
		return nil, digest.Digest{}, err
	}
	args, ok := commands[check.Command]
	if !ok {
		return nil, digest.Digest{}, errors.New("smoke command is not registered")
	}
	value, err := json.Marshal(struct {
		Check verification.CommandCheck
		Args  []string
	}{check, args})
	if err != nil {
		return nil, digest.Digest{}, err
	}
	return args, digest.Of(value), nil
}
