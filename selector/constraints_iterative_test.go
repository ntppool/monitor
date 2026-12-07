package selector

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"go.ntppool.org/monitor/ntpdb"
)

func TestCheckAccountConstraintsIterative(t *testing.T) {
	sl := &Selector{}

	// Helper to create account flags JSON
	createAccountFlags := func(limit int) *json.RawMessage {
		flags := accountFlags{MonitorsPerServerLimit: limit, MonitorEnabled: true}
		data, _ := json.Marshal(flags)
		rawMessage := json.RawMessage(data)
		return &rawMessage
	}

	// Helper to create monitor row
	createMonitor := func(id int64, accountID int64, status ntpdb.ServerScoresStatus, priority int32, limit int) ntpdb.GetMonitorPriorityRow {
		return ntpdb.GetMonitorPriorityRow{
			ID:              id,
			AccountID:       pgtype.Int8{Int64: accountID, Valid: true},
			Status:          status,
			MonitorPriority: priority,
			AccountFlags:    createAccountFlags(limit),
		}
	}

	// sampled gives a row samples and marks it healthy, as GetMonitorPriority
	// does for a row that reports
	sampled := func(row ntpdb.GetMonitorPriorityRow) ntpdb.GetMonitorPriorityRow {
		row.Count = 12
		row.Healthy = true
		return row
	}
	// withStep sets the averages GetMonitorPriority ranks equal priorities by
	withStep := func(row ntpdb.GetMonitorPriorityRow, step float64, rtt int32) ntpdb.GetMonitorPriorityRow {
		row.AvgStep = step
		row.AvgRtt = rtt
		return row
	}
	// unhealthyRow gives a row samples with a negative average step
	unhealthyRow := func(row ntpdb.GetMonitorPriorityRow) ntpdb.GetMonitorPriorityRow {
		row.Count = 12
		row.AvgStep = -0.5
		return row
	}

	tests := []struct {
		name                string
		monitors            []ntpdb.GetMonitorPriorityRow
		hard                map[int64]bool // rows with a hard violation
		expectedViolations  map[int64]bool // monitor ID -> should have violation
		expectedViolationID []int64        // monitors that should have violations
	}{
		{
			// ranked as GetMonitorPriority ranks: rows with samples, then
			// healthy rows, before priority; so the row without samples
			// (priority 0) is the worst, not the best
			name: "row_without_samples_ranks_last",
			monitors: []ntpdb.GetMonitorPriorityRow{
				sampled(createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 20, 2)),
				sampled(createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 30, 2)),
				createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 0, 2),
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true,
			},
		},
		{
			// equal priority: GetMonitorPriority ranks the higher avg_step
			// first, then the lower avg_rtt, before the monitor id
			name: "equal_priority_higher_avg_step_wins",
			monitors: []ntpdb.GetMonitorPriorityRow{
				withStep(sampled(createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 20, 2)), 0.5, 20),
				withStep(sampled(createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2)), 0.9, 20),
				withStep(sampled(createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 20, 2)), 0.7, 20),
			},
			expectedViolations: map[int64]bool{
				1: true, 2: false, 3: false,
			},
		},
		{
			name: "equal_priority_and_step_lower_avg_rtt_wins",
			monitors: []ntpdb.GetMonitorPriorityRow{
				withStep(sampled(createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 20, 2)), 0.9, 30),
				withStep(sampled(createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2)), 0.9, 10),
				withStep(sampled(createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 20, 2)), 0.9, 20),
			},
			expectedViolations: map[int64]bool{
				1: true, 2: false, 3: false,
			},
		},
		{
			// the account is one over its limit; the unhealthy row ranks
			// after the healthy ones and is the one flagged
			name: "unhealthy_row_flagged_over_healthy",
			monitors: []ntpdb.GetMonitorPriorityRow{
				sampled(createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 20, 2)),
				sampled(createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 30, 2)),
				unhealthyRow(createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 10, 2)),
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true,
			},
		},
		{
			name: "equal_priority_lower_id_wins",
			monitors: []ntpdb.GetMonitorPriorityRow{
				sampled(createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2)),
				sampled(createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 20, 2)),
				sampled(createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 20, 2)),
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true,
			},
		},
		{
			name: "no_violations_under_limit",
			monitors: []ntpdb.GetMonitorPriorityRow{
				createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 10, 2),  // account 100, active, priority 10
				createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2),  // account 100, active, priority 20
				createMonitor(3, 100, ntpdb.ServerScoresStatusTesting, 30, 2), // account 100, testing, priority 30
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: false,
			},
		},
		{
			name: "active_monitors_exceed_limit_worst_performer_flagged",
			monitors: []ntpdb.GetMonitorPriorityRow{
				createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 10, 2), // account 100, active, priority 10 (best)
				createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2), // account 100, active, priority 20 (middle)
				createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 30, 2), // account 100, active, priority 30 (worst) - should be flagged
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true,
			},
		},
		{
			name: "testing_monitors_exceed_limit_worst_performer_flagged",
			monitors: []ntpdb.GetMonitorPriorityRow{
				createMonitor(1, 100, ntpdb.ServerScoresStatusTesting, 10, 2), // account 100, testing, priority 10 (best)
				createMonitor(2, 100, ntpdb.ServerScoresStatusTesting, 20, 2), // account 100, testing, priority 20 (middle)
				createMonitor(3, 100, ntpdb.ServerScoresStatusTesting, 30, 2), // account 100, testing, priority 30 (middle)
				createMonitor(4, 100, ntpdb.ServerScoresStatusTesting, 40, 2), // account 100, testing, priority 40 (worst) - should be flagged
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: false, 4: true,
			},
		},
		{
			name: "separate_limits_per_category",
			monitors: []ntpdb.GetMonitorPriorityRow{
				// Account 100 - 3 active (limit 2) + 3 testing (limit 3)
				createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 10, 2),  // active, best - keep
				createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2),  // active, middle - keep
				createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 30, 2),  // active, worst - flag
				createMonitor(4, 100, ntpdb.ServerScoresStatusTesting, 15, 2), // testing, best - keep
				createMonitor(5, 100, ntpdb.ServerScoresStatusTesting, 25, 2), // testing, middle - keep
				createMonitor(6, 100, ntpdb.ServerScoresStatusTesting, 35, 2), // testing, worst - keep (under testing limit of 3)
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true, // only worst active flagged
				4: false, 5: false, 6: false, // all testing monitors OK
			},
		},
		{
			name: "candidates_are_exempt",
			monitors: []ntpdb.GetMonitorPriorityRow{
				createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 10, 2),    // active
				createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2),    // active
				createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 30, 2),    // active - should be flagged
				createMonitor(4, 100, ntpdb.ServerScoresStatusCandidate, 40, 2), // candidate - exempt
				createMonitor(5, 100, ntpdb.ServerScoresStatusCandidate, 50, 2), // candidate - exempt
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true, // worst active flagged
				4: false, 5: false, // candidates exempt
			},
		},
		{
			// a row with a hard violation is paused in the review and
			// takes no slot: the two other rows are within the limit
			name: "hard_row_takes_no_slot",
			monitors: []ntpdb.GetMonitorPriorityRow{
				sampled(createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 10, 2)),
				sampled(createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2)),
				sampled(createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 30, 2)),
			},
			hard: map[int64]bool{1: true},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: false,
			},
		},
		{
			name: "multiple_accounts_separate_limits",
			monitors: []ntpdb.GetMonitorPriorityRow{
				// Account 100 - 3 active (limit 2)
				createMonitor(1, 100, ntpdb.ServerScoresStatusActive, 10, 2), // account 100, keep
				createMonitor(2, 100, ntpdb.ServerScoresStatusActive, 20, 2), // account 100, keep
				createMonitor(3, 100, ntpdb.ServerScoresStatusActive, 30, 2), // account 100, flag
				// Account 200 - 2 active (limit 2)
				createMonitor(4, 200, ntpdb.ServerScoresStatusActive, 15, 2), // account 200, keep
				createMonitor(5, 200, ntpdb.ServerScoresStatusActive, 25, 2), // account 200, keep
			},
			expectedViolations: map[int64]bool{
				1: false, 2: false, 3: true, // only account 100's worst flagged
				4: false, 5: false, // account 200 is under limit
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			violations := sl.checkAccountConstraintsIterative(tt.monitors, tt.hard)

			// Check that expected violations match
			for monitorID, shouldHaveViolation := range tt.expectedViolations {
				_, hasViolation := violations[monitorID]
				if shouldHaveViolation && !hasViolation {
					t.Errorf("monitor %d should have violation but doesn't", monitorID)
				}
				if !shouldHaveViolation && hasViolation {
					t.Errorf("monitor %d should not have violation but does: %v", monitorID, violations[monitorID])
				}
			}

			// Verify violation details
			for monitorID, violation := range violations {
				if violation.Type != violationLimit {
					t.Errorf("monitor %d has wrong violation type: got %v, want %v", monitorID, violation.Type, violationLimit)
				}
				if violation.Details == "" {
					t.Errorf("monitor %d violation missing details", monitorID)
				}
			}
		})
	}
}

