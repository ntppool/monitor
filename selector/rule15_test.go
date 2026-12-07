package selector

import (
	"context"
	"log/slog"
	"testing"

	"go.ntppool.org/monitor/monitorsettings"
	"go.ntppool.org/monitor/ntpdb"
)

// TestRule15_ActiveExcessDemotion tests that Rule 1.5 (Active Excess Demotion) demotes excess active monitors
func TestRule15_ActiveExcessDemotion(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	// Create scenario: 9 active monitors (target 7), no testing monitors
	activeMonitors := make([]evaluatedMonitor, 9)
	for i := 0; i < 9; i++ {
		activeMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 1),
				ServerStatus: ntpdb.ServerScoresStatusActive,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				RTT:          float64(i + 1), // Monitors 8-9 have highest RTT (worst performance)
				IsHealthy:    true,           // Make sure monitors are healthy
			},
			recommendedState: candidateIn, // All healthy
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	server := &serverInfo{ID: 1982}
	accountLimits := make(map[int64]*accountLimit)

	changes := s.applySelectionRules(ctx, activeMonitors, server, accountLimits, s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, activeMonitors))

	// Debug: Log all changes
	t.Logf("Total changes: %d", len(changes))
	for i, change := range changes {
		t.Logf("Change %d: monitor %d from %s to %s, reason: %s", i, change.monitorID, change.fromStatus, change.toStatus, change.reason)
	}

	// Should demote 2 excess active monitors (9 -> 7)
	activeDemotions := 0
	for _, change := range changes {
		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus == ntpdb.ServerScoresStatusTesting {
			activeDemotions++
			t.Logf("Demoted monitor %d: %s", change.monitorID, change.reason)
		}
	}

	if activeDemotions != 2 {
		t.Errorf("Expected 2 active demotions, got %d", activeDemotions)
	}

	// Should demote worst performers (monitors 8 and 9 with highest RTT)
	expectedDemotions := []int64{8, 9}
	actualDemotions := []int64{}
	for _, change := range changes {
		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus == ntpdb.ServerScoresStatusTesting {
			actualDemotions = append(actualDemotions, change.monitorID)
		}
	}

	for _, expected := range expectedDemotions {
		found := false
		for _, actual := range actualDemotions {
			if actual == expected {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Expected monitor %d to be demoted, but it wasn't", expected)
		}
	}
}

// TestRule15_EmergencyOverrideBlocked tests that Rule 1.5 (Active Excess Demotion) is blocked during emergency override
func TestRule15_EmergencyOverrideBlocked(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	// Create scenario: 0 active, 9 testing monitors (should trigger emergency override)
	testingMonitors := make([]evaluatedMonitor, 9)
	for i := 0; i < 9; i++ {
		testingMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 1),
				ServerStatus: ntpdb.ServerScoresStatusTesting,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				IsHealthy:    true,
				Count:        monitorsettings.HistoricalMinForActive, // Ensure testing monitors can be promoted to active
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	server := &serverInfo{ID: 1982}
	accountLimits := make(map[int64]*accountLimit)

	changes := s.applySelectionRules(ctx, testingMonitors, server, accountLimits, s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, testingMonitors))

	// Should have promotions (emergency override) but no active→testing demotions from Rule 1.5 (Active Excess Demotion)
	promotions := 0
	activeDemotions := 0
	for _, change := range changes {
		if change.fromStatus == ntpdb.ServerScoresStatusTesting && change.toStatus == ntpdb.ServerScoresStatusActive {
			promotions++
		}
		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus == ntpdb.ServerScoresStatusTesting &&
			change.reason == "excess active demotion" {
			activeDemotions++
		}
	}

	if promotions == 0 {
		t.Error("Expected emergency promotions, got none")
	}

	if activeDemotions > 0 {
		t.Errorf("Rule 1.5 (Active Excess Demotion) should be blocked during emergency override, but got %d demotions", activeDemotions)
	}
}

