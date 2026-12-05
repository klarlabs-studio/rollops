package pluginhost

import (
	"os"
	"path/filepath"
	"strings"
)

// InstallationDir is the directory managed by the operator's plugin installer.
func InstallationDir() string {
	if dir := os.Getenv("ROLLOPS_PLUGIN_DIR"); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".rollops", "plugins")
	}
	return "rollops-plugins"
}

// ValidInstalledName accepts a single filename inside the installation directory.
func ValidInstalledName(name string) bool {
	return filepath.IsLocal(name) && name != "." && name == filepath.Base(name) && !strings.ContainsAny(name, "\\:\x00")
}
