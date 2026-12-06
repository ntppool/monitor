package selector

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"testing"

	"go.ntppool.org/monitor/ntpdb"
)

// softRow is a row of a soft violation scenario. Rows are listed best
// first, as GetMonitorPriority returns them.
type softRow struct {
	id        int64
	status    ntpdb.ServerScoresStatus
	count     int64
	unhealthy bool
	ip        string // "": softIP(id)
	account   int64  // 0: the monitor's own account, its id
	priority  int    // 0: the id
	limit     bool   // the row breaks its account limit
}

// softServer returns the server of the soft violation scenarios.
func softServer() *serverInfo {
	return &serverInfo{ID: 1982, AccountID: ptr(9999), IP: "203.0.113.1", IPVersion: "v4"}
}

// softIP returns an address in the /20 numbered n%32 of 198.18.0.0/15.
func softIP(n int64) string {
	n %= 32
	return fmt.Sprintf("198.%d.%d.10", 18+n/16, (n%16)*16)
}

// evaluateSoftRows evaluates rows against server as a review does, and
// returns them with their account limits.
func evaluateSoftRows(sl *Selector, server *serverInfo, rows []softRow) ([]evaluatedMonitor, map[int64]*accountLimit) {
	monitors := make([]monitorCandidate, len(rows))
	wrapped := make([]evaluatedMonitor, len(rows))
	limitViolations := map[int64]*constraintViolation{}
	for i, r := range rows {
		m := monitorCandidate{
			ID:           r.id,
			AccountID:    ptr(r.id),
			IP:           softIP(r.id),
			GlobalStatus: ntpdb.MonitorsStatusActive,
			ServerStatus: r.status,
			HasMetrics:   r.count > 0,
			IsHealthy:    !r.unhealthy && r.count > 0,
			Count:        r.count,
			Priority:     int(r.id),
		}
		if r.ip != "" {
			m.IP = r.ip
		}
		if r.account != 0 {
			m.AccountID = ptr(r.account)
		}
		if r.priority != 0 {
			m.Priority = r.priority
		}
		if r.limit {
			limitViolations[r.id] = &constraintViolation{Type: violationLimit, Details: "test"}
		}
		monitors[i] = m
		wrapped[i] = evaluatedMonitor{monitor: m}
	}
	limits := accountLimitsFor(wrapped)
	return sl.evaluateMonitors(monitors, server, limits, limitViolations), limits
}

// softRows returns healthy rows from..to-1 with the status and count.
func softRows(from, to int64, status ntpdb.ServerScoresStatus, count int64) []softRow {
	var rows []softRow
	for id := from; id < to; id++ {
		rows = append(rows, softRow{id: id, status: status, count: count})
	}
	return rows
}

func concatRows(parts ...[]softRow) []softRow {
	var rows []softRow
	for _, p := range parts {
		rows = append(rows, p...)
	}
	return rows
}