// TestRule15_SafetyCheck tests that Rule 1.5 (Active Excess Demotion) never reduces active count to 0
func TestRule15_SafetyCheck(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	// Create scenario: 1 active monitor (should not be demoted due to safety check)
	activeMonitors := []evaluatedMonitor{
		{
			monitor: monitorCandidate{
				ID:           1,
				ServerStatus: ntpdb.ServerScoresStatusActive,
				GlobalStatus: ntpdb.MonitorsStatusActive,
			},
			recommendedState: candidateIn,
		},
	}

	server := &serverInfo{ID: 1982}
	accountLimits := make(map[int64]*accountLimit)

	changes := s.applySelectionRules(ctx, activeMonitors, server, accountLimits, s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, activeMonitors))

	// Should not demote the only active monitor
	activeDemotions := 0
	for _, change := range changes {
		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus == ntpdb.ServerScoresStatusTesting &&
			change.reason == "excess active demotion" {
			activeDemotions++
		}
	}

	if activeDemotions > 0 {
		t.Errorf("Rule 1.5 (Active Excess Demotion) should not reduce active count to 0, but got %d demotions", activeDemotions)
	}
}

// TestRule15_WithCandidatePromotion tests the Server 1486 scenario
func TestRule15_WithCandidatePromotion(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	// Create scenario: 8 active, 4 testing, 2 candidates (like Server 1486)
	activeMonitors := make([]evaluatedMonitor, 8)
	for i := 0; i < 8; i++ {
		activeMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 1),
				ServerStatus: ntpdb.ServerScoresStatusActive,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				RTT:          float64(i + 1),
				IsHealthy:    true,
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	testingMonitors := make([]evaluatedMonitor, 4)
	for i := 0; i < 4; i++ {
		testingMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 10),
				ServerStatus: ntpdb.ServerScoresStatusTesting,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				RTT:          float64(i + 10),
				IsHealthy:    true,
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	candidateMonitors := make([]evaluatedMonitor, 2)
	for i := 0; i < 2; i++ {
		candidateMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 20),
				ServerStatus: ntpdb.ServerScoresStatusCandidate,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				IsHealthy:    true,
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	allMonitors := append(append(activeMonitors, testingMonitors...), candidateMonitors...)
	server := &serverInfo{ID: 1486}
	accountLimits := make(map[int64]*accountLimit)

	changes := s.applySelectionRules(ctx, allMonitors, server, accountLimits, s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, allMonitors))

	// Count changes by type
	activeDemotions := 0
	candidatePromotions := 0
	testingDemotions := 0

	for _, change := range changes {
		t.Logf("Change: monitor %d from %s to %s, reason: %s",
			change.monitorID, change.fromStatus, change.toStatus, change.reason)

		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus == ntpdb.ServerScoresStatusTesting {
			activeDemotions++
		}
		if change.fromStatus == ntpdb.ServerScoresStatusCandidate && change.toStatus == ntpdb.ServerScoresStatusTesting {
			candidatePromotions++
		}
		if change.fromStatus == ntpdb.ServerScoresStatusTesting && change.toStatus == ntpdb.ServerScoresStatusCandidate {
			testingDemotions++
		}
	}

	// Expected behavior:
	// - Should demote 1 active (8→7)
	// - Should promote 1 candidate to testing (fill testing pool)
	// - Should demote 1 testing back to candidate (6→5 to respect dynamic target)

	if activeDemotions != 1 {
		t.Errorf("Expected 1 active demotion, got %d", activeDemotions)
	}

	// With working count fix, should not over-promote to testing
	finalTestingCount := 4 + activeDemotions + candidatePromotions - testingDemotions
	if finalTestingCount > 5 {
		t.Errorf("Final testing count %d exceeds dynamic target of 5", finalTestingCount)
	}
}