func TestCheckAccountConstraintsIterative_EdgeCases(t *testing.T) {
	sl := &Selector{}

	// Helper to create account flags JSON
	createAccountFlags := func(limit int) *json.RawMessage {
		flags := accountFlags{MonitorsPerServerLimit: limit, MonitorEnabled: true}
		data, _ := json.Marshal(flags)
		rawMessage := json.RawMessage(data)
		return &rawMessage
	}

	t.Run("empty_monitors_list", func(t *testing.T) {
		violations := sl.checkAccountConstraintsIterative([]ntpdb.GetMonitorPriorityRow{}, nil)
		if len(violations) != 0 {
			t.Errorf("expected no violations for empty list, got %d", len(violations))
		}
	})

	t.Run("monitors_without_accounts", func(t *testing.T) {
		monitors := []ntpdb.GetMonitorPriorityRow{
			{
				ID:              1,
				AccountID:       pgtype.Int8{Valid: false}, // no account
				Status:          ntpdb.ServerScoresStatusActive,
				MonitorPriority: 10,
				AccountFlags:    createAccountFlags(2),
			},
		}
		violations := sl.checkAccountConstraintsIterative(monitors, nil)
		if len(violations) != 0 {
			t.Errorf("expected no violations for monitors without accounts, got %d", len(violations))
		}
	})

	t.Run("candidate_monitors_exempt", func(t *testing.T) {
		monitors := []ntpdb.GetMonitorPriorityRow{
			{
				ID:              1,
				AccountID:       pgtype.Int8{Int64: 100, Valid: true},
				Status:          ntpdb.ServerScoresStatusCandidate,
				MonitorPriority: 10,
				AccountFlags:    createAccountFlags(2),
			},
		}
		violations := sl.checkAccountConstraintsIterative(monitors, nil)
		if len(violations) != 0 {
			t.Errorf("expected no violations for candidate monitors, got %d", len(violations))
		}
	})

	t.Run("default_limit_used_when_no_flags", func(t *testing.T) {
		monitors := []ntpdb.GetMonitorPriorityRow{
			{
				ID:              1,
				AccountID:       pgtype.Int8{Int64: 100, Valid: true},
				Status:          ntpdb.ServerScoresStatusActive,
				MonitorPriority: 10,
				AccountFlags:    nil, // no flags
			},
			{
				ID:              2,
				AccountID:       pgtype.Int8{Int64: 100, Valid: true},
				Status:          ntpdb.ServerScoresStatusActive,
				MonitorPriority: 20,
				AccountFlags:    nil, // no flags
			},
			{
				ID:              3,
				AccountID:       pgtype.Int8{Int64: 100, Valid: true},
				Status:          ntpdb.ServerScoresStatusActive,
				MonitorPriority: 30,
				AccountFlags:    nil, // no flags
			},
		}
		violations := sl.checkAccountConstraintsIterative(monitors, nil)

		// Should use default limit of 2, so monitor 3 (worst) should be flagged
		if len(violations) != 1 {
			t.Errorf("expected 1 violation with default limit, got %d", len(violations))
		}
		if _, hasViolation := violations[3]; !hasViolation {
			t.Errorf("monitor 3 should be flagged when using default limit")
		}
	})
}