// A healthy active or testing row whose only problem is a soft constraint
// violation (account limit, network diversity) stays until a swap replaces
// it or excess trimming takes it. Hard violations and unhealthy rows are
// removed by Rule 2.
func TestSelectionRulesSoftViolations(t *testing.T) {
	const (
		active    = ntpdb.ServerScoresStatusActive
		testing_  = ntpdb.ServerScoresStatusTesting
		candidate = ntpdb.ServerScoresStatusCandidate

		forActive  = 40 // samples enough for testing -> active
		forTesting = 20 // samples enough for candidate -> testing only
	)
	// row 7 shares the /20 of row 1, which keeps the network's place
	diversity7 := softRow{id: 7, status: active, count: forActive, ip: "198.18.16.11"}
	unhealthy := func(r softRow) softRow { r.unhealthy = true; return r }

	tests := []struct {
		name   string
		rows   []softRow
		counts ntpdb.GetServerPromotionCountsRow
		want   map[int64]ntpdb.ServerScoresStatus
		// reasons are the reasons of some of the changes
		reasons map[int64]string
	}{
		{
			// the testing rows have too few samples to be promoted
			name: "active diversity violator with no replacer stays",
			rows: concatRows(softRows(1, 7, active, forActive), []softRow{diversity7},
				softRows(10, 12, testing_, forTesting)),
			want: map[int64]ntpdb.ServerScoresStatus{},
		},
		{
			name: "testing limit violator with no candidate stays",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 14, testing_, forTesting),
				[]softRow{{id: 14, status: testing_, count: forTesting, limit: true}}),
			want: map[int64]ntpdb.ServerScoresStatus{},
		},
		{
			// 50 ranks below 7, a swap of a soft violator doesn't need
			// a better replacer
			name: "active diversity violator swapped for a worse testing row",
			rows: concatRows(softRows(1, 7, active, forActive), []softRow{diversity7},
				[]softRow{{id: 50, status: testing_, count: forActive}}),
			want:    map[int64]ntpdb.ServerScoresStatus{7: testing_, 50: active},
			reasons: map[int64]string{7: "replaced: network_diversity"},
		},
		{
			// a performance swap into active already used the window's
			// budget; replacing a soft violator is a health promotion
			name: "swap of a soft violator is a health promotion",
			rows: concatRows(softRows(1, 7, active, forActive), []softRow{diversity7},
				[]softRow{{id: 50, status: testing_, count: forActive}}),
			counts:  ntpdb.GetServerPromotionCountsRow{IntoActive: 1},
			want:    map[int64]ntpdb.ServerScoresStatus{7: testing_, 50: active},
			reasons: map[int64]string{7: "replaced: network_diversity"},
		},
		{
			name: "testing limit violator swapped for a worse candidate",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 14, testing_, forTesting),
				[]softRow{
					{id: 14, status: testing_, count: forTesting, limit: true},
					{id: 60, status: candidate, count: forTesting},
				}),
			want:    map[int64]ntpdb.ServerScoresStatus{14: candidate, 60: testing_},
			reasons: map[int64]string{14: "replaced: limit"},
		},
		{
			name: "unhealthy candidate doesn't replace a soft violator",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 14, testing_, forTesting),
				[]softRow{
					{id: 14, status: testing_, count: forTesting, limit: true},
					{id: 60, status: candidate, count: forTesting, unhealthy: true},
				}),
			want: map[int64]ntpdb.ServerScoresStatus{},
		},
		{
			// 14 leaves for candidate, so 60 in its /20 can take its place
			name: "replacer in the /20 of the limit violator it replaces",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 14, testing_, forTesting),
				[]softRow{
					{id: 14, status: testing_, count: forTesting, limit: true, ip: "198.19.0.10"},
					{id: 60, status: candidate, count: forTesting, ip: "198.19.0.11"},
				}),
			want:    map[int64]ntpdb.ServerScoresStatus{14: candidate, 60: testing_},
			reasons: map[int64]string{14: "replaced: limit"},
		},
		{
			// 7 holds no place in its /20, so 50 can take its place in
			// active; 7 in testing is then a soft violator itself
			name: "testing row in the /20 of the active limit violator it replaces",
			rows: concatRows(softRows(1, 7, active, forActive),
				[]softRow{
					{id: 7, status: active, count: forActive, limit: true, ip: "198.19.0.10"},
					{id: 50, status: testing_, count: forActive, ip: "198.19.0.11"},
				}),
			want:    map[int64]ntpdb.ServerScoresStatus{7: testing_, 50: active},
			reasons: map[int64]string{7: "replaced: limit"},
		},
		{
			// the same for a performance swap of a row without a violation
			name: "better candidate in the /20 of the testing row it replaces",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 14, testing_, forTesting),
				[]softRow{
					{id: 40, status: testing_, count: forTesting, priority: 100, ip: "198.19.0.10"},
					{id: 30, status: candidate, count: forTesting, priority: 20, ip: "198.19.0.11"},
				}),
			want: map[int64]ntpdb.ServerScoresStatus{40: candidate, 30: testing_},
		},
		{
			// no active rows; 11 has the diversity violation and holds no
			// place, so 10 is promoted and 11 waits for a swap
			name: "row keeping the network's place is promoted past a soft violator",
			rows: []softRow{
				{id: 10, status: testing_, count: forActive, ip: "192.0.2.10"},
				{id: 11, status: testing_, count: forActive, ip: "192.0.2.11"},
			},
			want: map[int64]ntpdb.ServerScoresStatus{10: active},
		},
		{
			// Rule 2 demotes 10, which keeps the /20's place over 11, so
			// 11 holds the place again: 60 doesn't fill a slot beside
			// it, it replaces it
			name: "soft row counts again once the row keeping its place leaves",
			rows: concatRows(softRows(1, 8, active, forActive),
				[]softRow{
					{id: 10, status: testing_, count: forTesting, unhealthy: true, ip: "192.0.2.10"},
					{id: 11, status: testing_, count: forTesting, ip: "192.0.2.11"},
				},
				softRows(12, 15, testing_, forTesting),
				[]softRow{{id: 60, status: candidate, count: forTesting, ip: "192.0.2.12"}}),
			want:    map[int64]ntpdb.ServerScoresStatus{10: candidate, 11: candidate, 60: testing_},
			reasons: map[int64]string{11: "replaced: network_diversity"},
		},
		{
			// Rule 1.5 demotes 3, the limit violator, to testing; 60 in
			// its /20 can't fill the free testing slot beside it
			name: "no promotion into the network of a demoted soft row",
			rows: concatRows(softRows(1, 3, active, forActive),
				[]softRow{{id: 3, status: active, count: forActive, limit: true, ip: "192.0.2.10"}},
				softRows(4, 9, active, forActive),
				softRows(10, 13, testing_, forTesting),
				[]softRow{{id: 60, status: candidate, count: forTesting, ip: "192.0.2.11"}}),
			want: map[int64]ntpdb.ServerScoresStatus{3: testing_},
		},
		{
			name:    "unhealthy row with a soft violation is removed by rule 2",
			rows:    concatRows(softRows(1, 7, active, forActive), []softRow{unhealthy(diversity7)}),
			want:    map[int64]ntpdb.ServerScoresStatus{7: testing_},
			reasons: map[int64]string{7: "gradual removal (health or constraints)"},
		},
		{
			// 5 active is the safe threshold for active (target - 2)
			name: "unhealthy row with a soft violation is held at the safe threshold",
			rows: concatRows(softRows(1, 5, active, forActive),
				[]softRow{{id: 5, status: active, count: forActive, unhealthy: true, ip: "198.18.16.11"}}),
			want: map[int64]ntpdb.ServerScoresStatus{},
		},
		{
			name: "same subnet as the server is removed at the safe threshold",
			rows: concatRows(softRows(1, 5, active, forActive),
				[]softRow{{id: 5, status: active, count: forActive, ip: "203.0.113.50"}}),
			want:    map[int64]ntpdb.ServerScoresStatus{5: testing_},
			reasons: map[int64]string{5: "gradual removal (health or constraints)"},
		},
		{
			name: "same account as the server is removed at the safe threshold",
			rows: concatRows(softRows(1, 5, active, forActive),
				[]softRow{{id: 5, status: active, count: forActive, account: 9999}}),
			want:    map[int64]ntpdb.ServerScoresStatus{5: testing_},
			reasons: map[int64]string{5: "gradual removal (health or constraints)"},
		},
		{
			// 2 over the target: the soft violator, then the worst row
			name: "rule 1.5 demotes the soft violator before a worse row",
			rows: concatRows(softRows(1, 3, active, forActive),
				[]softRow{{id: 3, status: active, count: forActive, limit: true}},
				softRows(4, 10, active, forActive)),
			want:    map[int64]ntpdb.ServerScoresStatus{3: testing_, 9: testing_},
			reasons: map[int64]string{3: "excess active demotion"},
		},
		{
			// 2 over the testing target of 5
			name: "rule 2.5 demotes the soft violator before a worse row",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 12, testing_, forTesting),
				[]softRow{{id: 12, status: testing_, count: forTesting, limit: true}},
				softRows(13, 17, testing_, forTesting)),
			want:    map[int64]ntpdb.ServerScoresStatus{12: candidate, 16: candidate},
			reasons: map[int64]string{12: "excess testing monitors"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sl := &Selector{log: slog.Default()}
			server := softServer()
			rows, limits := evaluateSoftRows(sl, server, tt.rows)

			changes := sl.applySelectionRules(
				context.Background(), rows, server, limits,
				sl.promotionBudgetFor(tt.counts, rows),
			)

			final := map[int64]ntpdb.ServerScoresStatus{}
			reasons := map[int64]string{}
			for _, c := range changes {
				if _, seen := final[c.monitorID]; seen {
					t.Errorf("monitor %d changed twice; changes: %+v", c.monitorID, changes)
				}
				final[c.monitorID] = c.toStatus
				reasons[c.monitorID] = c.reason
			}
			if !maps.Equal(final, tt.want) {
				t.Errorf("changes to %v, want %v; changes: %+v", final, tt.want, changes)
			}
			for id, want := range tt.reasons {
				if reasons[id] != want {
					t.Errorf("monitor %d reason %q, want %q", id, reasons[id], want)
				}
			}
		})
	}
}
