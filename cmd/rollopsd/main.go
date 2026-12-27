// Command rollopsd is the Rollops daemon: the always-on reconciler that fires
// due schedules and serves the engine behind authenticated HTTP/JSON and gRPC
// APIs. It links the same engine library as the one-shot CLI, so the two paths
// stay behaviourally identical.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/klarlabs-studio/auth-go/adapters/memory"
	"github.com/klarlabs-studio/auth-go/domain"
	mcpserver "go.klarlabs.de/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"go.klarlabs.de/rollops/internal/api"
	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/audit"
	"go.klarlabs.de/rollops/internal/boot"
	"go.klarlabs.de/rollops/internal/config"
	"go.klarlabs.de/rollops/internal/domain/identity"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/git"
	"go.klarlabs.de/rollops/internal/grpcapi"
	"go.klarlabs.de/rollops/internal/imageupdate"
	"go.klarlabs.de/rollops/internal/mcp"
	"go.klarlabs.de/rollops/internal/metrics"
	"go.klarlabs.de/rollops/internal/procgroup"
	"go.klarlabs.de/rollops/internal/reconcile"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/servertls"
	"go.klarlabs.de/rollops/internal/store"
	"go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/ui"
	"go.klarlabs.de/rollops/internal/version"
)

func main() {
	err := runWith(os.Args[1:], os.Stdout, os.Stderr)
	switch code := exitCode(err); code {
	case 0:
	case 2: // the usage is already on stderr
		os.Exit(code)
	default:
		fmt.Fprintln(os.Stderr, "rollopsd:", err)
		os.Exit(code)
	}
}

const usage = `usage: rollopsd                       start the server (configured by ROLLOPS_* environment variables)
       rollopsd version               print the version
       rollopsd backup <destination>  write a consistent copy of the store
       rollopsd help                  print this help
`

// usageError is an argument rollopsd does not know. It ends with exit code 2
// before anything is opened, bound or cloned (#446).
type usageError struct{ arg string }

func (e usageError) Error() string { return fmt.Sprintf("unknown argument %q", e.arg) }

func exitCode(err error) int {
	var unknown usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &unknown):
		return 2
	default:
		return 1
	}
}

func run(args []string) error { return runWith(args, os.Stdout, os.Stderr) }

