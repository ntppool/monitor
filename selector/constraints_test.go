package selector

import (
	"log/slog"
	"slices"
	"testing"
	"time"

	"go.ntppool.org/monitor/ntpdb"
)

func TestCheckNetworkConstraint(t *testing.T) {
	sl := &Selector{
		log: slog.Default(),
	}

	tests := []struct {
		name      string
		monitorIP string
		serverIP  string
		wantErr   bool
	}{
		{
			name:      "same_ipv4_24_subnet",
			monitorIP: "192.168.1.10",
			serverIP:  "192.168.1.20",
			wantErr:   true,
		},
		{
			name:      "different_ipv4_24_subnet",
			monitorIP: "192.168.1.10",
			serverIP:  "192.168.2.20",
			wantErr:   false,
		},
		{
			name:      "same_ipv6_48_subnet",
			monitorIP: "2001:db8:1234::1",
			serverIP:  "2001:db8:1234::2",
			wantErr:   true,
		},
		{
			name:      "different_ipv6_48_subnet",
			monitorIP: "2001:db8:1234::1",
			serverIP:  "2001:db8:5678::2",
			wantErr:   false,
		},
		{
			name:      "ipv4_and_ipv6_different_families",
			monitorIP: "192.168.1.10",
			serverIP:  "2001:db8:1234::1",
			wantErr:   false,
		},
		{
			name:      "empty_monitor_ip",
			monitorIP: "",
			serverIP:  "192.168.1.20",
			wantErr:   false,
		},
		{
			name:      "empty_server_ip",
			monitorIP: "192.168.1.10",
			serverIP:  "",
			wantErr:   false,
		},
		{
			name:      "invalid_monitor_ip",
			monitorIP: "not-an-ip",
			serverIP:  "192.168.1.20",
			wantErr:   true,
		},
		{
			name:      "invalid_server_ip",
			monitorIP: "192.168.1.10",
			serverIP:  "not-an-ip",
			wantErr:   true,
		},
		{
			name:      "same_exact_ip",
			monitorIP: "192.168.1.10",
			serverIP:  "192.168.1.10",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sl.checkNetworkConstraint(tt.monitorIP, tt.serverIP)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkNetworkConstraint() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// contains is a helper function to check if a string contains a substring
func contains(s, substr string) bool {
	return len(substr) > 0 && len(s) >= len(substr) && s[:len(substr)] == substr || len(s) > len(substr) && contains(s[1:], substr)
}

func TestCheckNetworkDiversityConstraint(t *testing.T) {
	sl := &Selector{}

	tests := []struct {
		name        string
		monitorID   int64
		monitorIP   string
		others      []monitorCandidate
		wantErr     bool
		errContains string
	}{
		{
			name:      "no_existing_monitors",
			monitorID: 1,
			monitorIP: "192.168.1.10",
			others:    []monitorCandidate{},
			wantErr:   false,
		},
		{
			name:      "ipv4_no_diversity_conflict",
			monitorID: 1,
			monitorIP: "192.168.1.10",
			others: []monitorCandidate{
				{
					ID:           2,
					IP:           "10.0.0.1",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
			},
			wantErr: false,
		},
		{
			name:      "ipv4_diversity_conflict_same_20",
			monitorID: 1,
			monitorIP: "192.168.1.10",
			others: []monitorCandidate{
				{
					ID:           2,
					IP:           "192.168.2.20",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
				{
					ID:           3,
					IP:           "192.168.3.30",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
			},
			wantErr:     true,
			errContains: "monitor would conflict",
		},
		{
			name:      "ipv6_no_diversity_conflict",
			monitorID: 1,
			monitorIP: "2001:db8:1234::1",
			others: []monitorCandidate{
				{
					ID:           2,
					IP:           "2001:db8:5678::1",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
			},
			wantErr: false,
		},
		{
			name:      "ipv6_diversity_conflict_same_44",
			monitorID: 1,
			monitorIP: "2001:db8:1234::1",
			others: []monitorCandidate{
				{
					ID:           2,
					IP:           "2001:db8:1234:1::1",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
				{
					ID:           3,
					IP:           "2001:db8:1234:2::1",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
			},
			wantErr:     true,
			errContains: "monitor would conflict",
		},
		{
			name:      "mixed_status_only_count_target",
			monitorID: 1,
			monitorIP: "192.168.1.10",
			others: []monitorCandidate{
				{
					ID:           2,
					IP:           "192.168.2.20",
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
				{
					ID:           3,
					IP:           "192.168.3.30",
					ServerStatus: ntpdb.ServerScoresStatusTesting,
				},
			},
			wantErr: true, // Conflicts with active monitor when targeting active
		},
		{
			name:      "self_reference_should_not_conflict",
			monitorID: 100,
			monitorIP: "192.168.1.10",
			others: []monitorCandidate{
				{
					ID:           100,            // Same ID as the monitor being checked
					IP:           "192.168.1.10", // Same IP
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
				{
					ID:           101,
					IP:           "10.0.0.1", // Different network
					ServerStatus: ntpdb.ServerScoresStatusActive,
				},
			},
			wantErr: false, // Should not conflict with itself
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sl.checkNetworkDiversityConstraint(tt.monitorID, tt.monitorIP, tt.others)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkNetworkDiversityConstraint() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && tt.errContains != "" {
				if !contains(err.Error(), tt.errContains) {
					t.Errorf("checkNetworkDiversityConstraint() error = %v, want error containing %v", err, tt.errContains)
				}
			}
		})
	}
}

func TestCanPromoteToTesting(t *testing.T) {
	sl := &Selector{
		log: slog.Default(),
	}

	// Helper function to create monitor candidate
	createMonitor := func(id int64, accountID int64, ip string, globalStatus ntpdb.MonitorsStatus, serverStatus ntpdb.ServerScoresStatus) *monitorCandidate {
		return &monitorCandidate{
			ID:           id,
			AccountID:    &accountID,
			IP:           ip,
			GlobalStatus: globalStatus,
			ServerStatus: serverStatus,
			IsHealthy:    true,
			HasMetrics:   true,
		}
	}

	// Helper function to create server info
	createServer := func(id int64, accountID int64, ip string) *serverInfo {
		return &serverInfo{
			ID:        id,
			AccountID: &accountID,
			IP:        ip,
		}
	}

	tests := []struct {
		name          string
		monitor       *monitorCandidate
		server        *serverInfo
		accountLimits map[int64]*accountLimit
		others        []monitorCandidate
		wantPromote   bool
	}{
		{
			name:    "requires_active_or_testing_global_status",
			monitor: createMonitor(1, 1, "10.0.0.1", ntpdb.MonitorsStatusPending, ntpdb.ServerScoresStatusCandidate),
			server:  createServer(1, 2, "192.168.1.1"),
			accountLimits: map[int64]*accountLimit{
				1: {AccountID: 1, MaxPerServer: 5, ActiveCount: 0, TestingCount: 0},
			},
			others:      []monitorCandidate{},
			wantPromote: false, // Global status is pending, not active/testing
		},
		{
			name:    "account_limit_blocks_promotion",
			monitor: createMonitor(1, 1, "10.0.0.1", ntpdb.MonitorsStatusActive, ntpdb.ServerScoresStatusCandidate),
			server:  createServer(1, 2, "192.168.1.1"),
			accountLimits: map[int64]*accountLimit{
				1: {AccountID: 1, MaxPerServer: 2, ActiveCount: 0, TestingCount: 3}, // Testing limit exceeded
			},
			others:      []monitorCandidate{},
			wantPromote: false,
		},
		{
			name:    "network_diversity_blocks_promotion",
			monitor: createMonitor(1, 1, "192.168.1.10", ntpdb.MonitorsStatusActive, ntpdb.ServerScoresStatusCandidate),
			server:  createServer(1, 2, "10.0.0.1"),
			accountLimits: map[int64]*accountLimit{
				1: {AccountID: 1, MaxPerServer: 5, ActiveCount: 0, TestingCount: 0},
			},
			others: []monitorCandidate{
				{
					ID:           2,
					AccountID:    ptr(int64(2)),
					IP:           "192.168.1.20", // Same /24 subnet
					ServerStatus: ntpdb.ServerScoresStatusTesting,
				},
			},
			wantPromote: false,
		},
		{
			name:    "normal_promotion_without_constraints",
			monitor: createMonitor(1, 1, "10.0.0.1", ntpdb.MonitorsStatusActive, ntpdb.ServerScoresStatusCandidate),
			server:  createServer(1, 2, "192.168.1.1"),
			accountLimits: map[int64]*accountLimit{
				1: {AccountID: 1, MaxPerServer: 5, ActiveCount: 0, TestingCount: 0},
			},
			others:      []monitorCandidate{},
			wantPromote: true,
		},
		{
			name:    "multiple_constraint_violations_block_promotion",
			monitor: createMonitor(1, 1, "192.168.1.10", ntpdb.MonitorsStatusActive, ntpdb.ServerScoresStatusCandidate),
			server:  createServer(1, 1, "10.0.0.1"), // Same account as monitor
			accountLimits: map[int64]*accountLimit{
				1: {AccountID: 1, MaxPerServer: 2, ActiveCount: 0, TestingCount: 3}, // Testing limit exceeded
			},
			others: []monitorCandidate{
				{
					ID:           2,
					AccountID:    ptr(int64(2)),
					IP:           "192.168.1.20", // Same /24 subnet
					ServerStatus: ntpdb.ServerScoresStatusTesting,
				},
			},
			wantPromote: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPromote := sl.canPromoteToTesting(tt.monitor, tt.server, tt.accountLimits, tt.others)
			if gotPromote != tt.wantPromote {
				t.Errorf("canPromoteToTesting() = %v, want %v", gotPromote, tt.wantPromote)
			}
		})
	}
}

func TestIsUnchangeableConstraint(t *testing.T) {
	tests := []struct {
		name             string
		violationType    constraintViolationType
		wantUnchangeable bool
	}{
		{
			name:             "network_same_subnet_is_unchangeable",
			violationType:    violationNetworkSameSubnet,
			wantUnchangeable: true,
		},
		{
			name:             "account_violation_is_unchangeable",
			violationType:    violationAccount,
			wantUnchangeable: true,
		},
		{
			name:             "limit_violation_is_changeable",
			violationType:    violationLimit,
			wantUnchangeable: false,
		},
		{
			name:             "network_diversity_violation_is_changeable",
			violationType:    violationNetworkDiversity,
			wantUnchangeable: false,
		},
		{
			name:             "no_violation_is_changeable",
			violationType:    violationNone,
			wantUnchangeable: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isUnchangeableConstraint(tt.violationType)
			if got != tt.wantUnchangeable {
				t.Errorf("isUnchangeableConstraint(%v) = %v, want %v", tt.violationType, got, tt.wantUnchangeable)
			}
		})
	}
}

func TestShouldCheckConstraintResolution(t *testing.T) {
	sl := &Selector{
		log: slog.Default(),
	}

	now := time.Now()

	tests := []struct {
		name        string
		monitor     monitorCandidate
		pauseReason pauseReason
		wantCheck   bool
	}{
		{
			name: "non_paused_monitor_should_not_check",
			monitor: monitorCandidate{
				ServerStatus:        ntpdb.ServerScoresStatusActive,
				LastConstraintCheck: nil,
			},
			pauseReason: pauseConstraintViolation,
			wantCheck:   false,
		},
		{
			name: "paused_monitor_never_checked_should_check",
			monitor: monitorCandidate{
				ServerStatus:        ntpdb.ServerScoresStatusPaused,
				LastConstraintCheck: nil,
			},
			pauseReason: pauseConstraintViolation,
			wantCheck:   true,
		},
		{
			name: "paused_constraint_monitor_checked_recently_should_not_check",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				LastConstraintCheck: func() *time.Time {
					t := now.Add(-4 * time.Hour) // 4 hours ago, less than 8 hour threshold
					return &t
				}(),
			},
			pauseReason: pauseConstraintViolation,
			wantCheck:   false,
		},
		{
			name: "paused_constraint_monitor_checked_long_ago_should_check",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				LastConstraintCheck: func() *time.Time {
					t := now.Add(-10 * time.Hour) // 10 hours ago, more than 8 hour threshold
					return &t
				}(),
			},
			pauseReason: pauseConstraintViolation,
			wantCheck:   true,
		},
		{
			name: "paused_excess_monitor_checked_recently_should_not_check",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				LastConstraintCheck: func() *time.Time {
					t := now.Add(-100 * time.Hour) // 100 hours ago, less than 120 hour threshold
					return &t
				}(),
			},
			pauseReason: pauseExcess,
			wantCheck:   false,
		},
		{
			name: "paused_excess_monitor_checked_long_ago_should_check",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				LastConstraintCheck: func() *time.Time {
					t := now.Add(-130 * time.Hour) // 130 hours ago, more than 120 hour threshold
					return &t
				}(),
			},
			pauseReason: pauseExcess,
			wantCheck:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sl.shouldCheckConstraintResolution(tt.monitor, tt.pauseReason)
			if got != tt.wantCheck {
				t.Errorf("shouldCheckConstraintResolution() = %v, want %v", got, tt.wantCheck)
			}
		})
	}
}

func TestCheckConstraintResolution(t *testing.T) {
	sl := &Selector{
		log: slog.Default(),
	}

	tests := []struct {
		name         string
		monitor      monitorCandidate
		server       *serverInfo
		wantResolved bool
	}{
		{
			name: "non_paused_monitor_should_not_resolve",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusActive,
				ConstraintViolationType: func() *string {
					s := string(violationNetworkSameSubnet)
					return &s
				}(),
			},
			server: &serverInfo{
				IP: "192.168.2.1", // Different subnet
			},
			wantResolved: false,
		},
		{
			name: "paused_monitor_no_violation_type_should_resolve",
			monitor: monitorCandidate{
				ServerStatus:            ntpdb.ServerScoresStatusPaused,
				ConstraintViolationType: nil,
			},
			server: &serverInfo{
				IP: "192.168.1.1",
			},
			wantResolved: true,
		},
		{
			name: "paused_monitor_changeable_violation_should_resolve",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				ConstraintViolationType: func() *string {
					s := string(violationLimit) // Changeable constraint
					return &s
				}(),
			},
			server: &serverInfo{
				IP: "192.168.1.1",
			},
			wantResolved: true,
		},
		{
			name: "paused_monitor_network_constraint_resolved_should_resolve",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				IP:           "192.168.1.10",
				ConstraintViolationType: func() *string {
					s := string(violationNetworkSameSubnet)
					return &s
				}(),
			},
			server: &serverInfo{
				IP: "192.168.2.1", // Different /24 subnet
			},
			wantResolved: true,
		},
		{
			name: "paused_monitor_network_constraint_still_violated_should_not_resolve",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				IP:           "192.168.1.10",
				ConstraintViolationType: func() *string {
					s := string(violationNetworkSameSubnet)
					return &s
				}(),
			},
			server: &serverInfo{
				IP: "192.168.1.20", // Same /24 subnet
			},
			wantResolved: false,
		},
		{
			name: "paused_monitor_account_constraint_resolved_should_resolve",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				AccountID: func() *int64 {
					id := int64(1)
					return &id
				}(),
				ConstraintViolationType: func() *string {
					s := string(violationAccount)
					return &s
				}(),
			},
			server: &serverInfo{
				AccountID: func() *int64 {
					id := int64(2) // Different account
					return &id
				}(),
			},
			wantResolved: true,
		},
		{
			name: "paused_monitor_account_constraint_still_violated_should_not_resolve",
			monitor: monitorCandidate{
				ServerStatus: ntpdb.ServerScoresStatusPaused,
				AccountID: func() *int64 {
					id := int64(1)
					return &id
				}(),
				ConstraintViolationType: func() *string {
					s := string(violationAccount)
					return &s
				}(),
			},
			server: &serverInfo{
				AccountID: func() *int64 {
					id := int64(1) // Same account
					return &id
				}(),
			},
			wantResolved: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sl.checkConstraintResolution(tt.monitor, tt.server, nil)
			if got != tt.wantResolved {
				t.Errorf("checkConstraintResolution() = %v, want %v", got, tt.wantResolved)
			}
		})
	}
}

