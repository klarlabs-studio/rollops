package kubernetes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

func (t *Target) renderReleaseChart(ctx context.Context, chart []byte) ([]byte, error) {
	if len(chart) == 0 {
		return nil, errors.New("empty Helm chart artifact")
	}
	dir, err := os.MkdirTemp("", "rollops-chart-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	filename := filepath.Join(dir, "chart.tgz")
	if err := os.WriteFile(filename, chart, 0600); err != nil {
		return nil, err
	}
	renderCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rendered, err := renderHelm(renderCtx, map[string]any{
		"chart": filename, "releaseName": t.releaseScope.chartRelease, "namespace": t.releaseScope.namespace,
	}, t.run)
	if renderCtx.Err() != nil {
		return nil, renderCtx.Err()
	}
	return rendered, err
}
