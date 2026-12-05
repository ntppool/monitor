package metrics

import (
	"context"
	"maps"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestLocalCheckPauseGauge(t *testing.T) {
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previousProvider := otel.GetMeterProvider()
	t.Cleanup(func() {
		otel.SetMeterProvider(previousProvider)
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	otel.SetMeterProvider(provider)
	if err := initializeInstruments(); err != nil {
		t.Fatal(err)
	}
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
