package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
)

func TestNextConfigFetch(t *testing.T) {
	errFetch := errors.New("fetch failed")
	errorInterval := DefaultFetchInterval / 3
	tests := []struct {
		name         string
		firstRun     bool
		failures     int
		err          error
		baseChecks   int
		wantWait     time.Duration
		wantFailures int
	}{
		{name: "first config", firstRun: true, baseChecks: 2, wantWait: DefaultFetchInterval},
		{name: "first fetch fails", firstRun: true, err: errFetch, wantWait: DefaultErrorRetryBase, wantFailures: 1},
		{name: "third fetch fails", firstRun: true, failures: 2, err: errFetch, wantWait: 3 * DefaultErrorRetryBase, wantFailures: 3},
		{name: "first run retry is capped", firstRun: true, failures: 1000, err: errFetch, wantWait: errorInterval, wantFailures: 1001},
		// LocalOK and the poll loop wait for base checks; an hour without
		// them is an hour without monitoring
		{name: "first config without base checks", firstRun: true, wantWait: DefaultErrorRetryBase, wantFailures: 1},
		{name: "second config without base checks", firstRun: true, failures: 1, wantWait: 2 * DefaultErrorRetryBase, wantFailures: 2},
		{name: "later fetch fails", failures: 1, err: errFetch, wantWait: errorInterval, wantFailures: 2},
		// the previous base checks are kept
		{name: "later config without base checks", wantWait: DefaultFetchInterval},
		{name: "later config", baseChecks: 2, wantWait: DefaultFetchInterval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wait, failures := nextConfigFetch(tt.firstRun, tt.failures, tt.err, tt.baseChecks)
			if wait != tt.wantWait {
				t.Errorf("wait = %v, want %v", wait, tt.wantWait)
			}
			if failures != tt.wantFailures {
				t.Errorf("failures = %d, want %d", failures, tt.wantFailures)
			}
		})
	}
}

func TestLimitOnceBatch(t *testing.T) {
	tests := []struct {
		n, want int
	}{
		{0, 0},
		{5, 5},
		{10, 10},
		{11, 10},
		{15, 10},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.n), func(t *testing.T) {
			servers := make([]*apiv2.Server, tt.n)
			if got := len(limitOnceBatch(servers)); got != tt.want {
				t.Errorf("%d servers limited to %d, want %d", tt.n, got, tt.want)
			}
		})
	}
}

type fakeConnector struct {
	err error
}

func (f fakeConnector) AwaitConnection(ctx context.Context) error {
	if f.err != nil {
		return f.err
	}
	<-ctx.Done()
	return ctx.Err()
}

// A stop before MQTT connects is a normal stop, not an error.
func TestAwaitMQTTConnection(t *testing.T) {
	errBroker := errors.New("broker refused")
	tests := []struct {
		name    string
		err     error
		stopped bool
		wantErr error
	}{
		{name: "stopped before connecting", stopped: true},
		{name: "connect fails", err: errBroker, wantErr: errBroker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			if tt.stopped {
				cancel()
			} else {
				defer cancel()
			}
			err := awaitMQTTConnection(ctx, fakeConnector{err: tt.err})
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestServerOTLPLevel(t *testing.T) {
	tests := []struct {
		name      string
		level     string
		debug     bool
		want      slog.Level
		wantApply bool
		wantErr   bool
	}{
		{name: "info", level: "info", want: slog.LevelInfo, wantApply: true},
		{name: "warn", level: "warn", want: slog.LevelWarn, wantApply: true},
		// --debug keeps OTLP at debug
		{name: "info with --debug", level: "info", debug: true, want: slog.LevelInfo},
		{name: "invalid", level: "loud", wantErr: true},
		{name: "invalid with --debug", level: "loud", debug: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, apply, err := serverOTLPLevel(tt.level, tt.debug)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got != tt.want || apply != tt.wantApply {
				t.Errorf("serverOTLPLevel(%q, %v) = %v, %v; want %v, %v", tt.level, tt.debug, got, apply, tt.want, tt.wantApply)
			}
		})
	}
}
