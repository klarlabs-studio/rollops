package metricplugin

import "testing"

func TestDecodeMetricValue(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		body string
		want float64
		ok   bool
	}{
		{body: `{"value":0}`, ok: true},
		{body: `{"value":-1.25}`, want: -1.25, ok: true},
		{body: `{}`},
		{body: `{"value":null}`},
		{body: `{"value":"unexpected"}`},
		{body: `{"value":1e999}`},
	} {
		t.Run(tt.body, func(t *testing.T) {
			got, err := decodeMetricValue([]byte(tt.body))
			if got != tt.want || (err == nil) != tt.ok {
				t.Fatalf("metric value = %v, error = %v", got, err)
			}
		})
	}
}
