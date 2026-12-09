package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.ntppool.org/common/config/depenv"
	"go.ntppool.org/common/logger"
	"go.ntppool.org/monitor/ntpdb"
)

const deletedTestTLSName = "t.devel.mon.ntppool.dev"

func deletedTestConfig(v4, v6 string) MonitorStatusConfig {
	return MonitorStatusConfig{
		Name:    "t",
		TLSName: deletedTestTLSName,
		IPv4:    MonitorStatus{Status: v4, IP: "192.0.2.10"},
		IPv6:    MonitorStatus{Status: v6, IP: "2001:db8::10"},
	}
}

func newSecondConfig(t *testing.T, env *testEnv) AppConfig {
	t.Helper()
	cfg, err := NewAppConfig(env.ctx, depenv.DeployDevel, env.tmpDir, false)
	if err != nil {
		t.Fatalf("NewAppConfig: %v", err)
	}
	return cfg
}

// deletedMarker returns the marker that applies under cfg's current API key.
func deletedMarker(cfg AppConfig) (MonitorDeletedMarker, bool) {
	ac := cfg.(*appConfig)
	ac.lock.RLock()
	defer ac.lock.RUnlock()
	return ac.monitorDeletedLocked()
}

// editStateFile changes state.json on disk, as another process would.
func editStateFile(t *testing.T, env *testEnv, edit func(state map[string]any)) {
	t.Helper()
	state := readStateFile(t, env.tmpDir)
	edit(state)
	b, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	generateFileChange(t, filepath.Join(env.tmpDir, depenv.DeployDevel.String(), "state.json"), b)
}

