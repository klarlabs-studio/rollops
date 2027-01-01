package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.klarlabs.de/rollops/internal/version"
)

func (a *App) releaseUpdate(ctx context.Context) version.Update {
	if !a.Interactive || a.CheckUpdate == nil {
		return version.Update{Status: version.NotChecked}
	}
	return a.CheckUpdate(ctx)
}

func (a *App) printUpdate(ctx context.Context) {
	if a.ErrOut == nil {
		return
	}
	if update := a.releaseUpdate(ctx); update.Status == version.UpdateAvailable {
		_, _ = fmt.Fprintf(a.ErrOut, "%s is out, you have %s\n", update.LatestVersion, update.CurrentVersion)
	}
}

func (a *App) version(ctx context.Context, args []string) error {
	if !requestsJSON(args) {
		_, _ = fmt.Fprintln(a.Out, version.String())
		a.printUpdate(ctx)
		return nil
	}
	options, err := parseCommandArgs(args)
	if err == nil {
		err = options.check(0, "version --output json")
	}
	if err != nil {
		problem := publicError(err)
		problem.machine = true
		return problem
	}
	return json.NewEncoder(a.Out).Encode(struct {
		Version     string         `json:"version"`
		Commit      string         `json:"commit"`
		Date        string         `json:"date"`
		UpdateCheck version.Update `json:"update_check"`
	}{version.Version, version.Commit, version.Date, a.releaseUpdate(ctx)})
}

func (a *App) doctorJSON(ctx context.Context, args []string) error {
	options, err := parseCommandArgs(args)
	if err == nil {
		err = options.check(min(1, len(options.position)), "doctor [config.yaml] --output json")
	}
	if err != nil {
		problem := publicError(err)
		problem.machine = true
		return problem
	}
	var diagnostics bytes.Buffer
	doctor := *a
	doctor.Out = &diagnostics
	checkErr := doctor.doctor(ctx, options.position)
	err = json.NewEncoder(a.Out).Encode(struct {
		OK          bool           `json:"ok"`
		Diagnostics []string       `json:"diagnostics"`
		UpdateCheck version.Update `json:"update_check"`
	}{checkErr == nil, strings.Split(strings.TrimSuffix(diagnostics.String(), "\n"), "\n"), a.releaseUpdate(ctx)})
	if err != nil {
		return err
	}
	return checkErr
}
