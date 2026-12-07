package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"go.ntppool.org/common/config/depenv"
	"go.ntppool.org/common/logger"

	"go.ntppool.org/monitor/client/config"
	"go.ntppool.org/monitor/client/config/checkconfig"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	apiv2connect "go.ntppool.org/monitor/gen/monitor/v2/monitorv2connect"
	"go.ntppool.org/monitor/mqttcm"
	"go.ntppool.org/monitor/ntpdb"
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

// countingConfigHandler answers every GetConfig with err and counts the
// calls.
type countingConfigHandler struct {
	apiv2connect.UnimplementedMonitorServiceHandler
	err   error
	calls atomic.Int32
}

func (h *countingConfigHandler) GetConfig(context.Context, *apiv2.GetConfigRequest) (*apiv2.GetConfigResponse, error) {
	h.calls.Add(1)
	return nil, h.err
}

// After a GetConfig reports the monitor deleted, the config loop doesn't
// ask again before the session cancels it: recording the deletion is a
// config change, and it must not start another GetConfig. A deleted
// address takes the same path, through the reload's change.
func TestConfigLoopStopsAfterDeletion(t *testing.T) {
	stateDir := t.TempDir()
	envDir := filepath.Join(stateDir, depenv.DeployDevel.String())
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// no API key, so loads make no HTTP calls
	state := fmt.Sprintf(`{"API":{"APIKey":""},"Data":{"TLSName":%q,"IPv6":{"Status":"active","IP":"2001:db8::10"}}}`, testTLSName)
	if err := os.WriteFile(filepath.Join(envDir, "state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	log, buf := testLogger()
	ctx = logger.NewContext(ctx, log)

	appConfig, err := config.NewAppConfig(ctx, depenv.DeployDevel, stateDir, false)
	if err != nil {
		t.Fatalf("NewAppConfig: %v", err)
	}

	handler := &countingConfigHandler{err: deletedErr(t, testTLSName, false)}
	srv := connect.NewServer()
	apiv2connect.RegisterMonitorServiceHandler(srv, handler)
	client := apiv2connect.NewMonitorServiceClient(connect.NewClient(connectinprocess.New(srv)))

	ip := netip.MustParseAddr("2001:db8::10")
	ipc := config.IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &ip}
	cmd := &monitorCmd{}
	done := make(chan error, 1)
	go func() {
		done <- cmd.runMonitor(ctx, ipc, false, client, checkconfig.NewConfigger(nil), appConfig, mqttcm.NewTakeoverState(), false)
	}()

	for handler.calls.Load() == 0 || !appConfig.MonitorDeleted() {
		if ctx.Err() != nil {
			t.Fatalf("no GetConfig and deletion before the timeout\n%s", buf)
		}
		time.Sleep(time.Millisecond)
	}
	// a second GetConfig would follow at once
	time.Sleep(200 * time.Millisecond)
	if n := handler.calls.Load(); n != 1 {
		t.Errorf("GetConfig called %d times, want 1\n%s", n, buf)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runMonitor did not return")
	}
}
