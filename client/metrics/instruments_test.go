package metrics

import (
	"context"
	"maps"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// newTestReader points the instruments at a reader for the test and
// restores them afterwards.
func newTestReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previousProvider := otel.GetMeterProvider()
	serversChecked, ntpQueriesSent, rpcRequests, pollInterval := ServersChecked, NTPQueriesSent, RPCRequests, GetServersPollInterval
	t.Cleanup(func() {
		ServersChecked, NTPQueriesSent, RPCRequests, GetServersPollInterval = serversChecked, ntpQueriesSent, rpcRequests, pollInterval
		otel.SetMeterProvider(previousProvider)
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	otel.SetMeterProvider(provider)
	if err := initializeInstruments(); err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestLocalCheckPauseGauge(t *testing.T) {
	ctx := t.Context()
	reader := newTestReader(t)
	t.Cleanup(func() {
		ClearLocalCheckPaused("v4")
		ClearLocalCheckPaused("v6")
	})
	for _, step := range []struct {
		name string
		set  func()
		want map[string]int64
	}{
		{name: "before first check"},
		{
			name: "ipv4 pause",
			set: func() {
				SetLocalCheckPaused("v4", true)
				SetLocalCheckPaused("v6", false)
			},
			want: map[string]int64{"v4": 1, "v6": 0},
		},
		{name: "ipv4 recovery", set: func() { SetLocalCheckPaused("v4", false) }, want: map[string]int64{"v4": 0, "v6": 0}},
		{name: "ipv4 inactive", set: func() { ClearLocalCheckPaused("v4") }, want: map[string]int64{"v6": 0}},
	} {
		t.Run(step.name, func(t *testing.T) {
			if step.set != nil {
				step.set()
			}
			var data metricdata.ResourceMetrics
			if err := reader.Collect(ctx, &data); err != nil {
				t.Fatal(err)
			}
			got := make(map[string]int64)
			for _, scope := range data.ScopeMetrics {
				for _, instrument := range scope.Metrics {
					if instrument.Name != "monitor.local_check_paused" {
						continue
					}
					gauge, ok := instrument.Data.(metricdata.Gauge[int64])
					if !ok {
						t.Fatalf("expected int64 gauge, got %T", instrument.Data)
					}
					for _, point := range gauge.DataPoints {
						family, _ := point.Attributes.Value("ip_version")
						got[family.AsString()] = point.Value
					}
				}
			}
			if !maps.Equal(got, step.want) {
				t.Errorf("pause gauge = %v, want %v", got, step.want)
			}
		})
	}
}

func TestGetServersPollIntervalLabels(t *testing.T) {
	ctx := t.Context()
	reader := newTestReader(t)

	RecordGetServersPollInterval(ctx, IPVersion(true), 3, "empty")
	RecordGetServersPollInterval(ctx, IPVersion(true), 4, "empty")
	RecordGetServersPollInterval(ctx, IPVersion(false), 5, "work")

	var data metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &data); err != nil {
		t.Fatal(err)
	}
	type key struct{ ipVersion, previous string }
	got := make(map[key]float64)
	for _, scope := range data.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name != "monitor.get_servers_poll_interval" {
				continue
			}
			histogram, ok := instrument.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("expected float64 histogram, got %T", instrument.Data)
			}
			for _, point := range histogram.DataPoints {
				ipVersion, _ := point.Attributes.Value("ip_version")
				previous, _ := point.Attributes.Value("previous_outcome")
				got[key{ipVersion.AsString(), previous.AsString()}] = point.Sum
			}
		}
	}
	want := map[key]float64{{"v4", "empty"}: 7, {"v6", "work"}: 5}
	if !maps.Equal(got, want) {
		t.Errorf("poll interval sums = %v, want %v", got, want)
	}
}