// Of the active and testing rows in one diversity network only the first
// keeps its place: active rows before testing rows, and within a status the
// order of the rows (best first). A row that leaves anyway holds no place.
func TestCheckNetworkDiversityIterative(t *testing.T) {
	const (
		active    = ntpdb.ServerScoresStatusActive
		testing_  = ntpdb.ServerScoresStatusTesting
		candidate = ntpdb.ServerScoresStatusCandidate
	)
	row := func(id int64, status ntpdb.ServerScoresStatus, ip string) monitorCandidate {
		return monitorCandidate{ID: id, ServerStatus: status, IP: ip}
	}

	tests := []struct {
		name    string
		rows    []monitorCandidate
		leaving []int64
		want    []int64
	}{
		{
			name:    "a row that leaves anyway doesn't hold the slot",
			rows:    []monitorCandidate{row(10, active, "192.0.2.10"), row(11, testing_, "192.0.2.11")},
			leaving: []int64{10},
		},
		{
			name:    "the next row holds the slot",
			rows:    []monitorCandidate{row(10, active, "192.0.2.10"), row(11, testing_, "192.0.2.11"), row(12, testing_, "192.0.2.12")},
			leaving: []int64{10},
			want:    []int64{12},
		},
		{
			name: "testing pair loses the second",
			rows: []monitorCandidate{row(10, testing_, "192.0.2.10"), row(11, testing_, "192.0.2.11")},
			want: []int64{11},
		},
		{
			name: "active pair loses the second",
			rows: []monitorCandidate{row(10, active, "192.0.2.10"), row(11, active, "192.0.2.11")},
			want: []int64{11},
		},
		{
			name: "active keeps its place over a better ranked testing row",
			rows: []monitorCandidate{row(10, testing_, "192.0.2.10"), row(11, active, "192.0.2.11")},
			want: []int64{10},
		},
		{
			name: "three in one network keep one",
			rows: []monitorCandidate{row(10, testing_, "192.0.2.10"), row(11, testing_, "192.0.2.11"), row(12, active, "192.0.2.12")},
			want: []int64{10, 11},
		},
		{
			name: "candidates are not checked",
			rows: []monitorCandidate{row(10, active, "192.0.2.10"), row(11, candidate, "192.0.2.11")},
		},
		{
			name: "different /20s",
			rows: []monitorCandidate{row(10, active, "198.18.0.10"), row(11, testing_, "198.18.16.10")},
		},
		{
			name: "ipv6 in one /44",
			rows: []monitorCandidate{row(10, testing_, "2001:db8:10::1"), row(11, testing_, "2001:db8:1f::1"), row(12, testing_, "2001:db8:20::1")},
			want: []int64{11},
		},
		{
			name: "rows without an ip are not checked",
			rows: []monitorCandidate{row(10, active, ""), row(11, active, "")},
		},
	}

	sl := &Selector{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leaving := map[int64]bool{}
			for _, id := range tt.leaving {
				leaving[id] = true
			}
			violations := sl.checkNetworkDiversityIterative(tt.rows, leaving)
			var got []int64
			for id, v := range violations {
				if v.Type != violationNetworkDiversity {
					t.Errorf("monitor %d violation type %q, want %q", id, v.Type, violationNetworkDiversity)
				}
				got = append(got, id)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("flagged %v, want %v", got, tt.want)
			}
		})
	}
}

