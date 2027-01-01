// Package cli is the Rollops command surface, shared by both modes: in-process
// (one-shot, engine linked directly) and gRPC client (talking to a running
// daemon). Both modes use the same v1 catalog operations.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/version"
)

// App is a configured CLI.
type App struct {
	Typed         *TypedOperations
	Out           io.Writer
	ErrOut        io.Writer
	Interactive   bool                                 // Out is a terminal that can display the help mark.
	CheckUpdate   func(context.Context) version.Update // optional for version and doctor
	Doctor        Doctor
	PluginFetcher PluginFetcher                                                          // overrides plugin source retrieval (tests)
	CosignRun     func(ctx context.Context, name string, args ...string) (string, error) // overrides the cosign runner (tests)
	HTTPClient    *http.Client                                                           // for registry fetches (tests)
}

// DaemonProbe checks whether a daemon can be reached and authenticated, and
// reports the version it announced ("" when it announced none).
type DaemonProbe func(ctx context.Context, addr, token string) (string, error)

// Doctor configures the CLI's release-readiness diagnostics.
type Doctor struct {
	DBPath         string
	DaemonAddr     string
	Token          string
	Probe          DaemonProbe
	Notifier       notify.Notifier // when set, doctor sends a test event
	NotifyChannels []string        // channel names for display (email, webhook)
	// Governor, when set, is the external governance provider. doctor asks it a
	// question it can safely answer to prove it is reachable — because this gate fails
	// closed, and an operator should learn it is unreachable from doctor rather than
	// from a refused deploy during an incident.
	Governor    governance.Provider
	GovernorURL string
	// ToolProbe reports a render tool's version (kubectl/helm), or an error when
	// it is missing/unusable. Injectable for tests; defaults to execToolProbe.
	ToolProbe ToolProbe
}

// ToolProbe returns a render tool's version line, or an error when the tool is
// absent or fails to report a version.
type ToolProbe func(ctx context.Context, name string, args ...string) (string, error)

// execToolProbe locates a render tool and reads its version, so `doctor` can
// confirm a Kubernetes target's kustomize/Helm rendering will work before a
// rollout depends on it.
func execToolProbe(ctx context.Context, name string, args ...string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found on PATH", name)
	}
	out, err := exec.CommandContext(ctx, path, args...).CombinedOutput()
	line := strings.TrimSpace(firstLine(string(out)))
	if err != nil {
		if line != "" {
			return "", fmt.Errorf("%s: %s", err, line)
		}
		return "", err
	}
	if line == "" {
		line = path
	}
	return line, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Run dispatches a command. Returns a non-nil error on failure; the caller maps
// that to an exit code.
func (a *App) Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return a.usage()
	}
	cmd, rest := args[0], args[1:]
	if IsTypedCommand(cmd) {
		return a.runTyped(ctx, cmd, rest)
	}
	switch cmd {
	case "rollout":
		if len(rest) > 0 && rest[0] == "fleet" {
			return errors.New("use rollops fleet <group>")
		}
		return errors.New("use rollops migrate config <file> to translate a RolloutConfig and rollops target-history to inspect saved rollouts")
	case "doctor":
		if requestsJSON(rest) {
			return a.doctorJSON(ctx, rest)
		}
		err := a.doctor(ctx, rest)
		a.printUpdate(ctx)
		return err
	case "plugin":
		return a.plugin(ctx, rest)
	case "migrate":
		return a.migrate(ctx, rest)
	case "version", "--version":
		return a.version(ctx, rest)
	case "help", "-h", "--help":
		return a.usage()
	case "apply":
		return errors.New("use rollops deploy --plan-id <id> --plan-hash <hash>; use rollops migrate config <file> to translate a RolloutConfig")
	case "approve":
		return errors.New("use rollops review <plan-id> --plan-hash <hash> --decision grant")
	case "reject":
		return errors.New("use rollops review <plan-id> --plan-hash <hash> --decision deny --reason <reason>")
	case "abort":
		return errors.New("use rollops cancel <deployment-id>")
	default:
		return fmt.Errorf("unknown command %q (see rollops help)", cmd)
	}
}