// TestRule15_SkipsBlockedMonitor is a regression test: Rule 1.5's guard previously only
// skipped monitors already marked candidateOut, so a monitor marked candidateBlock (globally
// paused/deleted, scheduled by Rule 1 for immediate active->candidate removal) could also
// receive an active->testing change from Rule 1.5. Since both changes are applied in order
// and the later one wins, the blocked monitor ended up stuck in "testing" instead of being
// removed. Rule 1.5 must also skip candidateBlock monitors.
func TestRule15_SkipsBlockedMonitor(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	// 9 active monitors (target 7); monitor 9 has the worst RTT and is globally
	// paused, so it is marked candidateBlock for immediate removal by Rule 1.
	activeMonitors := make([]evaluatedMonitor, 9)
	for i := 0; i < 9; i++ {
		activeMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 1),
				ServerStatus: ntpdb.ServerScoresStatusActive,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				RTT:          float64(i + 1), // Monitor 9 has the highest RTT (worst performance)
				IsHealthy:    true,
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}
	activeMonitors[8].monitor.GlobalStatus = ntpdb.MonitorsStatusPaused
	activeMonitors[8].recommendedState = candidateBlock

	server := &serverInfo{ID: 1982}
	accountLimits := make(map[int64]*accountLimit)

	changes := s.applySelectionRules(ctx, activeMonitors, server, accountLimits, s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, activeMonitors))

	t.Logf("Total changes: %d", len(changes))
	for _, change := range changes {
		t.Logf("Change: monitor %d from %s to %s, reason: %s", change.monitorID, change.fromStatus, change.toStatus, change.reason)
	}

	for _, change := range changes {
		if change.monitorID == 9 && change.fromStatus == ntpdb.ServerScoresStatusActive &&
			change.toStatus == ntpdb.ServerScoresStatusTesting {
			t.Errorf("monitor 9 is candidateBlock and must not also receive an active->testing change from Rule 1.5, got: %+v", change)
		}
	}

	blockedToCandidate := false
	for _, change := range changes {
		if change.monitorID == 9 && change.fromStatus == ntpdb.ServerScoresStatusActive &&
			change.toStatus == ntpdb.ServerScoresStatusCandidate {
			blockedToCandidate = true
		}
	}
	if !blockedToCandidate {
		t.Errorf("expected monitor 9 (candidateBlock) to receive the Rule 1 active->candidate change")
	}
}

// TestRule5_TestingCapacityLimit tests the Server 1065 scenario
func TestRule5_TestingCapacityLimit(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	// Create scenario: 7 active, 4 testing (after gradual removal), many candidates
	activeMonitors := make([]evaluatedMonitor, 7)
	for i := 0; i < 7; i++ {
		activeMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 1),
				ServerStatus: ntpdb.ServerScoresStatusActive,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				IsHealthy:    true,
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	// 4 testing monitors (after 1 was removed via gradual removal)
	testingMonitors := make([]evaluatedMonitor, 4)
	for i := 0; i < 4; i++ {
		testingMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 10),
				ServerStatus: ntpdb.ServerScoresStatusTesting,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				IsHealthy:    true,
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	// 5 candidates available for promotion
	candidateMonitors := make([]evaluatedMonitor, 5)
	for i := 0; i < 5; i++ {
		candidateMonitors[i] = evaluatedMonitor{
			monitor: monitorCandidate{
				ID:           int64(i + 20),
				ServerStatus: ntpdb.ServerScoresStatusCandidate,
				GlobalStatus: ntpdb.MonitorsStatusActive,
				IsHealthy:    true,
				Count:        monitorsettings.HistoricalMinForTesting, // Ensure candidates meet minimum data points requirement
			},
			recommendedState: candidateIn,
			currentViolation: &constraintViolation{Type: violationNone},
		}
	}

	allMonitors := append(append(activeMonitors, testingMonitors...), candidateMonitors...)
	server := &serverInfo{ID: 1065}
	accountLimits := make(map[int64]*accountLimit)

	changes := s.applySelectionRules(ctx, allMonitors, server, accountLimits, s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, allMonitors))

	// Count changes by type
	candidatePromotions := 0
	testingDemotions := 0

	for _, change := range changes {
		t.Logf("Change: monitor %d from %s to %s, reason: %s",
			change.monitorID, change.fromStatus, change.toStatus, change.reason)

		if change.fromStatus == ntpdb.ServerScoresStatusCandidate && change.toStatus == ntpdb.ServerScoresStatusTesting {
			candidatePromotions++
		}
		if change.fromStatus == ntpdb.ServerScoresStatusTesting && change.toStatus == ntpdb.ServerScoresStatusCandidate {
			testingDemotions++
		}
	}

	// Expected behavior:
	// - Dynamic testing target = 5 base + 0 active gap = 5
	// - Current testing = 4, so capacity = 5 - 4 = 1
	// - Should promote exactly 1 candidate (not 2)
	// - Should not need Rule 2.5 (Testing Pool Management) demotions

	if candidatePromotions != 1 {
		t.Errorf("Expected 1 candidate promotion (testing capacity=1), got %d", candidatePromotions)
	}

	if testingDemotions > 0 {
		t.Errorf("Expected 0 testing demotions (Rule 2.5 Testing Pool Management shouldn't run), got %d", testingDemotions)
	}

	finalTestingCount := 4 + candidatePromotions - testingDemotions
	if finalTestingCount != 5 {
		t.Errorf("Final testing count should be exactly 5, got %d", finalTestingCount)
	}
}