// runWith reads the arguments before anything else: only no argument at all
// starts the server, so help or a typing error beside a running server
// touches nothing (#446).
func runWith(args []string, stdout, stderr io.Writer) error {
	dbPath := envOr("ROLLOPS_DB", "rollops.db")
	switch {
	case len(args) == 0:
		return serve(dbPath)
	case len(args) == 1 && (args[0] == "version" || args[0] == "--version"):
		_, _ = fmt.Fprintln(stdout, version.String())
		return nil
	case args[0] == "backup":
		if len(args) != 2 || args[1] == "" {
			return fmt.Errorf("usage: rollopsd backup <destination>")
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return backupStore(ctx, dbPath, args[1])
	case len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help"):
		_, _ = fmt.Fprint(stdout, usage)
		return nil
	default:
		_, _ = fmt.Fprint(stderr, usage)
		return usageError{arg: args[0]}
	}
}

func serve(dbPath string) error {
	addr := envOr("ROLLOPS_ADDR", ":8080")

	// Zero-trust transport: TLS 1.3 on every non-loopback listener, mTLS on the
	// machine control plane when a client CA is configured. A nil tlsCfg means
	// plaintext, which is only permitted on a loopback bind (see
	// ensureTransportSecure).
	tlsCfg, err := servertls.FromEnv()
	if err != nil {
		return err
	}

	// Bind the listeners before the store is opened and before anything is
	// cloned: a second rollopsd beside a running one ends here, without a
	// trace (#446). Fail closed on plaintext exposure first: a non-loopback
	// bind ships bearer tokens and the UI password in cleartext. Native TLS is
	// required for any non-loopback bind (no override); loopback binds may stay
	// plaintext for a same-host reverse proxy / in-pod sidecar-mesh hop.
	if err := ensureTransportSecure(addr, "HTTP", tlsCfg); err != nil {
		return err
	}
	grpcAddr, mcpAddr := os.Getenv("ROLLOPS_GRPC_ADDR"), os.Getenv("ROLLOPS_MCP_ADDR")
	if grpcAddr != "" {
		if err := ensureTransportSecure(grpcAddr, "gRPC", tlsCfg); err != nil {
			return err
		}
	}
	if mcpAddr != "" {
		if err := ensureTransportSecure(mcpAddr, "MCP", tlsCfg); err != nil {
			return err
		}
	}
	httpLis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = httpLis.Close() }()
	var grpcLis net.Listener
	if grpcAddr != "" {
		if grpcLis, err = net.Listen("tcp", grpcAddr); err != nil {
			return err
		}
		defer func() { _ = grpcLis.Close() }()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	specs, err := loadWatchSpecs(os.Getenv("ROLLOPS_WATCH"))
	if err != nil {
		return err
	}

	db, err := openStartupStore(ctx, dbPath, os.Getenv("ROLLOPS_SQLITE_RECOVERY") == "stage")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// Registry credentials for cosign, so admission and the artifact gate can
	// verify private images. They are written once, to a private Docker config
	// under the writable temp dir, and removed on shutdown; cosign reads them
	// through DOCKER_CONFIG, never from its command line.
	cosignEnv, removeCosignAuth, err := boot.Config{Getenv: os.Getenv, Log: os.Stderr}.CosignEnvironment(os.TempDir())
	if err != nil {
		return err
	}
	defer removeCosignAuth()

	engOpts, err := boot.Config{Getenv: os.Getenv, Store: db, Log: os.Stderr, CosignEnv: cosignEnv}.Options(context.Background())
	if err != nil {
		return err
	}
	engOpts = append(engOpts, engine.WithObservationWindow(observationWindow(reconcileInterval(os.Getenv))))
	eng := engine.New(db, target.Builtin(), engOpts...)

	// A single bootstrap admin token from the environment; production swaps this
	// for mTLS / an external IdP. Never anonymous.
	auth := api.TokenAuth{}
	if tok := os.Getenv("ROLLOPS_ADMIN_TOKEN"); tok != "" {
		auth[tok] = rollout.Identity{Kind: "human", Name: "admin"}
	}
	var httpAuth api.Authenticator = auth
	oidcAuth := buildOIDCAuth()
	if oidcAuth != nil {
		httpAuth = api.ChainAuth{auth, oidcAuth}
	}
	// Build the RBAC policy (bootstrap defaults + optional policy file + OIDC group
	// binds). A bad policy file is fatal at startup — fail closed, not open.
	policy, err := buildPolicy(oidcAuth != nil)
	if err != nil {
		return err
	}
	// MCP bearer tokens, built up-front so the SIGHUP handler can rotate them
	// alongside the policy. Startup failure is fail-closed (empty map rejects
	// every caller) and loud; the MCP listener below reports the count.
	mcpTokens, err := loadMCPTokens()
	if err != nil {
		fmt.Fprintf(os.Stderr, "rollopsd: MCP tokens unavailable, MCP will reject all callers: %v\n", err)
		mcpTokens = api.TokenAuth{}
	}
	mcpAuth := api.NewSwappableTokenAuth(mcpTokens)

	// Hot-reload on SIGHUP: rebuild and atomically swap the RBAC policy and the
	// MCP tokens. A bad file keeps the current value (logged), so a typo can't
	// lock everyone out mid-flight — which is also why the loaders distinguish
	// "failed to load" from "loaded, and empty".
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGHUP)
		for range ch {
			fresh, err := buildPolicy(oidcAuth != nil)
			if err != nil {
				fmt.Fprintf(os.Stderr, "rollopsd: policy reload failed, keeping current: %v\n", err)
			} else {
				policy.ReplaceWith(fresh)
				fmt.Fprintln(os.Stderr, "rollopsd: RBAC policy reloaded")
			}
			tokens, err := loadMCPTokens()
			if err != nil {
				fmt.Fprintf(os.Stderr, "rollopsd: MCP token reload failed, keeping current: %v\n", err)
				continue
			}
			mcpAuth.Replace(tokens)
			fmt.Fprintf(os.Stderr, "rollopsd: MCP tokens reloaded (%d token(s))\n", mcpAuth.Len())
		}
	}()

	// Self-observability: /metrics, /readyz, /livez unauthenticated for
	// scrapers and kubelet probes; everything else behind the authenticated API.
	met := metrics.New()
	top := http.NewServeMux()
	top.Handle("/metrics", met.Handler())
	top.HandleFunc("/readyz", readyzHandler(db.Ready))
	// /livez fails when the cgroup is nearly out of process slots — the gap
	// the v0.34.3 zombie leak exposed: readiness stayed green while every
	// reconcile failed with "cannot fork". See internal/procgroup.
	top.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) {
		code, body := procgroup.LivezStatus(procgroup.DefaultCgroupRoot, procgroup.DefaultHeadroom)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
	// "Sync now" triggers an immediate reconcile of the watched repos.
	var watcher *reconcile.Watcher
	// GitHub HMAC webhook sits on the top mux (not the bearer-gated API) so
	// GitHub can POST without a token. Unset ROLLOPS_WEBHOOK_SECRET → 404.
	attachGitHubWebhook(top, os.Getenv("ROLLOPS_WEBHOOK_SECRET"), func(ctx context.Context, hint string) {
		if watcher != nil {
			watcher.TickHint(ctx, hint)
		}
	})
	catalog := catalogapi.New(ctx, eng, db, policy)
	defer func() { stop(); catalog.Wait() }()
	// The console enforces the same RBAC policy as the REST API (WithPolicy), and
	// acts as the real per-request identity injected by uiAuth — never a static
	// admin. The actor arg is legacy and unused for authorization.
	uiHandler := uiAuth(ui.New(eng,
		ui.WithPolicy(policy),
		ui.WithCatalog(catalog),
		ui.WithSync(func(ctx context.Context) error {
			if watcher != nil {
				watcher.Tick(ctx)
			}
			return nil
		})).Handler(), oidcAuth)
	top.Handle("/ui", uiHandler)
	top.Handle("/ui/", uiHandler)
	// The programmatic REST API requires a verified client cert when mTLS is
	// configured; the browser UI (above) shares this listener but is gated by
	// server TLS + OIDC/session auth only, because browsers can't present client
	// certs. See requireClientCertIfConfigured.
	top.Handle("/", requireClientCertIfConfigured(api.Handler(catalog, httpAuth), tlsCfg))

	// Timeouts bound slow/idle clients (pre-auth slowloris protection). The read
	// header timeout is tight; overall read/write are generous enough for large
	// config uploads and streamed responses.
	srv := &http.Server{
		Addr:              addr,
		Handler:           top,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if tlsCfg != nil {
		// VerifyClientCertIfGiven: the UI must connect without a client cert, but
		// a presented one is verified against the CA so the REST API middleware can
		// require it (per-surface mTLS on a shared listener).
		tc, err := tlsCfg.ServerTLS(false)
		if err != nil {
			return err
		}
		srv.TLSConfig = tc
	}

	// Reconcile tick: fire due schedules.
	go scheduleLoop(ctx, eng, deploy.New(eng, db), catalog)

	// Cluster registry for RolloutSet cluster generators (multi-cluster Phase 2).
	// Must be set before the watcher loads configs.
	if path := os.Getenv("ROLLOPS_CLUSTERS"); path != "" {
		clusters, err := config.LoadClustersFile(path)
		if err != nil {
			return err
		}
		config.SetClusterRegistry(clusters)
		fmt.Fprintf(os.Stderr, "rollopsd: cluster registry %d entr(y/ies) from %s\n", len(clusters), path)
	}

	// Git-watch reconciliation: if repos are configured (ROLLOPS_WATCH points to
	// a JSON list of {name,url,branch,path}), watch and reconcile them on a tick.
	if len(specs) > 0 {
		aud := audit.New(os.Stderr)
		workdir := envOr("ROLLOPS_WORKDIR", filepath.Join(os.TempDir(), "rollops-repos"))
		watcherOpts := []reconcile.WatcherOption{
			reconcile.WithCatalogDrift(deploy.New(eng, db), policy),
			reconcile.WithLogger(func(format string, args ...any) {
				fmt.Fprintf(os.Stderr, "rollopsd: "+format+"\n", args...)
			}),
		}
		// Releases declared in Git are registered only when verification admits
		// them (ADR-0010); without a key and builder policy they are refused.
		if admission := (boot.Config{Getenv: os.Getenv, CosignEnv: cosignEnv}).DeclarationAdmission(); admission != nil {
			watcherOpts = append(watcherOpts, reconcile.WithDeclarationAdmission(admission),
				// A watch with its own admissionKeyFile verifies with that
				// key alone; every other watch keeps this admission (ADR-0013).
				reconcile.WithWatchKeyAdmission(func(keyPath string) deploy.Admission { return admission.WithKey(keyPath) }))
			fmt.Fprintf(os.Stderr, "rollopsd: declared releases admitted by signature + provenance from %s\n",
				strings.Join(admission.Provenance.AllowedBuilders, ", "))
		} else {
			fmt.Fprintln(os.Stderr, "rollopsd: declared releases are refused: admission needs ROLLOPS_COSIGN_KEY (or a keyless identity) and ROLLOPS_PROVENANCE_BUILDERS")
		}
		if leases, ok := any(db).(store.LeaseStore); ok {
			watcherOpts = append(watcherOpts, reconcile.WithLeaderElection(leases, envOr("ROLLOPS_INSTANCE_ID", "rollopsd"), 2*time.Minute))
		}
		// Registry-poll image automation (replaces keel): configs with an
		// imagePolicy are scanned + bumped back to Git. Registry creds optional.
		if os.Getenv("ROLLOPS_IMAGE_AUTOMATION") != "" {
			scanner := imageupdate.Scanner{
				Username:           os.Getenv("ROLLOPS_REGISTRY_USER"),
				Password:           os.Getenv("ROLLOPS_REGISTRY_TOKEN"),
				ConstrainEndpoints: true,
				CredentialHost:     strings.TrimSpace(os.Getenv("ROLLOPS_REGISTRY_CREDENTIAL_HOST")),
			}
			registries := strings.FieldsFunc(os.Getenv("ROLLOPS_CATALOG_IMAGE_REGISTRIES"), func(r rune) bool {
				return r == ',' || unicode.IsSpace(r)
			})
			watcherOpts = append(watcherOpts, reconcile.WithImageAutomation(&reconcile.ImageAuto{
				Scanner: scanner, Registries: registries,
			}))
		}
		watcherOpts = append(watcherOpts, reconcile.WithMetrics(met))
		w, err := reconcile.NewWatcher(ctx, aud, workdir, specs, watcherOpts...)
		if err != nil {
			return err
		}
		watcher = w
		interval := reconcileInterval(os.Getenv)
		fmt.Fprintf(os.Stderr, "rollopsd: watch poll interval %s\n", interval)
		go watcher.Run(ctx, interval)
	}
	if os.Getenv("ROLLOPS_WEBHOOK_SECRET") != "" {
		fmt.Fprintln(os.Stderr, "rollopsd: GitHub webhook on POST /v1/hooks/github (HMAC); poll remains the safety net")
	}

	// MCP agent surface, embedded by default when an address is configured. It is
	// a machine control-plane surface, so it gets TLS + mTLS (require client cert
	// when a CA is set) exactly like gRPC.
	if mcpAddr != "" {
		// Per-caller bearer auth: each MCP caller presents a token that resolves to
		// a distinct identity, so RBAC applies per caller instead of authorizing
		// every connection as one fixed agent. mTLS (below) still proves a trusted
		// client at the transport; the bearer token proves WHICH caller. Fail-closed:
		// with no token map or an unresolved token the request is rejected before any
		// tool runs.
		mcpOpts := mcp.AuthServeOptions(mcpAuth)
		if tlsCfg != nil {
			tc, err := tlsCfg.ServerTLS(tlsCfg.HasClientCA())
			if err != nil {
				return err
			}
			mcpOpts = append(mcpOpts, mcpserver.WithTLSConfig(tc))
		}
		go func() {
			fmt.Fprintf(os.Stderr, "rollopsd: MCP serving on %s (per-caller bearer auth, %d token(s), TLS=%s mTLS=%s)\n",
				mcpAddr, mcpAuth.Len(), onOff(tlsCfg != nil), onOff(tlsCfg.HasClientCA()))
			_ = mcpserver.ServeHTTP(ctx, mcp.NewServer(catalog), mcpAddr, mcpOpts...)
		}()
	}

	// Typed gRPC surface (CLI daemon mode + agents) on its own port. Machine
	// control plane: TLS + mTLS (require client cert when a CA is set).
	if grpcLis != nil {
		var grpcOpts []grpc.ServerOption
		if tlsCfg != nil {
			tc, err := tlsCfg.ServerTLS(tlsCfg.HasClientCA())
			if err != nil {
				return err
			}
			grpcOpts = append(grpcOpts, grpc.Creds(credentials.NewTLS(tc)))
		}
		gs := grpcapi.NewGRPCServer(catalog, httpAuth, grpcOpts...)
		go func() {
			<-ctx.Done()
			gs.GracefulStop()
		}()
		go func() {
			fmt.Fprintf(os.Stderr, "rollopsd: gRPC on %s (TLS=%s mTLS=%s)\n",
				grpcAddr, onOff(tlsCfg != nil), onOff(tlsCfg.HasClientCA()))
			_ = gs.Serve(grpcLis)
		}()
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx) // graceful drain on SIGTERM
	}()

	fmt.Fprintf(os.Stderr, "rollopsd: listening on %s (db %s) HTTP TLS=%s mTLS(api)=%s\n",
		httpLis.Addr(), dbPath, onOff(tlsCfg != nil), onOff(tlsCfg.HasClientCA()))

	// certs come from the GetCertificate callback, so ServeTLS is called with
	// empty cert/key paths.
	var serveErr error
	if tlsCfg != nil {
		serveErr = srv.ServeTLS(httpLis, "", "")
	} else {
		serveErr = srv.Serve(httpLis)
	}
	if serveErr != nil && serveErr != http.ErrServerClosed {
		return serveErr
	}
	return nil
}

