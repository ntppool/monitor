package cmd

import (
	"context"
	"strings"
	"testing"

	"go.ntppool.org/monitor/ntpdb"
)

// settingsLoadQuerier answers the `db settings` queries from fixed rows.
type settingsLoadQuerier struct {
	ntpdb.Querier
	servers  []ntpdb.GetSettingsServerLoadRow
	monitors []ntpdb.GetSettingsMonitorLoadRow
}

func (q settingsLoadQuerier) GetSystemSetting(context.Context, string) ([]byte, error) {
	return []byte(`{"new_monitor_servers": 100}`), nil
}

func (q settingsLoadQuerier) GetSettingsServerLoad(context.Context, int64) ([]ntpdb.GetSettingsServerLoadRow, error) {
	return q.servers, nil
}

func (q settingsLoadQuerier) GetSettingsStatusCounts(context.Context) ([]ntpdb.GetSettingsStatusCountsRow, error) {
	return nil, nil
}

func (q settingsLoadQuerier) GetSettingsMonitorLoad(context.Context, ntpdb.GetSettingsMonitorLoadParams) ([]ntpdb.GetSettingsMonitorLoadRow, error) {
	return q.monitors, nil
}

func (q settingsLoadQuerier) GetSettingsTrialStarts(context.Context, float64) ([]ntpdb.GetSettingsTrialStartsRow, error) {
	return nil, nil
}

func (q settingsLoadQuerier) GetSettingsPromotions(context.Context, ntpdb.GetSettingsPromotionsParams) ([]ntpdb.GetSettingsPromotionsRow, error) {
	return nil, nil
}

func TestSettingsReportServerWarnings(t *testing.T) {
	tests := []struct {
		name     string
		q        settingsLoadQuerier
		wantWarn []string // IP versions with a new_monitor_servers warning
	}{
		{
			name: "monitors without live servers",
			q: settingsLoadQuerier{
				servers:  []ntpdb.GetSettingsServerLoadRow{{IpVersion: "v4", Servers: 1000}},
				monitors: []ntpdb.GetSettingsMonitorLoadRow{{IpVersion: "v4", ActiveMonitors: 5}, {IpVersion: "v6", ActiveMonitors: 3}},
			},
		},
		{
			name: "few servers",
			q: settingsLoadQuerier{
				servers:  []ntpdb.GetSettingsServerLoadRow{{IpVersion: "v4", Servers: 1000}, {IpVersion: "v6", Servers: 2}},
				monitors: []ntpdb.GetSettingsMonitorLoadRow{{IpVersion: "v4", ActiveMonitors: 5}, {IpVersion: "v6", ActiveMonitors: 3}},
			},
			wantWarn: []string{"v6"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := buildSettingsReport(t.Context(), tt.q)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, v := range []string{"v4", "v6"} {
				for _, f := range r.Findings {
					if strings.HasPrefix(f.Message, "new_monitor_servers ") && strings.HasSuffix(f.Message, " "+v+" servers") {
						got = append(got, v)
					}
				}
			}
			if strings.Join(got, ",") != strings.Join(tt.wantWarn, ",") {
				t.Errorf("new_monitor_servers warnings for %v, want %v", got, tt.wantWarn)
			}
		})
	}
}