func (a *App) doctor(ctx context.Context, args []string) error {
	var failed []string
	var cfg *config.Config
	if len(args) > 0 {
		docs, _, err := loadDocumentsArg(args[:1])
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "config: fail (%v)\n", err)
			failed = append(failed, "config")
		} else {
			_, _ = fmt.Fprintf(a.Out, "config: ok (%s) — %d rollout(s)\n", args[0], len(docs))
			for _, d := range docs {
				if note := d.Config.HonestStrategy(); note != "" {
					_, _ = fmt.Fprintf(a.Out, "strategy %s: %s\n", d.Config.Spec.Target.Ref, note)
				}
			}
			if len(docs) > 0 {
				cfg = docs[0].Config // probe tools from first member
			}
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "config: skipped (pass rollops.yaml to validate)")
	}

	if path := os.Getenv("ROLLOPS_CLUSTERS"); path != "" {
		clusters, err := config.LoadClustersFile(path)
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "clusters: fail (%v)\n", err)
			failed = append(failed, "clusters")
		} else {
			_, _ = fmt.Fprintf(a.Out, "clusters: ok (%s) — %d cluster(s)\n", path, len(clusters))
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "clusters: skipped (set ROLLOPS_CLUSTERS for cluster generators)")
	}

	// Render-tool readiness: a Kubernetes target renders through kubectl (always)
	// and helm (only when the spec uses a Helm source). Probe just what the config
	// needs, so a kustomize-only user is not told to install helm.
	if cfg != nil && cfg.Spec.Target.Kind == "kubernetes" {
		failed = append(failed, a.probeRenderTools(ctx, cfg.Spec.Target.Spec)...)
	}

	if a.Doctor.DaemonAddr != "" {
		if a.Doctor.Probe == nil {
			_, _ = fmt.Fprintln(a.Out, "daemon: fail (probe not configured)")
			failed = append(failed, "daemon")
		} else if daemonVersion, err := a.Doctor.Probe(ctx, a.Doctor.DaemonAddr, a.Doctor.Token); err != nil {
			_, _ = fmt.Fprintf(a.Out, "daemon: fail (%v)\n", err)
			failed = append(failed, "daemon")
		} else {
			switch {
			case daemonVersion == "":
				// Older than the version handshake, so the skew cannot be
				// measured — say that rather than claim they match.
				_, _ = fmt.Fprintf(a.Out, "daemon: ok (%s, version not reported — older than this check)\n", a.Doctor.DaemonAddr)
			case daemonVersion != version.Version:
				// The daemon runs the rollouts: a client fix is not in force
				// until the daemon has it, so this fails the check.
				_, _ = fmt.Fprintf(a.Out, "daemon: fail (%s runs %s, this client is %s — update the daemon)\n",
					a.Doctor.DaemonAddr, daemonVersion, version.Version)
				failed = append(failed, "daemon")
			default:
				_, _ = fmt.Fprintf(a.Out, "daemon: ok (%s, %s)\n", a.Doctor.DaemonAddr, daemonVersion)
			}
		}
	} else {
		dbPath := a.Doctor.DBPath
		if dbPath == "" {
			dbPath = "rollops.db"
		}
		backup, err := sqlite.MigrationBackupFromEnv(os.Getenv)
		var db *sqlite.Store
		if err == nil {
			db, err = sqlite.Open(dbPath, sqlite.WithMigrationBackup(backup))
		}
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "database: fail (%v)\n", err)
			failed = append(failed, "database")
		} else {
			_ = db.Close()
			_, _ = fmt.Fprintf(a.Out, "database: ok (%s)\n", dbPath)
		}
	}

	if a.Doctor.Notifier != nil {
		if err := a.Doctor.Notifier.Notify(ctx, notify.Event{Kind: notify.Test, TargetRef: "doctor"}); err != nil {
			_, _ = fmt.Fprintf(a.Out, "notify: fail (%v)\n", err)
			failed = append(failed, "notify")
		} else {
			_, _ = fmt.Fprintf(a.Out, "notify: ok (%s)\n", strings.Join(a.Doctor.NotifyChannels, ", "))
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "notify: skipped (set ROLLOPS_BRIEFKASTEN_URL, ROLLOPS_SMTP_ADDR, or ROLLOPS_WEBHOOK_URL)")
	}

	if a.Doctor.Governor != nil {
		// A probe rather than a real request: action "probe" tells a governor this is a
		// readiness check and not a deploy it should record. Its verdict is irrelevant —
		// a governor answering "no" is still working. Only an error means trouble, and
		// with this gate failing closed, an unreachable governor blocks every apply.
		_, err := a.Doctor.Governor.Evaluate(ctx, governance.Request{Action: "probe", TargetRef: "doctor"})
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "governance: fail (%v) — applies will be refused while this is unreachable\n", err)
			failed = append(failed, "governance")
		} else {
			_, _ = fmt.Fprintf(a.Out, "governance: ok (%s, fail-closed)\n", a.Doctor.GovernorURL)
		}
	} else {
		_, _ = fmt.Fprintln(a.Out, "governance: skipped (set ROLLOPS_GOVERNANCE_URL to require external approval)")
	}

	if len(failed) > 0 {
		return fmt.Errorf("doctor failed: %s", strings.Join(failed, ", "))
	}
	return nil
}