// A row that leaves anyway holds no place in its diversity network, so a
// healthy row beside it isn't flagged for it.
func TestLeavesAnyway(t *testing.T) {
	const (
		active    = ntpdb.ServerScoresStatusActive
		testing_  = ntpdb.ServerScoresStatusTesting
		candidate = ntpdb.ServerScoresStatusCandidate
	)
	row := func(status ntpdb.ServerScoresStatus, opts ...func(*monitorCandidate)) monitorCandidate {
		m := monitorCandidate{ID: 10, ServerStatus: status, GlobalStatus: ntpdb.MonitorsStatusActive, HasMetrics: true, IsHealthy: true}
		for _, o := range opts {
			o(&m)
		}
		return m
	}
	unhealthy := func(m *monitorCandidate) { m.IsHealthy = false }
	noSamples := func(m *monitorCandidate) { m.HasMetrics, m.IsHealthy = false, false }
	paused := func(m *monitorCandidate) { m.GlobalStatus = ntpdb.MonitorsStatusPaused }
	none := &constraintViolation{Type: violationNone}

	tests := []struct {
		name      string
		monitor   monitorCandidate
		violation *constraintViolation
		want      bool
	}{
		{"healthy active row stays", row(active), none, false},
		{"healthy testing row stays", row(testing_), none, false},
		{"unhealthy active row leaves", row(active, unhealthy), none, true},
		{"unhealthy testing row leaves", row(testing_, unhealthy), none, true},
		{"row without samples leaves", row(active, noSamples), none, true},
		{"globally paused monitor leaves", row(testing_, paused), none, true},
		{"row with a violation leaves", row(active), &constraintViolation{Type: violationLimit}, true},
		{"candidate is not in service", row(candidate, unhealthy), none, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := leavesAnyway(tt.monitor, tt.violation); got != tt.want {
				t.Errorf("leavesAnyway = %v, want %v", got, tt.want)
			}
		})
	}
}