func scheduleLoop(ctx context.Context, eng *engine.Engine, deployments deploy.DeploymentService, catalog *catalogapi.Service) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if err := eng.RecoverStoredDeployments(ctx); err != nil {
				fmt.Fprintln(os.Stderr, "rollopsd: recovering interrupted deployments failed")
			}
			if err := deployments.RecoverStoredRollbacks(ctx); err != nil {
				fmt.Fprintln(os.Stderr, "rollopsd: recovering interrupted rollbacks failed")
			}
			catalog.RecoverAutomaticRollbacks(ctx)
			if err := catalog.FireDueSchedules(ctx, now.UTC()); err != nil {
				fmt.Fprintln(os.Stderr, "rollopsd: processing reviewed deployment schedules failed")
			}

		}
	}
}

// isLoopbackAddr reports whether a listen address binds only the loopback
// interface, in which case plaintext is safe behind a same-host reverse proxy.
// A host of 127.0.0.1, ::1, or localhost is loopback; an empty host (":8080") or
// 0.0.0.0 binds every interface and is NOT loopback. An unresolvable host is
// treated conservatively as non-loopback.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr // no port present; treat the whole value as the host
	}
	switch host {
	case "":
		return false // ":8080" / bare port binds all interfaces
	case "localhost":
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false // a hostname we can't classify → assume exposed
	}
	return ip.IsLoopback()
}

