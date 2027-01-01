// Command rollops is the Rollops CLI. In one-shot mode it links the engine
// in-process (no daemon required - good for local use, CI, and recovery); a
// ROLLOPS_DAEMON selects gRPC-client mode against a running daemon. The command
// surface is identical across both modes (internal/cli).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	catalogapi "go.klarlabs.de/rollops/internal/api/catalog"
	pb "go.klarlabs.de/rollops/internal/api/catalog/rollopscatalogv1"
	"go.klarlabs.de/rollops/internal/boot"
	"go.klarlabs.de/rollops/internal/cli"
	"go.klarlabs.de/rollops/internal/engine"
	"go.klarlabs.de/rollops/internal/governance"
	"go.klarlabs.de/rollops/internal/grpcapi"
	"go.klarlabs.de/rollops/internal/notify"
	"go.klarlabs.de/rollops/internal/rollout"
	"go.klarlabs.de/rollops/internal/security"
	"go.klarlabs.de/rollops/internal/store/sqlite"
	"go.klarlabs.de/rollops/internal/target"
	"go.klarlabs.de/rollops/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		os.Exit(cli.ReportError(os.Stdout, os.Stderr, err))
	}
}

func run(ctx context.Context, args []string) error {
	dbPath := os.Getenv("ROLLOPS_DB")
	if dbPath == "" {
		dbPath = "rollops.db"
	}
	daemonAddr := os.Getenv("ROLLOPS_DAEMON")
	token := os.Getenv("ROLLOPS_TOKEN")
	interactive := os.Getenv("TERM") != "dumb" && isTerminal(os.Stdout)
	app := &cli.App{
		Out:         os.Stdout,
		ErrOut:      os.Stderr,
		Interactive: interactive,
		CheckUpdate: func(ctx context.Context) version.Update {
			return version.CheckForUpdate(ctx, interactive && isTerminal(os.Stdin) && isTerminal(os.Stderr))
		},
		Doctor: cli.Doctor{
			DBPath:     dbPath,
			DaemonAddr: daemonAddr,
			Token:      token,
			Probe:      probeDaemon,
		},
	}
	app.Doctor.Notifier, app.Doctor.NotifyChannels = notify.FromEnv(os.Getenv)
	app.Doctor.Governor = governance.FromEnv(os.Getenv)
	app.Doctor.GovernorURL = os.Getenv("ROLLOPS_GOVERNANCE_URL")

	// Offline commands need no engine or daemon.
	if len(args) == 0 || !cli.IsTypedCommand(args[0]) {
		return app.Run(ctx, args)
	}

	// Daemon mode: if ROLLOPS_DAEMON points at a running daemon, drive it over
	// gRPC. Otherwise run the engine in-process (one-shot). Identical surface.
	if daemonAddr != "" {
		client, err := grpcapi.Dial(daemonAddr, token)
		if err != nil {
			return cli.StartupError(args, err, "could not configure the daemon connection")
		}
		defer func() { _ = client.Close() }()
		app.Typed = cli.Remote(client.Catalog())
		err = app.Run(ctx, args)
		// The daemon runs the rollouts; the CLI only asks. A daemon on another
		// version is running different rollout logic from the one this binary
		// describes, which is how a fixed client sat in front of an unfixed
		// daemon for six releases. Reported after the command so it never
		// replaces the command's own output.
		if got, ok := client.DaemonVersion(); ok && got != version.Version {
			fmt.Fprintf(os.Stderr, "rollops: this client is %s but the daemon at %s is %s — "+
				"the daemon runs the rollouts, so update it "+
				"(deploy/kubernetes/rollopsd-deployment.yaml pins the image)\n",
				version.Version, daemonAddr, got)
		}
		return err
	}

	backup, err := sqlite.MigrationBackupFromEnv(os.Getenv)
	if err != nil {
		return cli.StartupError(args, err, err.Error())
	}
	db, err := sqlite.OpenForV1(ctx, dbPath, sqlite.WithMigrationBackup(backup))
	if errors.Is(err, sqlite.ErrOriginalWorkPending) {
		return cli.StartupError(args, err, err.Error())
	}
	if err != nil {
		return cli.StartupError(args, err, "could not open the local database")
	}
	defer func() { _ = db.Close() }()

	opts, err := boot.Config{Getenv: os.Getenv, Store: db, Log: os.Stderr}.Options(ctx)
	if err != nil {
		return cli.StartupError(args, err, "could not configure the local rollout engine")
	}
	eng := engine.New(db, target.Builtin(), opts...)
	actor := localUser()
	policy := security.LocalRBACPolicy()
	if path := os.Getenv("ROLLOPS_POLICY_FILE"); path != "" {
		if err := security.LoadPolicyFile(policy, path); err != nil {
			return cli.StartupError(args, err, "could not load the local RBAC policy")
		}
	} else {
		policy.Bind(actor.Kind+":"+actor.Name, security.RoleAdmin)
	}
	service := catalogapi.New(ctx, eng, db, policy)
	defer service.Wait()
	app.Typed = cli.InProcess(service, actor)
	return app.Run(ctx, args)
}

func isTerminal(file *os.File) bool {
	return isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd())
}

func probeDaemon(ctx context.Context, addr, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, err := grpcapi.Dial(addr, token)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()
	// This ID is outside the UUID range generated for deployment plans.
	_, err = client.Catalog().GetPlan(ctx, &pb.GetPlanRequest{Id: "pln_00000000-0000-0000-0000-000000000000"})
	daemon, _ := client.DaemonVersion()
	switch status.Code(err) {
	case codes.NotFound:
		return daemon, nil
	case codes.Unauthenticated:
		return daemon, fmt.Errorf("unauthorized token")
	default:
		return daemon, err
	}
}

// localUser is the invoking identity; the one-shot CLI inherits the local user
// and cannot bypass the gate or RBAC.
func localUser() rollout.Identity {
	name := "unknown"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return rollout.Identity{Kind: "human", Name: name}
}