func TestHTTPConfigDeletedFamily(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	env.api.SetConfigResponse(deletedTestConfig("active", "deleted"))
	if err := env.cfg.SetAPIKey("key-a"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	if err := env.cfg.Reload(env.ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	if env.cfg.IPv4().IsDeleted() {
		t.Errorf("IPv4().IsDeleted() = true, want false")
	}
	ip := env.cfg.IPv6().IP
	if ip == nil || ip.String() != "2001:db8::10" {
		t.Errorf("IPv6().IP = %v, want 2001:db8::10", ip)
	}
	if !env.cfg.IPv6().IsDeleted() {
		t.Errorf("IPv6().IsDeleted() = false, want true")
	}
	if env.cfg.IPv6().IsLive() {
		t.Errorf("IPv6().IsLive() = true for a deleted address")
	}
	if env.cfg.MonitorDeleted() {
		t.Errorf("MonitorDeleted() = true with one family active")
	}
}

func TestHTTPConfigBothDeleted(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	env.api.SetConfigResponse(deletedTestConfig("deleted", "deleted"))
	if err := env.cfg.SetAPIKey("key-a"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	if err := env.cfg.Reload(env.ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	m, ok := deletedMarker(env.cfg)
	if !ok {
		t.Fatalf("MonitorDeleted() = false, want true")
	}
	if m.TLSName != deletedTestTLSName {
		t.Errorf("marker TLSName = %q, want %q", m.TLSName, deletedTestTLSName)
	}
	if m.At.IsZero() {
		t.Errorf("marker At is zero")
	}

	calls := env.api.configCalls.Load()
	for range 2 {
		if err := env.cfg.Reload(env.ctx); err != nil {
			t.Fatalf("Reload: %v", err)
		}
	}
	if got := env.api.configCalls.Load(); got != calls {
		t.Errorf("config calls grew from %d to %d while the monitor is deleted", calls, got)
	}
}

func TestMonitorDeletedMarkerPersists(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	if err := env.cfg.SetAPIKey("key-a"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	if err := env.cfg.MarkMonitorDeleted(env.ctx, deletedTestTLSName); err != nil {
		t.Fatalf("MarkMonitorDeleted: %v", err)
	}

	calls := env.api.configCalls.Load()
	second := newSecondConfig(t, env)

	m, ok := deletedMarker(second)
	if !ok {
		t.Fatalf("MonitorDeleted() = false after reload from state.json")
	}
	if m.TLSName != deletedTestTLSName {
		t.Errorf("marker TLSName = %q, want %q", m.TLSName, deletedTestTLSName)
	}
	if got := env.api.configCalls.Load(); got != calls {
		t.Errorf("NewAppConfig called the api (%d -> %d calls) with the monitor deleted", calls, got)
	}
}

func TestMarkMonitorDeletedNotifies(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	if err := env.cfg.SetAPIKey("key-a"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	waiter := env.cfg.WaitForConfigChange(env.ctx)
	defer waiter.Cancel()

	if err := env.cfg.MarkMonitorDeleted(env.ctx, deletedTestTLSName); err != nil {
		t.Fatalf("MarkMonitorDeleted: %v", err)
	}
	if !waitForEvent(t, waiter, time.Second) {
		t.Fatalf("no config change notification")
	}

	first, _ := deletedMarker(env.cfg)
	if err := env.cfg.MarkMonitorDeleted(env.ctx, "other.devel.mon.ntppool.dev"); err != nil {
		t.Fatalf("second MarkMonitorDeleted: %v", err)
	}
	again, _ := deletedMarker(env.cfg)
	if !again.At.Equal(first.At) || again.TLSName != first.TLSName {
		t.Errorf("second MarkMonitorDeleted replaced the marker: %+v -> %+v", first, again)
	}
}

func TestMonitorDeletedMarkerClearsOnNewAPIKey(t *testing.T) {
	tests := []struct {
		name string
		// change makes the new key or the hand edit behind the first config's back
		change func(t *testing.T, env *testEnv)
	}{
		{
			name: "setup in another process",
			change: func(t *testing.T, env *testEnv) {
				second := newSecondConfig(t, env)
				if err := second.SetAPIKey("key-b"); err != nil {
					t.Fatalf("SetAPIKey: %v", err)
				}
			},
		},
		{
			name: "state.json edited so the marker no longer matches",
			change: func(t *testing.T, env *testEnv) {
				editStateFile(t, env, func(state map[string]any) {
					data := state["Data"].(map[string]any)
					marker, ok := data["MonitorDeleted"].(map[string]any)
					if !ok {
						t.Fatalf("no MonitorDeleted marker in state.json: %v", state)
					}
					marker["APIKeySum"] = "0000"
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, cleanup := setupTestConfig(t)
			defer cleanup()

			if err := env.cfg.SetAPIKey("key-a"); err != nil {
				t.Fatalf("SetAPIKey: %v", err)
			}
			if err := env.cfg.MarkMonitorDeleted(env.ctx, deletedTestTLSName); err != nil {
				t.Fatalf("MarkMonitorDeleted: %v", err)
			}
			if !env.cfg.MonitorDeleted() {
				t.Fatalf("marker not set")
			}

			tt.change(t, env)

			calls := env.api.configCalls.Load()
			if err := env.cfg.Reload(env.ctx); err != nil {
				t.Fatalf("Reload: %v", err)
			}
			if env.cfg.MonitorDeleted() {
				t.Errorf("MonitorDeleted() = true after the key changed")
			}
			if env.api.configCalls.Load() == calls {
				t.Errorf("Reload did not call the api after the key changed")
			}
		})
	}

	t.Run("marker gone after NewAppConfig on an edited state.json", func(t *testing.T) {
		env, cleanup := setupTestConfig(t)
		defer cleanup()

		if err := env.cfg.SetAPIKey("key-a"); err != nil {
			t.Fatalf("SetAPIKey: %v", err)
		}
		if err := env.cfg.MarkMonitorDeleted(env.ctx, deletedTestTLSName); err != nil {
			t.Fatalf("MarkMonitorDeleted: %v", err)
		}
		editStateFile(t, env, func(state map[string]any) {
			state["API"] = map[string]any{"APIKey": "key-c"}
		})

		second := newSecondConfig(t, env)
		if second.MonitorDeleted() {
			t.Errorf("MonitorDeleted() = true for a marker set under another key")
		}
	})
}

func TestStateFromOlderAgent(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	env.api.SetConfigResponse(deletedTestConfig("active", "active"))
	createTestStateFile(t, env.tmpDir, "key-old")

	calls := env.api.configCalls.Load()
	cfg := newSecondConfig(t, env)
	if cfg.MonitorDeleted() {
		t.Errorf("MonitorDeleted() = true for a state.json without a marker")
	}
	if env.api.configCalls.Load() == calls {
		t.Errorf("NewAppConfig did not call the api")
	}
	if !cfg.IPv4().IsLive() {
		t.Errorf("IPv4 not live after load")
	}
}

func TestWaitFor(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	if err := env.cfg.SetAPIKey("key-a"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	deleted := env.cfg.MonitorDeleted

	t.Run("condition becomes true", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(env.ctx, 5*time.Second)
		defer cancel()

		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = env.cfg.MarkMonitorDeleted(ctx, deletedTestTLSName)
		}()
		if !env.cfg.WaitFor(ctx, deleted) {
			t.Fatalf("WaitFor = false, want true")
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(env.ctx)
		cancel()
		if env.cfg.WaitFor(ctx, func() bool { return false }) {
			t.Fatalf("WaitFor = true on a canceled context")
		}
	})

	if n := countWaiters(env.cfg); n != 0 {
		t.Errorf("%d waiters left registered", n)
	}
}

// TestWaitUntilLiveMonitorDeleted: WaitUntilLive sends nothing for a
// deleted monitor. Without a certificate it waits until ctx ends; the
// agent's session cancels it when the monitor is deleted. (With a
// certificate, the JWT wait returns ErrMonitorDeleted.)
func TestWaitUntilLiveMonitorDeleted(t *testing.T) {
	env, cleanup := setupTestConfig(t)
	defer cleanup()

	if err := env.cfg.SetAPIKey("key-a"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	if err := env.cfg.MarkMonitorDeleted(env.ctx, deletedTestTLSName); err != nil {
		t.Fatalf("MarkMonitorDeleted: %v", err)
	}

	calls := env.api.configCalls.Load()
	tokens := env.api.tokenCalls.Load()
	ctx, cancel := context.WithTimeout(env.ctx, 200*time.Millisecond)
	defer cancel()

	err := env.cfg.WaitUntilLive(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitUntilLive err = %v, want %v", err, context.DeadlineExceeded)
	}
	if got := env.api.configCalls.Load(); got != calls {
		t.Errorf("config calls grew from %d to %d", calls, got)
	}
	if got := env.api.tokenCalls.Load(); got != tokens {
		t.Errorf("token calls grew from %d to %d", tokens, got)
	}
}

func TestStatusByFamily(t *testing.T) {
	v4 := netip.MustParseAddr("192.0.2.10")
	v6 := netip.MustParseAddr("2001:db8::10")

	tests := []struct {
		name   string
		ipv4   IPConfig
		ipv6   IPConfig
		marker bool
		want   map[string]string
	}{
		{
			name: "both active",
			ipv4: IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &v4},
			ipv6: IPConfig{Status: ntpdb.MonitorsStatusTesting, IP: &v6},
			want: map[string]string{"v4": "active", "v6": "testing"},
		},
		{
			name: "one deleted",
			ipv4: IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &v4},
			ipv6: IPConfig{Status: ntpdb.MonitorsStatusDeleted, IP: &v6},
			want: map[string]string{"v4": "active", "v6": "deleted"},
		},
		{
			name:   "marker",
			ipv4:   IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &v4},
			ipv6:   IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &v6},
			marker: true,
			want:   map[string]string{"v4": "deleted", "v6": "deleted"},
		},
		{
			name: "no IPv6",
			ipv4: IPConfig{Status: ntpdb.MonitorsStatusPaused, IP: &v4},
			ipv6: IPConfig{},
			want: map[string]string{"v4": "paused"},
		},
		{
			// status isn't one of METRICS.md's values; report nothing
			name: "IPv6 without status",
			ipv4: IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &v4},
			ipv6: IPConfig{IP: &v6},
			want: map[string]string{"v4": "active"},
		},
		{
			name:   "IPv6 without status, marker",
			ipv4:   IPConfig{Status: ntpdb.MonitorsStatusActive, IP: &v4},
			ipv6:   IPConfig{IP: &v6},
			marker: true,
			want:   map[string]string{"v4": "deleted", "v6": "deleted"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac := &appConfig{}
			ac.API.APIKey = "key-a"
			ac.Data.IPv4 = tt.ipv4
			ac.Data.IPv6 = tt.ipv6
			if tt.marker {
				ac.setMonitorDeletedLocked(deletedTestTLSName)
			}

			got := ac.statusByFamily()
			if len(got) != len(tt.want) {
				t.Errorf("statusByFamily() = %v, want %v", got, tt.want)
			}
			for k, w := range tt.want {
				if got[k] != w {
					t.Errorf("statusByFamily()[%q] = %q, want %q", k, got[k], w)
				}
			}
		})
	}
}

// TestHTTPConfigBothDeletedSaveError: when state.json can't be written,
// the marker applies in memory, the error is returned, and the agent
// doesn't log that the monitor was marked deleted.
func TestHTTPConfigBothDeletedSaveError(t *testing.T) {
	const markedLog = "all addresses deleted, monitor marked deleted"
	tests := []struct {
		name      string
		saveFails bool
	}{
		{name: "saved"},
		{name: "save fails", saveFails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, cleanup := setupTestConfig(t)
			defer cleanup()

			env.api.SetConfigResponse(deletedTestConfig("deleted", "deleted"))
			if err := env.cfg.SetAPIKey("key-a"); err != nil {
				t.Fatalf("SetAPIKey: %v", err)
			}

			if tt.saveFails {
				// A directory blocks the temporary file even when running as root.
				tmpPath := filepath.Join(env.tmpDir, env.cfg.Env().String(), stateFile+".tmp")
				if err := os.Mkdir(tmpPath, 0o700); err != nil {
					t.Fatalf("block temporary state file: %v", err)
				}
			}

			var buf bytes.Buffer
			ctx := logger.NewContext(env.ctx, slog.New(slog.NewTextHandler(&buf, nil)))
			_, err := env.cfg.LoadAPIAppConfig(ctx)
			if (err != nil) != tt.saveFails {
				t.Errorf("LoadAPIAppConfig err = %v, want error %v", err, tt.saveFails)
			}
			if !env.cfg.MonitorDeleted() {
				t.Errorf("MonitorDeleted() = false, want the marker")
			}
			if got := strings.Contains(buf.String(), markedLog); got == tt.saveFails {
				t.Errorf("logged %q: %v, want %v\n%s", markedLog, got, !tt.saveFails, buf.String())
			}
		})
	}
}

// The two calls that send the API key refuse a deleted monitor.
func TestDeletedMonitorSendsNoKey(t *testing.T) {
	tests := []struct {
		name string
		call func(ctx context.Context, cfg AppConfig) error
	}{
		{"LoadAPIAppConfig", func(ctx context.Context, cfg AppConfig) error {
			_, err := cfg.LoadAPIAppConfig(ctx)
			return err
		}},
		{"LoadAPIAppConfigWithCertificateRequest", func(ctx context.Context, cfg AppConfig) error {
			_, err := cfg.LoadAPIAppConfigWithCertificateRequest(ctx)
			return err
		}},
		{"GetJWTToken", func(ctx context.Context, cfg AppConfig) error {
			_, err := cfg.GetJWTToken(ctx)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, cleanup := setupTestConfig(t)
			defer cleanup()
			if err := env.cfg.SetAPIKey("key-a"); err != nil {
				t.Fatalf("SetAPIKey: %v", err)
			}
			if err := env.cfg.MarkMonitorDeleted(env.ctx, deletedTestTLSName); err != nil {
				t.Fatalf("MarkMonitorDeleted: %v", err)
			}
			calls := env.api.configCalls.Load()
			tokens := env.api.tokenCalls.Load()

			if err := tt.call(env.ctx, env.cfg); !errors.Is(err, ErrMonitorDeleted) {
				t.Errorf("err = %v, want %v", err, ErrMonitorDeleted)
			}
			if got := env.api.configCalls.Load(); got != calls {
				t.Errorf("config calls grew from %d to %d", calls, got)
			}
			if got := env.api.tokenCalls.Load(); got != tokens {
				t.Errorf("token calls grew from %d to %d", tokens, got)
			}
		})
	}
}