// TestRule15_DemotesAfterRule2 checks that Rule 1.5 counts the rows Rule 2
// already demoted once and walks past them. Nine active rows, the last
// silent, target 7: Rule 2 demotes the silent row, and Rule 1.5 demotes the
// worst healthy row, leaving 7 active. Before the fix the silent row's
// demotion was counted against Rule 1.5 twice (in demotionsSoFar and as a
// reserved slot), and its window of the last rows held only the silent row,
// which it skips, so 8 stayed active.
func TestRule15_DemotesAfterRule2(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	tests := []struct {
		name string
		// blocked candidate rows with samples; 2 of them raise
		// activeRemovals from 2 to 3 (calculateChangeLimits)
		blocked        int
		activeRemovals int
	}{
		{name: "activeRemovals 2", blocked: 0, activeRemovals: 2},
		{name: "activeRemovals 3", blocked: 2, activeRemovals: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rows []evaluatedMonitor
			for i := 0; i < 8; i++ {
				rows = append(rows, evaluatedMonitor{
					monitor: monitorCandidate{
						ID:           int64(i + 1),
						ServerStatus: ntpdb.ServerScoresStatusActive,
						GlobalStatus: ntpdb.MonitorsStatusActive,
						Priority:     10 + i,
						IsHealthy:    true,
						HasMetrics:   true,
						Count:        100,
					},
					recommendedState: candidateIn,
					currentViolation: &constraintViolation{Type: violationNone},
				})
			}
			// The silent row sorts last, as GetMonitorPriority orders it
			rows = append(rows, evaluatedMonitor{
				monitor: monitorCandidate{
					ID:           9,
					ServerStatus: ntpdb.ServerScoresStatusActive,
					GlobalStatus: ntpdb.MonitorsStatusActive,
				},
				recommendedState: candidateOut,
				currentViolation: &constraintViolation{Type: violationNone},
			})
			for i := 0; i < tt.blocked; i++ {
				rows = append(rows, evaluatedMonitor{
					monitor: monitorCandidate{
						ID:           int64(20 + i),
						ServerStatus: ntpdb.ServerScoresStatusCandidate,
						GlobalStatus: ntpdb.MonitorsStatusPaused,
						IsHealthy:    true,
						HasMetrics:   true,
						Count:        100,
					},
					recommendedState: candidateBlock,
					currentViolation: &constraintViolation{Type: violationNone},
				})
			}

			if got := calculateChangeLimits(9, s.countBlocked(withSamples(rows))).activeRemovals; got != tt.activeRemovals {
				t.Fatalf("activeRemovals = %d, want %d", got, tt.activeRemovals)
			}

			changes := s.applySelectionRules(ctx, rows, &serverInfo{ID: 1982}, map[int64]*accountLimit{},
				s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, rows))
			for _, c := range changes {
				t.Logf("change: monitor %d %s -> %s (%s)", c.monitorID, c.fromStatus, c.toStatus, c.reason)
			}

			if n := countChanges(changes, ntpdb.ServerScoresStatusActive, ntpdb.ServerScoresStatusTesting, "gradual removal (health or constraints)"); n != 1 {
				t.Errorf("Rule 2 demotions = %d, want 1", n)
			}
			got := changedIDs(changes, ntpdb.ServerScoresStatusActive, ntpdb.ServerScoresStatusTesting)
			want := []int64{9, 8}
			if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
				t.Errorf("active -> testing = %v, want %v", got, want)
			}
			if n := countChanges(changes, ntpdb.ServerScoresStatusTesting, ntpdb.ServerScoresStatusActive, ""); n != 0 {
				t.Errorf("testing -> active = %d, want 0", n)
			}
		})
	}
}

