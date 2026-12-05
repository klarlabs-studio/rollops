package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"go.klarlabs.de/rollops/pkg/plugin"
)

// reviewedFixture delegates the atomic transaction to the test's flag server,
// whose state is shared by independent plugin subprocesses.
type reviewedFixture struct{ server string }

func (f reviewedFixture) InspectFlag(ctx context.Context, ref plugin.FlagRef) (plugin.FlagSnapshot, error) {
	var state plugin.FlagSnapshot
	err := f.call(ctx, "/inspect", ref, &state)
	return state, err
}

func (f reviewedFixture) ApplyReviewedFlag(ctx context.Context, update plugin.FlagUpdate) (plugin.FlagUpdateResult, error) {
	var result plugin.FlagUpdateResult
	err := f.call(ctx, "/update", update, &result)
	return result, err
}

func (f reviewedFixture) call(ctx context.Context, route string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.server+route, bytes.NewReader(body))
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("flag fixture returned HTTP %d", response.StatusCode)
	}
	return json.NewDecoder(response.Body).Decode(output)
}