// probeRenderTools checks the render tools a Kubernetes target needs and prints
// an ok/fail line per tool, returning the names that failed. kubectl is always
// required (cluster apply/diff + kustomize); helm only when the spec renders a
// Helm chart.
func (a *App) probeRenderTools(ctx context.Context, spec map[string]any) []string {
	probe := a.Doctor.ToolProbe
	if probe == nil {
		probe = execToolProbe
	}
	var failed []string
	check := func(name string, args ...string) {
		ver, err := probe(ctx, name, args...)
		if err != nil {
			_, _ = fmt.Fprintf(a.Out, "%s: fail (%v)\n", name, err)
			failed = append(failed, name)
			return
		}
		_, _ = fmt.Fprintf(a.Out, "%s: ok (%s)\n", name, ver)
	}
	check("kubectl", "version", "--client")
	if specUsesHelm(spec) {
		check("helm", "version", "--short")
	}
	return failed
}

// specUsesHelm reports whether a Kubernetes target spec renders a Helm chart —
// via the flat `helm` key or a `manifestFrom.helm` referenced source.
func specUsesHelm(spec map[string]any) bool {
	if _, ok := spec["helm"]; ok {
		return true
	}
	if mf, ok := spec["manifestFrom"].(map[string]any); ok {
		if _, ok := mf["helm"]; ok {
			return true
		}
	}
	return false
}

// terminalMark is a 12×12 raster of docs/brand/rollops-mark.svg, using
// half blocks to keep the proportions in a terminal.
const terminalMark = `   ▄▄▄▄▄▄
 ▄██▀▀▀▀██▄
 ██      ██
 ██▄    ▄██
 █████████
 ▀▀     ▀▀▀

`

func (a *App) usage() error {
	if a.Interactive {
		_, _ = fmt.Fprint(a.Out, terminalMark)
	}
	_, _ = fmt.Fprint(a.Out, `rollops <command> [args]

Catalog:
  project create <name>                 create a project
  environment create <request.json>      create a typed environment
  artifact register <request.json>       register an immutable artifact
  release create <request.json>          create a release from existing artifacts
  project|environment|artifact|release  list or get catalog objects

Delivery:
  plan <environment-id> --release <id> --strategy rolling|direct|canary|blue-green
    [--reactivates-retirement <plan-id>]
  plan show <plan-id>                    inspect a stored plan
  diff <environment-id> --release <id> --strategy rolling|direct|canary|blue-green
  review <plan-id> --plan-hash <hash> --decision grant|deny
  retire plan <deployment-id> [--supersedes <plan-id>]
  retire apply <plan-id> --plan-hash <hash>
  retire status <plan-id>
  relinquish plan <deployment-id>       stop managing a target, leave it running
  relinquish apply <plan-id> --plan-hash <hash>
  relinquish status <plan-id>
  deploy --plan-id <id> --plan-hash <hash>
  status|verify|promote|cancel|pause|resume <deployment-id>
  rollback <deployment-id|environment-id>
  history <environment-id>               list deployments
  fleet <group>                          summarize the latest phase per target
  target-drift                            list recorded fleet drift
  recent-target-activity                  list recent deployment and rollout records
  target-history <target-ref>             list retained rollout transitions
  target-history --rollout-id <id>         list transitions for one original rollout
  timeline <deployment-id|plan-id>       list deployment or plan events

Pass --output json for machine output, or --help to see command usage.
  freeze [reason] and unfreeze set the global deployment freeze.

  doctor [config.yaml]                   check local and daemon readiness
  plugin <operation>                     manage plugins
  migrate config <file>                  preview RolloutConfig translation
  migrate state <database>               inventory unfinished original rollout work
  version                                print build version
`)
	return nil
}

func readConfigFileArg(args []string) ([]byte, string, error) {
	if len(args) < 1 {
		return nil, "", fmt.Errorf("config file path required")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return nil, "", fmt.Errorf("read config: %w", err)
	}
	return data, filepath.Dir(args[0]), nil
}

// loadDocumentsArg expands a RolloutConfig or RolloutSet the same way the
// watcher does, and loads ROLLOPS_CLUSTERS for cluster generators.
func loadDocumentsArg(args []string) ([]config.NamedConfig, string, error) {
	data, root, err := readConfigFileArg(args)
	if err != nil {
		return nil, "", err
	}
	if err := config.LoadClusterRegistryEnv(os.Getenv); err != nil {
		return nil, "", err
	}
	docs, err := config.LoadDocuments(data, args[0])
	if err != nil {
		return nil, "", err
	}
	return docs, root, nil
}
