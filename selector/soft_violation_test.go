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

// softServer is the server of the soft violation scenarios.
var softServer = &serverInfo{ID: 1982, AccountID: ptr(9999), IP: "203.0.113.1", IPVersion: "v4"}

// softIP returns an address in the /20 numbered n%32 of 198.18.0.0/15.
func softIP(n int64) string {
	n %= 32
	return fmt.Sprintf("198.%d.%d.10", 18+n/16, (n%16)*16)
}

// evaluateSoftRows evaluates rows against softServer as a review does, and
// returns them with their account limits.
func evaluateSoftRows(sl *Selector, rows []softRow) ([]evaluatedMonitor, map[int64]*accountLimit) {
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
	return sl.evaluateMonitors(monitors, softServer, limits, limitViolations), limits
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

// Swaps of rows with and without constraint violations.
func TestSelectionRulesSoftViolations(t *testing.T) {
	const (
		active    = ntpdb.ServerScoresStatusActive
		testing_  = ntpdb.ServerScoresStatusTesting
		candidate = ntpdb.ServerScoresStatusCandidate

		forActive  = 40 // samples enough for testing -> active
		forTesting = 20 // samples enough for candidate -> testing only
	)
	tests := []struct {
		name   string
		rows   []softRow
		counts ntpdb.GetServerPromotionCountsRow
		want   map[int64]ntpdb.ServerScoresStatus
		// reasons are the reasons of some of the changes
		reasons map[int64]string
	}{
		{
			// 40 leaves for candidate, so 30 in its /20 can take its place
			name: "better candidate in the /20 of the testing row it replaces",
			rows: concatRows(softRows(1, 8, active, forActive), softRows(10, 14, testing_, forTesting),
				[]softRow{
					{id: 40, status: testing_, count: forTesting, priority: 100, ip: "198.19.0.10"},
					{id: 30, status: candidate, count: forTesting, priority: 20, ip: "198.19.0.11"},
				}),
			want: map[int64]ntpdb.ServerScoresStatus{40: candidate, 30: testing_},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sl := &Selector{log: slog.Default()}
			rows, limits := evaluateSoftRows(sl, tt.rows)

			changes := sl.applySelectionRules(
				context.Background(), rows, softServer, limits,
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