// A row over its account limit that also breaks a hard constraint (same
// account, same subnet as the server) gets the hard violation, so it is
// removed and paused. Before the fix the account limit came first: the row
// got `limit`, a soft violation, and a healthy one stayed until a swap.
func TestEvaluateMonitorsHardViolationBeforeLimit(t *testing.T) {
	const serverAccount = 5
	server := &serverInfo{ID: 1, AccountID: ptr(serverAccount), IP: "203.0.113.1", IPVersion: "v4"}

	tests := []struct {
		name      string
		row       evaluatedMonitor
		wantType  constraintViolationType
		wantState candidateState
	}{
		{
			name:      "same account",
			row:       trialRow(10, ntpdb.ServerScoresStatusActive, withIP("192.0.2.10"), withAccount(serverAccount)),
			wantType:  violationAccount,
			wantState: candidateOut,
		},
		{
			name:      "same subnet",
			row:       trialRow(11, ntpdb.ServerScoresStatusActive, withIP("203.0.113.11"), withAccount(7)),
			wantType:  violationNetworkSameSubnet,
			wantState: candidateOut,
		},
		{
			name:      "limit only",
			row:       trialRow(12, ntpdb.ServerScoresStatusActive, withIP("198.51.100.12"), withAccount(7)),
			wantType:  violationLimit,
			wantState: candidateReplace,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sl := &Selector{log: slog.Default()}
			m := tt.row.monitor
			limitViolations := map[int64]*constraintViolation{
				m.ID: {Type: violationLimit, Details: "over the account limit"},
			}

			evaluated := sl.evaluateMonitors([]monitorCandidate{m}, server, map[int64]*accountLimit{}, limitViolations)

			em := evaluated[0]
			if em.currentViolation.Type != tt.wantType {
				t.Errorf("violation = %q, want %q", em.currentViolation.Type, tt.wantType)
			}
			if em.recommendedState != tt.wantState {
				t.Errorf("state = %v, want %v", em.recommendedState, tt.wantState)
			}
		})
	}
}
