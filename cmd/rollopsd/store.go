package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.klarlabs.de/rollops/internal/store/sqlite"
)

func openStartupStore(ctx context.Context, path string, stageRecovery bool) (*sqlite.Store, error) {
	backup, err := sqlite.MigrationBackupFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	db, err := sqlite.OpenForV1(ctx, path, sqlite.WithMigrationBackup(backup))
	if !stageRecovery || !errors.Is(err, sqlite.ErrCorruptStore) {
		return db, err
	}

	recoveryCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	candidate, recoveryErr := sqlite.StageRecovery(recoveryCtx, path)
	if errors.Is(recoveryErr, os.ErrExist) {
		return nil, fmt.Errorf("%w; review the existing SQLite recovery candidate before restarting: %v", err, recoveryErr)
	}
	if recoveryErr != nil {
		return nil, fmt.Errorf("%w; could not stage SQLite recovery candidate: %v", err, recoveryErr)
	}
	return nil, fmt.Errorf("%w; SQLite recovery candidate staged at %q for operator review", err, candidate)
}

func backupStore(ctx context.Context, source, destination string) error {
	if err := sqlite.Backup(ctx, source, destination); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(os.Stdout, "SQLite backup written to %q\n", destination)
	return nil
}
