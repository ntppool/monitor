package cmd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.ntppool.org/monitor/ntpdb"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"go.ntppool.org/monitor/client/config"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	apiv2connect "go.ntppool.org/monitor/gen/monitor/v2/monitorv2connect"
)

type configHandler struct {
	apiv2connect.UnimplementedMonitorServiceHandler
	resp  *apiv2.GetConfigResponse
	err   error
	monID string
}

func (h *configHandler) GetConfig(_ context.Context, req *apiv2.GetConfigRequest) (*apiv2.GetConfigResponse, error) {
	h.monID = req.MonId
	return h.resp, h.err
}

func TestCheckFamilyConfig(t *testing.T) {
	tests := []struct {
		name       string
		is4        bool
		noIP       bool
		resp       *apiv2.GetConfigResponse
		err        func(t *testing.T) error
		wantMonID  string
		wantErr    error
		wantAnyErr bool
		wantLog    string
	}{
		{name: "ok IPv6", resp: &apiv2.GetConfigResponse{Samples: 3}, wantMonID: "2001:db8::10"},
		{name: "ok IPv4", is4: true, resp: &apiv2.GetConfigResponse{Samples: 3}, wantMonID: "192.0.2.10"},
		{
			name: "address deleted", err: func(t *testing.T) error { return deletedErr(t, testTLSName, true) },
			wantMonID: "2001:db8::10", wantErr: config.ErrAddressDeleted,
			wantLog: "IPv6 address 2001:db8::10 " + addressCopy,
		},
		{
			name: "monitor deleted", err: func(t *testing.T) error { return deletedErr(t, testTLSName, false) },
			wantMonID: "2001:db8::10", wantErr: config.ErrMonitorDeleted,
			wantLog: monitorCopy,
		},
		{
			name: "stale name", err: func(t *testing.T) error { return deletedErr(t, "old.devel.mon.ntppool.dev", false) },
			wantMonID: "2001:db8::10", wantAnyErr: true,
		},
		// the family lost its address after familiesToCheck listed it
		{name: "no address", noIP: true, wantAnyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &configHandler{resp: tt.resp}
			if tt.err != nil {
				h.err = tt.err(t)
			}
			srv := connect.NewServer()
			apiv2connect.RegisterMonitorServiceHandler(srv, h)
			client := apiv2connect.NewMonitorServiceClient(connect.NewClient(connectinprocess.New(srv)))

			st := newFakeState()
			if tt.noIP {
				st.clearIP(tt.is4)
			}
			log, buf := testLogger()

			cfg, err := checkFamilyConfig(t.Context(), log, client, st, tt.is4)

			if h.monID != tt.wantMonID {
				t.Errorf("MonId = %q, want %q", h.monID, tt.wantMonID)
			}
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("err = %v, want %v", err, tt.wantErr)
				}
			case tt.wantAnyErr:
				if err == nil {
					t.Fatal("want an error")
				}
				if errors.Is(err, config.ErrAddressDeleted) || errors.Is(err, config.ErrMonitorDeleted) {
					t.Errorf("stale detail treated as a deletion: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if cfg == nil || cfg.Samples != 3 {
					t.Errorf("cfg = %v", cfg)
				}
			}
			if tt.wantLog != "" && !strings.Contains(buf.String(), tt.wantLog) {
				t.Errorf("log lacks %q\n%s", tt.wantLog, buf)
			}
			if tt.wantLog == "" && strings.Contains(buf.String(), "deleted") {
				t.Errorf("unexpected deletion log\n%s", buf)
			}
		})
	}
}

func TestFamiliesToCheck(t *testing.T) {
	tests := []struct {
		name   string
		v4, v6 ntpdb.MonitorsStatus
		want   []bool
	}{
		{name: "both live", v4: ntpdb.MonitorsStatusActive, v6: ntpdb.MonitorsStatusTesting, want: []bool{true, false}},
		{name: "v6 paused", v4: ntpdb.MonitorsStatusActive, v6: ntpdb.MonitorsStatusPaused, want: []bool{true}},
		{name: "v4 pending", v4: ntpdb.MonitorsStatusPending, v6: ntpdb.MonitorsStatusActive, want: []bool{false}},
		{name: "v6 deleted", v4: ntpdb.MonitorsStatusActive, v6: ntpdb.MonitorsStatusDeleted, want: []bool{true}},
		{name: "none live", v4: ntpdb.MonitorsStatusPaused, v6: ntpdb.MonitorsStatusDeleted, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeState()
			st.setStatus(true, tt.v4)
			st.setStatus(false, tt.v6)
			got := familiesToCheck(st)
			if !slices.Equal(got, tt.want) {
				t.Errorf("familiesToCheck = %v, want %v", got, tt.want)
			}
		})
	}
}
