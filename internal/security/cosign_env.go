package security

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RegistryAuth is the credential cosign may present to one registry when it
// fetches a signature or attestation of a private image.
type RegistryAuth struct {
	Host     string // bare registry host, optionally with a port: ghcr.io
	Username string
	Password string
}

// Configured reports whether there is a credential to present.
func (a RegistryAuth) Configured() bool { return a.Username != "" || a.Password != "" }

// ErrRegistryHost reports a credential host that is not a bare registry name.
var ErrRegistryHost = errors.New("registry credential host must be a bare host such as ghcr.io")

// WriteDockerConfig creates a private directory under parent holding a Docker
// config.json that authenticates Host and no other registry, and returns the
// directory, for DOCKER_CONFIG.
//
// cosign reads registry credentials from DOCKER_CONFIG. A flag would put the
// secret on cosign's command line, which every process on the host can read;
// the file is 0600 in a 0700 directory instead, readable only by this user.
func (a RegistryAuth) WriteDockerConfig(parent string) (string, error) {
	host := strings.TrimSpace(a.Host)
	if host == "" || strings.ContainsAny(host, "/@ \t\r\n") || strings.Contains(host, "://") {
		return "", ErrRegistryHost
	}
	dir, err := os.MkdirTemp(parent, "rollops-cosign-auth-")
	if err != nil {
		return "", fmt.Errorf("registry auth: create config dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("registry auth: restrict config dir: %w", err)
	}
	raw, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte(a.Username + ":" + a.Password)),
			},
		},
	})
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("registry auth: encode config: %w", err)
	}
	if err := writePrivate(filepath.Join(dir, "config.json"), raw); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func writePrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("registry auth: create config: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("registry auth: write config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("registry auth: write config: %w", err)
	}
	return nil
}

// cosignRunner returns the exec runner for cosign with extra environment
// entries, such as DOCKER_CONFIG.
//
// cosign does not get the daemon's own ROLLOPS_* settings: those carry the
// admin token, the UI password and the registry token, and cosign needs none
// of them. Everything else (PATH, HOME, proxies, CA bundles, TUF_ROOT) passes
// through, and an entry in extra replaces the inherited one.
func cosignRunner(extra []string) func(ctx context.Context, name string, args ...string) (string, error) {
	return func(ctx context.Context, name string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = cosignEnviron(os.Environ(), extra)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
}

func cosignEnviron(parent, extra []string) []string {
	replaced := make(map[string]struct{}, len(extra))
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			replaced[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(parent)+len(extra))
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := replaced[k]; ok || strings.HasPrefix(k, "ROLLOPS_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}
