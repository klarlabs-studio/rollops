package version

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	releasesURL   = "https://api.github.com/repos/klarlabs-studio/rollops/releases/latest"
	checkInterval = 24 * time.Hour
	checkTimeout  = 2 * time.Second
	cacheName     = "release-check.json"
)

const (
	// NotChecked means no usable release answer is available.
	NotChecked = "not_checked"
	// UpToDate means the public release is at or below the installed version.
	UpToDate = "up_to_date"
	// UpdateAvailable means the public release is newer.
	UpdateAvailable = "update_available"
)

// Update reports the result of the optional CLI update check.
type Update struct {
	Status         string `json:"status"`
	LatestVersion  string `json:"latest_version,omitempty"`
	CurrentVersion string `json:"current_version,omitempty"`
}

// CheckForUpdate checks for a newer public release from an interactive CLI.
func CheckForUpdate(ctx context.Context, terminal bool) Update {
	if !allowUpdateCheck(terminal) {
		return Update{Status: NotChecked}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Update{Status: NotChecked}
	}
	return checkUpdate(ctx, Version, home, func(ctx context.Context) string {
		return fetchLatest(ctx, newReleaseClient(), releasesURL)
	})
}

func allowUpdateCheck(terminal bool) bool {
	if !terminal {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ROLLOPS_UPDATE_CHECK"))) {
	case "off", "false", "0":
		return false
	}
	for _, name := range []string{
		"CI", "CONTINUOUS_INTEGRATION", "GITHUB_ACTIONS", "GITLAB_CI", "JENKINS_URL",
		"TF_BUILD", "BUILDKITE", "CIRCLECI", "TRAVIS", "TEAMCITY_VERSION", "DRONE", "BITBUCKET_BUILD_NUMBER",
	} {
		if _, set := os.LookupEnv(name); set {
			return false
		}
	}
	return true
}

func checkUpdate(ctx context.Context, current, home string, latest func(context.Context) string) Update {
	skipped := Update{Status: NotChecked}
	current = stableVersion(current)
	if current == "" || !filepath.IsAbs(home) || ctx.Err() != nil {
		return skipped
	}
	root, err := openUpdateDir(home)
	if err != nil {
		return skipped
	}
	defer func() { _ = root.Close() }()
	if !updateCheckEnabled(root) {
		return skipped
	}
	lock, err := lockUpdateDir(root)
	if err != nil {
		return skipped
	}
	defer func() { _ = lock.Close() }()

	now := time.Now()
	cache := readUpdateCache(root, now)
	if cache.AttemptedAt.IsZero() {
		cache.AttemptedAt = now
		// Record the attempt first, so timeouts and interrupted checks are
		// throttled too. Skip the request if it cannot be recorded.
		if err := cache.write(root); err != nil {
			return skipped
		}
		cache.LatestVersion = latest(ctx)
		if cache.LatestVersion != "" {
			if err := cache.write(root); err != nil {
				return skipped
			}
		}
	}
	if cache.LatestVersion == "" {
		return skipped
	}
	status := UpToDate
	if newerVersion(cache.LatestVersion, current) {
		status = UpdateAvailable
	}
	return Update{Status: status, LatestVersion: cache.LatestVersion, CurrentVersion: current}
}

func openUpdateDir(home string) (*os.Root, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(".rollops", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return root.OpenRoot(".rollops")
}

func updateCheckEnabled(root *os.Root) bool {
	body, err := readUpdateFile(root, "config.yaml", 16<<10)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	var settings struct {
		UpdateCheck *bool `yaml:"updateCheck"`
	}
	return err == nil && yaml.Unmarshal(body, &settings) == nil &&
		(settings.UpdateCheck == nil || *settings.UpdateCheck)
}

type updateCache struct {
	AttemptedAt   time.Time `json:"attempted_at"`
	LatestVersion string    `json:"latest_version,omitempty"`
}

func readUpdateCache(root *os.Root, now time.Time) updateCache {
	body, err := readUpdateFile(root, cacheName, 1024)
	var cache updateCache
	if err != nil || json.Unmarshal(body, &cache) != nil ||
		cache.AttemptedAt.IsZero() || cache.AttemptedAt.After(now) ||
		now.Sub(cache.AttemptedAt) >= checkInterval ||
		(cache.LatestVersion != "" && stableVersion(cache.LatestVersion) != cache.LatestVersion) {
		return updateCache{}
	}
	return cache
}

func (cache updateCache) write(root *os.Root) error {
	body, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	name := ".release-check-" + rand.Text()
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(name) }()
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(name, cacheName)
}

func readUpdateFile(root *os.Root, name string, limit int64) ([]byte, error) {
	file, err := openUpdateFile(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	if name == cacheName && !privateCacheFile(info) {
		return nil, errors.New("expected a private release cache")
	}
	return readLimited(file, limit)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(body)) > limit {
		return nil, errors.New("release check input is too large")
	}
	return body, err
}

func newReleaseClient() *http.Client {
	return &http.Client{
		Timeout: checkTimeout,
		Transport: &http.Transport{
			Proxy:                  http.ProxyFromEnvironment,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 16 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func fetchLatest(ctx context.Context, client *http.Client, endpoint string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "release-check")
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	body, err := readLimited(res.Body, 512<<10)
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err != nil || json.Unmarshal(body, &release) != nil || release.Draft || release.Prerelease {
		return ""
	}
	return stableVersion(release.Tag)
}

var stableTag = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func stableVersion(tag string) string {
	tag = strings.TrimPrefix(tag, "v")
	if len(tag) > 64 || !stableTag.MatchString(tag) {
		return ""
	}
	return tag
}

func newerVersion(latest, current string) bool {
	installed := strings.Split(current, ".")
	for i, part := range strings.Split(latest, ".") {
		if len(part) != len(installed[i]) {
			return len(part) > len(installed[i])
		}
		if part != installed[i] {
			return part > installed[i]
		}
	}
	return false
}
