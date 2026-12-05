package server

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	"go.ntppool.org/monitor/server/metrics"
)

func TestPollSettingsValidation(t *testing.T) {
	tests := []struct {
		name    string
		idle    time.Duration
		partial time.Duration
		ok      bool
	}{
		{"idle 1ms", time.Millisecond, 0, true},
		{"idle 120s", 120 * time.Second, 0, true},
		{"idle zero", 0, 0, false},
		{"idle negative", -time.Second, 0, false},
		{"idle fractional ms", 1500 * time.Microsecond, 0, false},
		{"idle 121s", 121 * time.Second, 0, false},
		{"partial zero", 3 * time.Second, 0, true},
		{"partial 120s", 3 * time.Second, 120 * time.Second, true},
		{"partial negative", 3 * time.Second, -time.Millisecond, false},
		{"partial fractional ms", 3 * time.Second, 10*time.Second + time.Microsecond, false},
		{"partial 121s", 3 * time.Second, 121 * time.Second, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePollSettings(tt.idle, tt.partial)
			if (err == nil) != tt.ok {
				t.Errorf("ValidatePollSettings(%v, %v) = %v, want ok=%v", tt.idle, tt.partial, err, tt.ok)
			}
		})
	}
}

func TestConfigPollDefaults(t *testing.T) {
	tests := []struct {
		name     string
		cfg      Config
		wantIdle time.Duration
		ok       bool
	}{
		{"zero value gets idle default", Config{}, DefaultIdleInitialDelay, true},
		{"explicit idle kept", Config{IdleInitialDelay: 5 * time.Second}, 5 * time.Second, true},
		{"oversized idle rejected", Config{IdleInitialDelay: 121 * time.Second}, 0, false},
		{"negative partial rejected", Config{PartialBatchPollInterval: -time.Second}, 0, false},
		{"fractional partial rejected", Config{PartialBatchPollInterval: time.Microsecond}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			err := cfg.applyPollDefaults()
			if (err == nil) != tt.ok {
				t.Fatalf("applyPollDefaults() = %v, want ok=%v", err, tt.ok)
			}
			if tt.ok && cfg.IdleInitialDelay != tt.wantIdle {
				t.Errorf("IdleInitialDelay = %v, want %v", cfg.IdleInitialDelay, tt.wantIdle)
			}
		})
	}
}

func TestGetServersPollHints(t *testing.T) {
	const limit = 6

	servers := func(n int) []*apiv2.Server {
		s := make([]*apiv2.Server, n)
		for i := range s {
			s[i] = &apiv2.Server{}
		}
		return s
	}

	tests := []struct {
		name        string
		partial     time.Duration
		count       int
		wantIdle    uint32
		wantMinPoll uint32
		outcome     string
	}{
		{"empty", 10 * time.Second, 0, 4500, 0, "empty"},
		{"partial", 10 * time.Second, 5, 0, 10000, "partial"},
		{"full", 10 * time.Second, 6, 0, 0, "full"},
		{"partial with zero interval", 0, 5, 0, 0, "partial"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := metrics.New(prometheus.NewRegistry())
			srv := &Server{
				cfg: &Config{IdleInitialDelay: 4500 * time.Millisecond, PartialBatchPollInterval: tt.partial},
				m:   m,
			}
			resp := &apiv2.GetServersResponse{Servers: servers(tt.count)}
			srv.setPollHints(resp, limit, "v6")

			if got := resp.GetIdleInitialDelayMs(); got != tt.wantIdle {
				t.Errorf("idle_initial_delay_ms = %d, want %d", got, tt.wantIdle)
			}
			if got := resp.GetMinPollIntervalMs(); got != tt.wantMinPoll {
				t.Errorf("min_poll_interval_ms = %d, want %d", got, tt.wantMinPoll)
			}
			for _, outcome := range []string{"empty", "partial", "full"} {
				want := 0.0
				if outcome == tt.outcome {
					want = 1
				}
				got := readMetric(t, m.GetServersBatches.WithLabelValues("v6", outcome)).GetCounter().GetValue()
				if got != want {
					t.Errorf("get_servers_batches_total{outcome=%q} = %v, want %v", outcome, got, want)
				}
			}
		})
	}
}