// ensureTransportSecure refuses to serve a surface on a non-loopback address
// without native TLS. There is no override: a routable bind ships bearer tokens
// and the UI password, so it must be encrypted. Loopback binds may stay
// plaintext for a same-host reverse proxy or an in-pod sidecar/mesh hop that
// provides encryption at the network boundary.
func ensureTransportSecure(addr, surface string, tlsCfg *servertls.Config) error {
	if isLoopbackAddr(addr) {
		return nil
	}
	if tlsCfg == nil {
		return fmt.Errorf("refusing to serve %s on non-loopback address %q without TLS: "+
			"set ROLLOPS_TLS_CERT and ROLLOPS_TLS_KEY (see docs/tls.md)", surface, addr)
	}
	return nil
}

// requireClientCertIfConfigured wraps the programmatic REST API with per-surface
// mTLS: when a client CA is configured it rejects any request that did not
// present a verified client certificate. The shared HTTP listener runs
// ClientAuth=VerifyClientCertIfGiven, so a presented client cert is already
// validated against the CA by the TLS stack (populating VerifiedChains); here we
// only require that one is present. The browser UI is deliberately NOT wrapped —
// browsers can't present client certs, so the UI relies on server TLS + OIDC/
// session auth instead. When no CA is configured this is a pass-through.
func requireClientCertIfConfigured(next http.Handler, tlsCfg *servertls.Config) http.Handler {
	if !tlsCfg.HasClientCA() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// onOff renders a boolean posture flag for startup logging.
func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// loadWatchSpecs reads the watched-repo list from a JSON file. Empty path → no
// repos watched (the daemon still serves the API and fires schedules).
func loadWatchSpecs(path string) ([]reconcile.RepoSpec, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read watch config: %w", err)
	}
	var raw []struct {
		Name, URL, Branch, Path string
		CatalogEnvironmentID    string                        `json:"catalogEnvironmentId"`
		CatalogBatch            []reconcile.CatalogBatchEntry `json:"catalogBatch"`
		CatalogMode             config.CatalogMode            `json:"catalogMode"`
		CatalogMarkerOnly       bool                          `json:"catalogMarkerOnly"`
		// Auth for a private repo. TokenFile/DeployKeyPath point at files (mount
		// a Secret); Token is the inline value (env-substituted by the operator).
		Token         string `json:"token"`
		TokenFile     string `json:"tokenFile"`
		DeployKeyPath string `json:"deployKeyPath"`
		// GitHub App: mint short-lived, auto-rotating per-installation tokens
		// instead of a long-lived PAT. All three are required together and take
		// precedence over Token/TokenFile.
		GitHubAppID             string `json:"githubAppId"`
		GitHubInstallationID    string `json:"githubInstallationId"`
		GitHubAppPrivateKeyFile string `json:"githubAppPrivateKeyFile"`
		// AdmissionKeyFile is the public key this watch's declared releases
		// are verified with instead of ROLLOPS_COSIGN_KEY (ADR-0013). Mount it,
		// for example from a ConfigMap; it is checked when the config loads.
		AdmissionKeyFile string `json:"admissionKeyFile"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse watch config: %w", err)
	}
	specs := make([]reconcile.RepoSpec, 0, len(raw))
	for _, r := range raw {
		if r.CatalogEnvironmentID == "" && len(r.CatalogBatch) == 0 && r.CatalogMode != config.CatalogOff {
			return nil, fmt.Errorf("watch repo %q needs catalogEnvironmentId or catalogBatch; use rollops migrate config to translate RolloutConfig", r.Name)
		}
		var catalogEnv identity.EnvironmentID
		if r.CatalogEnvironmentID != "" {
			catalogEnv, err = identity.ParseEnvironmentID(r.CatalogEnvironmentID)
			if err != nil {
				return nil, fmt.Errorf("watch repo %q: catalogEnvironmentId must be an environment ID", r.Name)
			}
		}
		auth := git.Auth{Token: r.Token, DeployKeyPath: r.DeployKeyPath}
		if r.TokenFile != "" {
			b, err := os.ReadFile(r.TokenFile)
			if err != nil {
				return nil, fmt.Errorf("watch repo %q: read tokenFile: %w", r.Name, err)
			}
			auth.Token = strings.TrimSpace(string(b))
		}
		if r.GitHubAppID != "" || r.GitHubInstallationID != "" || r.GitHubAppPrivateKeyFile != "" {
			if r.GitHubAppID == "" || r.GitHubInstallationID == "" || r.GitHubAppPrivateKeyFile == "" {
				return nil, fmt.Errorf("watch repo %q: githubAppId, githubInstallationId, and githubAppPrivateKeyFile are required together", r.Name)
			}
			pem, err := os.ReadFile(r.GitHubAppPrivateKeyFile)
			if err != nil {
				return nil, fmt.Errorf("watch repo %q: read githubAppPrivateKeyFile: %w", r.Name, err)
			}
			app, err := git.NewGitHubApp(r.GitHubAppID, r.GitHubInstallationID, pem)
			if err != nil {
				return nil, fmt.Errorf("watch repo %q: github app: %w", r.Name, err)
			}
			auth.TokenSource = app.Token
		}
		if r.AdmissionKeyFile != "" {
			if err := security.CheckPublicKeyFile(r.AdmissionKeyFile); err != nil {
				return nil, fmt.Errorf("watch repo %q: admissionKeyFile: %w", r.Name, err)
			}
		}
		specs = append(specs, reconcile.RepoSpec{
			Name:               r.Name,
			CatalogEnvironment: catalogEnv,
			CatalogBatch:       r.CatalogBatch,
			CatalogMode:        r.CatalogMode,
			CatalogMarkerOnly:  r.CatalogMarkerOnly,
			URL:                r.URL,
			Ref:                config.RepoRef{Branch: r.Branch, Path: r.Path},
			Auth:               auth,
			AdmissionKeyFile:   r.AdmissionKeyFile,
		})
	}
	return specs, nil
}

// sessionCookie carries the opaque auth-go session token after a successful
// basic-auth handshake, so the SPA's same-origin fetch() calls authenticate
// without the browser replaying basic-auth credentials (which it does not do
// for fetch when the credentials were supplied via the document URL).
const sessionCookie = "rollops_ui"

// uiSessionTTL bounds how long a UI session stays valid before re-auth.
const uiSessionTTL = 12 * time.Hour

// basicAuth gates the browser dashboard. Credentials come from
// ROLLOPS_UI_USER / ROLLOPS_UI_PASSWORD; if the password is unset the UI is
// refused entirely rather than served anonymously. On a successful basic-auth
// hit it issues an auth-go session (server-side, with entropy + expiry
// invariants owned by the library) and sets its opaque token as an HttpOnly
// cookie; subsequent requests authenticate by validating that cookie, so the
// JSON API stays reachable from the SPA without re-sending credentials.
func uiAuth(next http.Handler, oidc api.Authenticator) http.Handler {
	if oidc == nil {
		return basicAuth(next)
	}
	fallback := basicAuth(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// On the OIDC path, carry the REAL identity (with IdP groups) into the
		// request so the console authorizes and audits the actual principal rather
		// than a static admin.
		if id, ok := oidc.Identify(bearerToken(r)); ok && id.Name != "" {
			next.ServeHTTP(w, r.WithContext(ui.WithIdentity(r.Context(), id)))
			return
		}
		fallback.ServeHTTP(w, r)
	})
}

func basicAuth(next http.Handler) http.Handler {
	// auth-go owns session issuance/validation; in-memory repo => sessions reset
	// on restart, which is the right behaviour for a single-node daemon.
	return basicAuthWith(next, memory.NewSessionRepo(), domain.SystemClock)
}

func basicAuthWith(next http.Handler, repo domain.SessionRepository, clock domain.Clock) http.Handler {
	user := envOr("ROLLOPS_UI_USER", "admin")
	pass := os.Getenv("ROLLOPS_UI_PASSWORD")
	sessions := domain.NewSessionService(repo, uiSessionTTL, clock)
	running := &operatorSession{sessions: sessions}
	uid, _ := domain.NewUserID(user)
	tid, _ := domain.NewTenantID("rollops")
	// The session/basic-auth path authenticates the configured UI operator; carry
	// that identity so the console authorizes and audits it (the default user
	// "admin" maps to human:admin in the bootstrap RBAC policy).
	uiIdentity := rollout.Identity{Kind: "human", Name: user}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pass == "" {
			http.Error(w, "ui disabled: set ROLLOPS_UI_PASSWORD", http.StatusForbidden)
			return
		}
		// Cookie path: the SPA's fetch() rides on the issued session token.
		if c, err := r.Cookie(sessionCookie); err == nil {
			if tok, terr := domain.TokenFromString(c.Value); terr == nil {
				if _, verr := sessions.Validate(r.Context(), tok); verr == nil {
					next.ServeHTTP(w, r.WithContext(ui.WithIdentity(r.Context(), uiIdentity)))
					return
				}
			}
		}
		u, p, ok := r.BasicAuth()
		if !ok || !subtleEqual(u, user) || !subtleEqual(p, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="rollops"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		tok, err := running.token(r.Context(), uid, tid)
		if err != nil {
			http.Error(w, "session issue failed", http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookie,
			Value:    tok.String(),
			Path:     "/ui",
			HttpOnly: true,
			// Always Secure: a routable bind is served over rollopsd's own
			// TLS, a loopback bind behind a TLS proxy or to localhost.
			// Chrome, Firefox and Safari 27 or later keep Secure cookies on
			// http://localhost too; older Safari does not, and its requests
			// then authenticate by basic auth each time (operatorSession
			// keeps that to one session). rollopsd cannot see a proxy's TLS,
			// and a proxy may rewrite Host, so the flag is not derived from
			// the request.
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		})
		next.ServeHTTP(w, r.WithContext(ui.WithIdentity(r.Context(), uiIdentity)))
	})
}

// operatorSession is the UI operator's running session. A basic-auth login
// gets it back while it is valid instead of a new one: a client that never
// returns the cookie (curl, a script, Safari before 27 on http://localhost)
// authenticates on every request, and a session per request would pile up in
// the in-memory repository, which removes an expired session only when its
// token is presented again. Every client here signs in with the one operator
// credential, so sharing its session grants nothing the password does not.
// At most one session lives at a time; an expired one is removed by Validate
// and replaced.
type operatorSession struct {
	mu       sync.Mutex
	sessions *domain.SessionService
	current  domain.Token
}

func (o *operatorSession) token(ctx context.Context, uid domain.UserID, tid domain.TenantID) (domain.Token, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.current.String() != "" {
		if _, err := o.sessions.Validate(ctx, o.current); err == nil {
			return o.current, nil
		}
	}
	sess, err := o.sessions.Issue(ctx, uid, tid)
	if err != nil {
		return domain.Token{}, err
	}
	o.current = sess.Token()
	return o.current, nil
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return ""
}

func subtleEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// buildPolicy assembles the RBAC policy from bootstrap defaults, an optional
// ROLLOPS_POLICY_FILE, and (when OIDC is enabled) the OIDC group→role binds.
// Used at startup and on every SIGHUP reload.
func buildPolicy(oidcOn bool) (*security.Policy, error) {
	policy := security.DefaultRBACPolicy()
	if pf := os.Getenv("ROLLOPS_POLICY_FILE"); pf != "" {
		if err := security.LoadPolicyFile(policy, pf); err != nil {
			return nil, err
		}
	}
	if oidcOn {
		if group := envOr("ROLLOPS_OIDC_ADMIN_GROUP", "rollops-admins"); group != "" {
			policy.Bind("group:"+group, security.RoleAdmin)
		}
		if group := os.Getenv("ROLLOPS_OIDC_AGENT_GROUP"); group != "" {
			policy.Bind("group:"+group, security.RoleAgent)
		}
	}
	return policy, nil
}

func buildOIDCAuth() api.Authenticator {
	issuer := os.Getenv("ROLLOPS_OIDC_ISSUER")
	audience := os.Getenv("ROLLOPS_OIDC_AUDIENCE")
	if issuer == "" || audience == "" {
		return nil
	}
	cfg := api.OIDCConfig{Issuer: issuer, Audience: audience}
	// Asymmetric (real IdP) verification: an explicit JWKS URL, or discover it
	// from the issuer's OIDC well-known document. Falls back to a shared HS256
	// secret when no JWKS is configured.
	jwksURL := os.Getenv("ROLLOPS_OIDC_JWKS_URL")
	if jwksURL == "" && os.Getenv("ROLLOPS_OIDC_DISCOVER") != "" {
		if u, err := api.DiscoverJWKSURL(nil, issuer); err == nil {
			jwksURL = u
		} else {
			fmt.Fprintf(os.Stderr, "rollopsd: OIDC discovery failed: %v\n", err)
		}
	}
	switch {
	case jwksURL != "":
		cfg.Keys = api.NewJWKS(jwksURL)
	case os.Getenv("ROLLOPS_OIDC_HS256_SECRET") != "":
		cfg.HMACSecret = os.Getenv("ROLLOPS_OIDC_HS256_SECRET")
	default:
		fmt.Fprintf(os.Stderr, "rollopsd: OIDC issuer/audience set but no JWKS URL or HS256 secret — OIDC disabled\n")
		return nil
	}
	return api.OIDCAuth{Config: cfg}
}

// loadMCPTokens builds the MCP bearer-token→identity map.
//
// Preferred source is ROLLOPS_MCP_TOKENS_FILE, a path to a JSON object mapping
// each token to an agent name:
//
//	{"<token-a>": "nomi", "<token-b>": "deploy-bot"}
//
// A file is preferred over ROLLOPS_MCP_TOKENS (same JSON, inline) for two
// reasons. Token material in the daemon environment is inherited by every
// subprocess and is visible in /proc/<pid>/environ, `docker inspect` and crash
// dumps; and a mounted Secret can be rotated in place and re-read on SIGHUP,
// whereas an env var needs a restart. When the file path is set it is the only
// source — the env var is ignored, and a warning is logged if both are present,
// so there is never ambiguity about which one is live.
//
// Each entry authenticates as rollout.Identity{Kind:"agent", Name:<value>}, so
// RBAC authorizes each MCP caller as itself. It reuses api.TokenAuth — the same
// Authenticator model as the HTTP and gRPC surfaces — so there is one token
// format across the daemon.
//
// Any failure yields an empty map, which is fail-closed: every MCP call is
// rejected until the operator configures readable tokens. Entries with an empty
// token or empty name are skipped.
func loadMCPTokens() (api.TokenAuth, error) {
	if path := os.Getenv("ROLLOPS_MCP_TOKENS_FILE"); path != "" {
		if os.Getenv("ROLLOPS_MCP_TOKENS") != "" {
			fmt.Fprintln(os.Stderr, "rollopsd: both ROLLOPS_MCP_TOKENS_FILE and ROLLOPS_MCP_TOKENS are set; using the file, ignoring the env var")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read ROLLOPS_MCP_TOKENS_FILE %q: %w", path, err)
		}
		return parseMCPTokens(raw, "ROLLOPS_MCP_TOKENS_FILE "+path)
	}
	return parseMCPTokens([]byte(os.Getenv("ROLLOPS_MCP_TOKENS")), "ROLLOPS_MCP_TOKENS")
}

// parseMCPTokens decodes a token→agent-name JSON object. source names the input
// in log lines so a malformed file and a malformed env var are distinguishable.
func parseMCPTokens(raw []byte, source string) (api.TokenAuth, error) {
	auth := api.TokenAuth{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return auth, nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", source, err)
	}
	for tok, name := range m {
		if tok == "" || name == "" {
			continue
		}
		auth[tok] = rollout.Identity{Kind: "agent", Name: name}
	}
	return auth, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// attachGitHubWebhook registers POST /v1/hooks/github. HMAC is the auth;
// the route is 404 when secret is unset so it is never an open tick.
func attachGitHubWebhook(mux *http.ServeMux, secret string, tick git.TickFunc) {
	mux.Handle("/v1/hooks/github", git.WebhookHandler(secret, tick))
}

// reconcileInterval is the watch poll interval: ROLLOPS_RECONCILE_INTERVAL,
// 60s when unset or invalid.
func reconcileInterval(getenv func(string) string) time.Duration {
	if d, err := time.ParseDuration(getenv("ROLLOPS_RECONCILE_INTERVAL")); err == nil && d > 0 {
		return d
	}
	return 60 * time.Second
}

// observationWindow is how long a settled target may go without a watch
// check before the drift report calls it unobserved: the engine's default,
// or three polls when polls are further apart, so targets do not read
// unobserved between two polls (#353).
func observationWindow(interval time.Duration) time.Duration {
	return max(engine.UnobservedAfter, 3*interval)
}