// Rule 1's blocks don't use Rule 1.5's removal limit, as they don't use
// Rule 2's: blocked rows leave immediately, whatever the limit. Before,
// with 3 active rows of globally paused monitors the limit of 3 was used
// up by Rule 1, and the excess active rows stayed until the next review.
func TestRule15_DemotesAfterRule1Blocks(t *testing.T) {
	ctx := context.Background()
	s := &Selector{
		log: slog.Default(),
	}

	tests := []struct {
		name    string
		healthy int  // healthy active rows; 3 more are blocked
		silent  bool // one more active row without samples, for Rule 2
	}{
		// 8 active after Rule 1: Rule 1.5 demotes 1
		{name: "one excess", healthy: 8},
		// 9 active after Rule 1: Rule 1.5 demotes 2
		{name: "two excess", healthy: 9},
		// Rule 2 demotes the silent row, then Rule 1.5 1 more
		{name: "one excess after Rule 2", healthy: 8, silent: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rows []evaluatedMonitor
			for i := 0; i < tt.healthy; i++ {
				rows = append(rows, evaluatedMonitor{
					monitor: monitorCandidate{
						ID:           int64(i + 1),
						ServerStatus: ntpdb.ServerScoresStatusActive,
						GlobalStatus: ntpdb.MonitorsStatusActive,
						Priority:     10 + i,
						IsHealthy:    true,
						HasMetrics:   true,
						Count:        100,
					},
					recommendedState: candidateIn,
					currentViolation: &constraintViolation{Type: violationNone},
				})
			}
			if tt.silent {
				rows = append(rows, evaluatedMonitor{
					monitor: monitorCandidate{
						ID:           19,
						ServerStatus: ntpdb.ServerScoresStatusActive,
						GlobalStatus: ntpdb.MonitorsStatusActive,
					},
					recommendedState: candidateOut,
					currentViolation: &constraintViolation{Type: violationNone},
				})
			}
			// 3 blocked rows raise the removal limits to 3
			for i := 0; i < 3; i++ {
				rows = append(rows, evaluatedMonitor{
					monitor: monitorCandidate{
						ID:           int64(20 + i),
						ServerStatus: ntpdb.ServerScoresStatusActive,
						GlobalStatus: ntpdb.MonitorsStatusPaused,
						IsHealthy:    true,
						HasMetrics:   true,
						Count:        100,
					},
					recommendedState: candidateBlock,
					currentViolation: &constraintViolation{Type: violationNone},
				})
			}

			changes := s.applySelectionRules(ctx, rows, &serverInfo{ID: 1982}, map[int64]*accountLimit{},
				s.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, rows))
			for _, c := range changes {
				t.Logf("change: monitor %d %s -> %s (%s)", c.monitorID, c.fromStatus, c.toStatus, c.reason)
			}

			if n := countChanges(changes, ntpdb.ServerScoresStatusActive, ntpdb.ServerScoresStatusCandidate, ""); n != 3 {
				t.Errorf("Rule 1 blocks = %d, want 3", n)
			}
			active := 0
			for _, em := range rows {
				if em.monitor.ServerStatus == ntpdb.ServerScoresStatusActive {
					active++
				}
			}
			for _, c := range changes {
				if c.fromStatus == ntpdb.ServerScoresStatusActive {
					active--
				}
				if c.toStatus == ntpdb.ServerScoresStatusActive {
					active++
				}
			}
			if active != 7 {
				t.Errorf("active after the review = %d, want 7", active)
			}
		})
	}
}