// The promotion counts leave out the rows with a hard violation, as
// checkAccountConstraintsIterative does; an account with only such rows still
// has a limit.
func TestBuildAccountLimitsFromMonitorsSkipsHardRows(t *testing.T) {
	sl := &Selector{}
	row := func(id, accountID int64, status ntpdb.ServerScoresStatus) ntpdb.GetMonitorPriorityRow {
		return ntpdb.GetMonitorPriorityRow{
			ID:        id,
			AccountID: pgtype.Int8{Int64: accountID, Valid: true},
			Status:    status,
		}
	}
	rows := []ntpdb.GetMonitorPriorityRow{
		row(1, 100, ntpdb.ServerScoresStatusActive),
		row(2, 100, ntpdb.ServerScoresStatusActive),
		row(3, 100, ntpdb.ServerScoresStatusTesting),
		row(4, 100, ntpdb.ServerScoresStatusTesting),
		row(5, 100, ntpdb.ServerScoresStatusCandidate),
		row(6, 200, ntpdb.ServerScoresStatusActive),
	}

	tests := []struct {
		name    string
		hard    map[int64]bool
		want100 accountLimit
		want200 accountLimit
	}{
		{
			name:    "no hard rows",
			want100: accountLimit{AccountID: 100, MaxPerServer: defaultAccountLimitPerServer, ActiveCount: 2, TestingCount: 2},
			want200: accountLimit{AccountID: 200, MaxPerServer: defaultAccountLimitPerServer, ActiveCount: 1},
		},
		{
			name:    "hard rows left out",
			hard:    map[int64]bool{1: true, 3: true, 6: true},
			want100: accountLimit{AccountID: 100, MaxPerServer: defaultAccountLimitPerServer, ActiveCount: 1, TestingCount: 1},
			want200: accountLimit{AccountID: 200, MaxPerServer: defaultAccountLimitPerServer},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limits := sl.buildAccountLimitsFromMonitors(rows, tt.hard)
			for id, want := range map[int64]accountLimit{100: tt.want100, 200: tt.want200} {
				got, ok := limits[id]
				if !ok {
					t.Fatalf("no limit for account %d", id)
				}
				if *got != want {
					t.Errorf("account %d: got %+v, want %+v", id, *got, want)
				}
			}
		})
	}
}
