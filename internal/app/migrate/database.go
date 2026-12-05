package migrate

import (
	"slices"
	"time"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/release"
)

func translateDatabase(spec config.Spec, commands config.DatabaseCommands) (release.DatabaseHooks, bool) {
	forward, okForward := translateDatabaseCommand(spec.DatabaseMigrate(), spec.Target.Ref, commands)
	reverse, okReverse := translateDatabaseCommand(spec.DatabaseRollbackHook(), spec.Target.Ref, commands)
	hooks := release.DatabaseHooks{Forward: forward, Reverse: reverse, BackwardCompatible: spec.DatabaseBackwardCompatible()}
	if forward.Command != "" {
		hooks.When = release.DatabaseTiming(spec.DatabaseMigrateWhen())
	}
	return hooks, okForward && okReverse && hooks.Validate() == nil
}

func translateDatabaseCommand(hook *config.DatabaseRollback, targetRef string, commands config.DatabaseCommands) (release.DatabaseCommand, bool) {
	if hook == nil {
		return release.DatabaseCommand{}, true
	}
	var result release.DatabaseCommand
	if hook.Timeout != "" {
		timeout, err := time.ParseDuration(hook.Timeout)
		if err != nil || timeout <= 0 {
			return release.DatabaseCommand{}, false
		}
		result.Timeout = timeout
	}
	for name, targets := range commands {
		if args, registered := targets[targetRef]; registered && len(args) > 0 && slices.Equal(args, hook.Command) {
			if result.Command != "" {
				return release.DatabaseCommand{}, false
			}
			result.Command = name
		}
	}
	return result, result.Command != "" && result.Validate() == nil
}
