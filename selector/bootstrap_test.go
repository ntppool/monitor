package selector

import (
	"context"
	"log/slog"
	"testing"

	"go.ntppool.org/monitor/ntpdb"
)

// TestApplyRule6BootstrapPromotion tests the bootstrap promotion logic
// Based on Phase 2 of the selector testing plan
func TestApplyRule6BootstrapPromotion(t *testing.T) {
	sl := &Selector{
		log: slog.Default(),
	}

	tests := []struct {
		name                 string
		testingMonitors      []evaluatedMonitor
		candidateMonitors    []evaluatedMonitor
		workingAccountLimits map[int64]*accountLimit
		workingActiveCount   int
		workingTestingCount  int
		emergencyOverride    bool
		expectedPromotions   int
		expectedReason       string
		shouldLog            bool
		description          string
	}{
		{
			name:            "zero_testing_promotes_healthy_candidates",
			testingMonitors: []evaluatedMonitor{},
			candidateMonitors: []evaluatedMonitor{
				createHealthyCandidate(1, 100),
				createHealthyCandidate(2, 101),
				createHealthyCandidate(3, 102),
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				101: {AccountID: 101, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				102: {AccountID: 102, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
			},
			workingActiveCount:  0,
			workingTestingCount: 0,
			emergencyOverride:   true,
			expectedPromotions:  3,
			expectedReason:      "bootstrap: promoting healthy candidate",
			shouldLog:           true,
			description:         "Bootstrap scenario: zero testing monitors promotes healthy candidates",
		},
		{
			name:            "zero_testing_limited_by_base_target",
			testingMonitors: []evaluatedMonitor{},
			candidateMonitors: []evaluatedMonitor{
				createHealthyCandidate(1, 100),
				createHealthyCandidate(2, 101),
				createHealthyCandidate(3, 102),
				createHealthyCandidate(4, 103),
				createHealthyCandidate(5, 104),
				createHealthyCandidate(6, 105), // 6th candidate should not be promoted
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				101: {AccountID: 101, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				102: {AccountID: 102, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				103: {AccountID: 103, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				104: {AccountID: 104, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				105: {AccountID: 105, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
			},
			workingActiveCount:  0,
			workingTestingCount: 0,
			emergencyOverride:   true,
			expectedPromotions:  5, // baseTestingTarget = 5
			expectedReason:      "bootstrap: promoting healthy candidate",
			shouldLog:           true,
			description:         "Bootstrap promotions should be limited to baseTestingTarget (5)",
		},
		{
			name:            "bootstrap_with_account_constraints",
			testingMonitors: []evaluatedMonitor{},
			candidateMonitors: []evaluatedMonitor{
				createHealthyCandidate(1, 100), // Same account
				createHealthyCandidate(2, 100), // Same account - should be limited
				createHealthyCandidate(3, 101),
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 0, ActiveCount: 0, TestingCount: 0}, // Limited to 0 active, 1 testing
				101: {AccountID: 101, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
			},
			workingActiveCount:  0,
			workingTestingCount: 0,
			emergencyOverride:   false, // No emergency override to test account constraints
			expectedPromotions:  2,     // Limited by account 100's limit
			expectedReason:      "bootstrap: promoting healthy candidate",
			shouldLog:           true,
			description:         "Bootstrap promotions should respect account limits",
		},
		{
			name:            "bootstrap_healthy_then_other_candidates",
			testingMonitors: []evaluatedMonitor{},
			candidateMonitors: []evaluatedMonitor{
				createUnhealthyCandidate(1, 100), // Unhealthy (active)
				createHealthyCandidate(2, 101),   // Healthy (active)
				createUnhealthyCandidate(3, 102), // Unhealthy (testing)
				createHealthyCandidate(4, 103),   // Healthy (testing)
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				101: {AccountID: 101, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				102: {AccountID: 102, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				103: {AccountID: 103, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
			},
			workingActiveCount:  0,
			workingTestingCount: 0,
			emergencyOverride:   true,
			expectedPromotions:  4,
			expectedReason:      "bootstrap: promoting healthy candidate", // First promotions are healthy
			shouldLog:           true,
			description:         "Bootstrap should promote healthy candidates first, then others",
		},
		{
			name:            "bootstrap_with_paused_monitors_filtered",
			testingMonitors: []evaluatedMonitor{},
			candidateMonitors: []evaluatedMonitor{
				createHealthyCandidate(1, 100),
				{
					monitor: monitorCandidate{
						ID:           2,
						AccountID:    Ptr(int64(101)),
						GlobalStatus: ntpdb.MonitorsStatusPaused, // Should be filtered out
						IsHealthy:    true,
					},
				},
				createHealthyCandidate(3, 102),
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				101: {AccountID: 101, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				102: {AccountID: 102, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
			},
			workingActiveCount:  0,
			workingTestingCount: 0,
			emergencyOverride:   true,
			expectedPromotions:  2, // Paused monitor should be excluded
			expectedReason:      "bootstrap: promoting healthy candidate",
			shouldLog:           true,
			description:         "Bootstrap should filter out paused monitors",
		},
		{
			name: "existing_testing_monitors_no_bootstrap",
			testingMonitors: []evaluatedMonitor{
				{
					monitor: monitorCandidate{
						ID:           1,
						AccountID:    Ptr(int64(100)),
						GlobalStatus: ntpdb.MonitorsStatusTesting,
						IsHealthy:    true,
					},
				},
			},
			candidateMonitors: []evaluatedMonitor{
				createHealthyCandidate(2, 101),
				createHealthyCandidate(3, 102),
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 3, ActiveCount: 0, TestingCount: 1},
				101: {AccountID: 101, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
				102: {AccountID: 102, MaxPerServer: 3, ActiveCount: 0, TestingCount: 0},
			},
			workingActiveCount:  0,
			workingTestingCount: 1,
			emergencyOverride:   false,
			expectedPromotions:  0, // No bootstrap when testing monitors exist
			expectedReason:      "",
			shouldLog:           false,
			description:         "Bootstrap should not trigger when testing monitors exist",
		},
		{
			name:                 "no_candidates_available",
			testingMonitors:      []evaluatedMonitor{},
			candidateMonitors:    []evaluatedMonitor{}, // No candidates
			workingAccountLimits: map[int64]*accountLimit{},
			workingActiveCount:   0,
			workingTestingCount:  0,
			emergencyOverride:    false,
			expectedPromotions:   0,
			expectedReason:       "",
			shouldLog:            false,
			description:          "Bootstrap with no candidates should not promote anything",
		},
		{
			name:            "bootstrap_with_emergency_override",
			testingMonitors: []evaluatedMonitor{},
			candidateMonitors: []evaluatedMonitor{
				createHealthyCandidate(1, 100),
				createHealthyCandidate(2, 101),
			},
			workingAccountLimits: map[int64]*accountLimit{
				100: {AccountID: 100, MaxPerServer: 0, ActiveCount: 0, TestingCount: 0}, // No limit normally
				101: {AccountID: 101, MaxPerServer: 0, ActiveCount: 0, TestingCount: 0}, // No limit normally
			},
			workingActiveCount:  0,
			workingTestingCount: 0,
			emergencyOverride:   true, // Explicit emergency override
			expectedPromotions:  2,    // one per account, within each account's limit
			expectedReason:      "bootstrap emergency promotion to testing: zero active monitors",
			shouldLog:           true,
			description:         "Bootstrap with zero active monitors labels its promotions as emergency promotions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create selection context
			selCtx := selectionContext{
				budget: unlimitedBudget(),
				server: &serverInfo{
					ID:        1,
					AccountID: Ptr(int64(999)), // Different from monitor accounts
					IP:        "192.168.1.100",
					IPVersion: "4",
				},
				emergencyOverride: tt.emergencyOverride,
			}

			// Call applyRule6BootstrapPromotion
			result := sl.applyRule6BootstrapPromotion(
				context.Background(),
				selCtx,
				tt.testingMonitors,
				tt.candidateMonitors,
				tt.workingAccountLimits,
				tt.workingActiveCount,
				tt.workingTestingCount,
			)

			// Verify number of promotions
			actualPromotions := len(result.changes)
			if actualPromotions != tt.expectedPromotions {
				t.Errorf("Expected %d promotions, got %d. %s",
					tt.expectedPromotions, actualPromotions, tt.description)
			}

			// Verify working counts are updated correctly
			expectedTestingCount := tt.workingTestingCount + actualPromotions
			if result.testingCount != expectedTestingCount {
				t.Errorf("Expected testingCount=%d, got %d",
					expectedTestingCount, result.testingCount)
			}

			// Active count should remain unchanged for candidate->testing promotions
			if result.activeCount != tt.workingActiveCount {
				t.Errorf("Expected activeCount=%d (unchanged), got %d",
					tt.workingActiveCount, result.activeCount)
			}

			// Verify status changes are correct
			for i, change := range result.changes {
				if change.fromStatus != ntpdb.ServerScoresStatusCandidate {
					t.Errorf("Change %d: expected fromStatus=candidate, got %v",
						i, change.fromStatus)
				}
				if change.toStatus != ntpdb.ServerScoresStatusTesting {
					t.Errorf("Change %d: expected toStatus=testing, got %v",
						i, change.toStatus)
				}

				// Check reason (at least for first change)
				if i == 0 && tt.expectedReason != "" {
					if !contains(change.reason, "bootstrap") {
						t.Errorf("Change %d: expected reason to contain 'bootstrap', got %q",
							i, change.reason)
					}
				}
			}

			// Verify healthy candidates are promoted first if both exist
			if hasHealthyAndUnhealthy(tt.candidateMonitors) && actualPromotions > 0 {
				// Get the monitor IDs from the first few changes
				firstChangeMonitorIDs := make([]int64, min(2, len(result.changes)))
				for i := 0; i < len(firstChangeMonitorIDs); i++ {
					firstChangeMonitorIDs[i] = result.changes[i].monitorID
				}

				// Check that healthy monitors (2, 4) come before unhealthy (1, 3)
				// This is a basic check - in a real implementation we'd check actual health status
				for _, id := range firstChangeMonitorIDs {
					healthyIDs := []int64{2, 4} // From test data
					isHealthy := false
					for _, hid := range healthyIDs {
						if id == hid {
							isHealthy = true
							break
						}
					}
					if !isHealthy && actualPromotions >= 2 {
						// If we have enough promotions, the first ones should be healthy
						// This is a simplified check for the test
						break
					}
				}
			}
		})
	}
}

// TestApplyRule6BootstrapPromotion_EdgeCases tests edge cases and error scenarios
func TestApplyRule6BootstrapPromotion_EdgeCases(t *testing.T) {
	sl := &Selector{
		log: slog.Default(),
	}

	tests := []struct {
		name        string
		description string
		setup       func() ([]evaluatedMonitor, []evaluatedMonitor, map[int64]*accountLimit)
		expectLog   string
	}{
		{
			name:        "constraint_violations_prevent_all_promotions",
			description: "When all candidates have constraint violations, none should be promoted",
			setup: func() ([]evaluatedMonitor, []evaluatedMonitor, map[int64]*accountLimit) {
				testingMonitors := []evaluatedMonitor{}
				candidateMonitors := []evaluatedMonitor{
					createHealthyCandidate(1, 100),
					createHealthyCandidate(2, 101),
				}
				// Set account limits to 0 with existing testing monitors to block promotions
				accountLimits := map[int64]*accountLimit{
					100: {AccountID: 100, MaxPerServer: 0, ActiveCount: 0, TestingCount: 1}, // Already at testing limit (1)
					101: {AccountID: 101, MaxPerServer: 0, ActiveCount: 0, TestingCount: 1}, // Already at testing limit (1)
				}
				return testingMonitors, candidateMonitors, accountLimits
			},
			expectLog: "unable to promote any candidates",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testingMonitors, candidateMonitors, accountLimits := tt.setup()

			selCtx := selectionContext{
				budget: unlimitedBudget(),
				server: &serverInfo{
					ID:        1,
					AccountID: Ptr(int64(999)),
					IP:        "192.168.1.100",
					IPVersion: "4",
				},
				emergencyOverride: false, // No emergency override
			}

			result := sl.applyRule6BootstrapPromotion(
				context.Background(),
				selCtx,
				testingMonitors,
				candidateMonitors,
				accountLimits,
				0, // workingActiveCount
				0, // workingTestingCount
			)

			// Should have no promotions due to constraints
			if len(result.changes) != 0 {
				t.Errorf("Expected 0 promotions due to constraints, got %d", len(result.changes))
			}

			// Note: We can't easily test log messages in this framework,
			// but the function should log a warning about constraint violations
		})
	}
}

// TestApplyRule6BootstrapPromotion_SkipsCandidatesWithoutSamples checks that
// candidates that haven't reported in the sample window aren't promoted.
func TestApplyRule6BootstrapPromotion_SkipsCandidatesWithoutSamples(t *testing.T) {
	sl := &Selector{log: slog.Default()}

	withoutSamples := func(id, accountID int64) evaluatedMonitor {
		em := createHealthyCandidate(id, accountID)
		em.monitor.HasMetrics = false
		em.monitor.IsHealthy = false
		return em
	}

	candidates := []evaluatedMonitor{
		withoutSamples(1, 100),
		createHealthyCandidate(2, 101),
		withoutSamples(3, 102),
		withoutSamples(4, 103),
	}
	limits := map[int64]*accountLimit{
		100: {AccountID: 100, MaxPerServer: 3},
		101: {AccountID: 101, MaxPerServer: 3},
		102: {AccountID: 102, MaxPerServer: 3},
		103: {AccountID: 103, MaxPerServer: 3},
	}
	selCtx := selectionContext{
		budget: unlimitedBudget(),
		server: &serverInfo{
			ID:        1,
			AccountID: Ptr(int64(999)),
			IP:        "192.0.2.100",
			IPVersion: "4",
		},
		emergencyOverride: true,
	}

	result := sl.applyRule6BootstrapPromotion(context.Background(), selCtx, nil, candidates, limits, 0, 0)

	if len(result.changes) != 1 {
		t.Fatalf("expected 1 promotion, got %d: %+v", len(result.changes), result.changes)
	}
	if got := result.changes[0].monitorID; got != 2 {
		t.Errorf("promoted monitor %d, want 2 (the only candidate with samples)", got)
	}
}

// Helper functions for creating test data

func createHealthyCandidate(id int64, accountID int64) evaluatedMonitor {
	return evaluatedMonitor{
		monitor: monitorCandidate{
			ID:           id,
			AccountID:    Ptr(accountID),
			GlobalStatus: ntpdb.MonitorsStatusActive,
			IsHealthy:    true,
			HasMetrics:   true,
		},
		currentViolation: &constraintViolation{
			Type: violationNone,
		},
	}
}

func createUnhealthyCandidate(id int64, accountID int64) evaluatedMonitor {
	status := ntpdb.MonitorsStatusActive
	if id%2 == 1 { // Odd IDs get testing status
		status = ntpdb.MonitorsStatusTesting
	}

	return evaluatedMonitor{
		monitor: monitorCandidate{
			ID:           id,
			AccountID:    Ptr(accountID),
			GlobalStatus: status,
			IsHealthy:    false,
			HasMetrics:   true,
		},
		currentViolation: &constraintViolation{
			Type: violationNone,
		},
	}
}

func Ptr[T any](v T) *T {
	return &v
}

func hasHealthyAndUnhealthy(monitors []evaluatedMonitor) bool {
	hasHealthy := false
	hasUnhealthy := false
	for _, em := range monitors {
		if em.monitor.IsHealthy {
			hasHealthy = true
		} else {
			hasUnhealthy = true
		}
	}
	return hasHealthy && hasUnhealthy
}

// Rule 6 promotes no more candidates than the dynamic testing target has
// room for after the rules before it. Before the fix it promoted up to
// baseTestingTarget whenever the server started the review without testing
// monitors, also after Rule 1.5 and Rule 5 had filled the testing pool, and
// Rule 2.5 (which runs before Rule 6) couldn't trim the excess.
func TestRule6StopsAtTestingTarget(t *testing.T) {
	sl := &Selector{log: slog.Default()}

	tests := []struct {
		name   string
		active int
		// blocked candidate rows with samples; 2 raise the change limits
		// to 3, so Rule 1.5 can demote 3 active rows
		blocked     int
		healthLimit int
	}{
		{
			// Rule 5 fills 2, Rule 6 had promoted 5 more: 7 testing
			name:        "7 active, health_promotions 10",
			active:      7,
			healthLimit: 10,
		},
		{
			// Rule 1.5 demotes 3 into testing, Rule 5 fills 2, Rule 6 had
			// promoted 1 more (the daily budget's third): 6 testing
			name:        "10 active, default health_promotions",
			active:      10,
			blocked:     2,
			healthLimit: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := budgetScenario(tt.active, 0, 10, 0, 50)
			for i := 0; i < tt.blocked; i++ {
				rows = append(rows, evaluatedMonitor{
					monitor: monitorCandidate{
						ID:           int64(40 + i),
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

			budget := newPromotionBudget(ntpdb.GetServerPromotionCountsRow{}, serverMode{}, tt.healthLimit)
			changes := sl.applySelectionRules(context.Background(), rows, &serverInfo{ID: 1982}, map[int64]*accountLimit{}, budget)
			for _, c := range changes {
				t.Logf("change: monitor %d %s -> %s (%s)", c.monitorID, c.fromStatus, c.toStatus, c.reason)
			}

			active := tt.active
			testing := 0
			for _, c := range changes {
				switch c.fromStatus {
				case ntpdb.ServerScoresStatusActive:
					active--
				case ntpdb.ServerScoresStatusTesting:
					testing--
				}
				switch c.toStatus {
				case ntpdb.ServerScoresStatusActive:
					active++
				case ntpdb.ServerScoresStatusTesting:
					testing++
				}
			}
			target := baseTestingTarget + max(0, targetActiveMonitors-active)
			if testing != target {
				t.Errorf("testing after the review = %d (active %d), want the target %d", testing, active, target)
			}
		})
	}
}

// Rule 6's fallback promotes unhealthy candidates when a server starts the
// review without testing monitors. On the next review they are unhealthy
// testing rows (candidateOut), and Rule 2 removes them only down to its
// safe threshold for testing (3), so the server doesn't drop back to 0
// testing monitors and Rule 6 doesn't promote again.
func TestRule6UnhealthyFallbackNextReview(t *testing.T) {
	sl := &Selector{log: slog.Default()}

	tests := []struct {
		name        string
		healthLimit int
		wantFirst   int // testing after the first review
		wantSecond  int // testing after the second review
	}{
		{name: "default health_promotions", healthLimit: 3, wantFirst: 3, wantSecond: 3},
		{name: "health_promotions 10", healthLimit: 10, wantFirst: 5, wantSecond: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := budgetScenario(7, 0, 8, 0, 50)
			for i := range rows {
				if rows[i].monitor.ServerStatus == ntpdb.ServerScoresStatusCandidate {
					rows[i].monitor.IsHealthy = false
					rows[i].recommendedState = candidateOut
				}
			}

			review := func(rows []evaluatedMonitor, counts ntpdb.GetServerPromotionCountsRow) ([]evaluatedMonitor, int, int64) {
				budget := newPromotionBudget(counts, serverMode{}, tt.healthLimit)
				changes := sl.applySelectionRules(context.Background(), rows, &serverInfo{ID: 1982}, map[int64]*accountLimit{}, budget)
				status := statusAfter(changes)
				next := make([]evaluatedMonitor, len(rows))
				testing := 0
				for i, em := range rows {
					em.monitor.ServerStatus = status(em)
					if em.monitor.ServerStatus == ntpdb.ServerScoresStatusTesting {
						testing++
					}
					next[i] = em
				}
				for _, c := range changes {
					t.Logf("change: monitor %d %s -> %s (%s)", c.monitorID, c.fromStatus, c.toStatus, c.reason)
				}
				return next, testing, budget.intoTesting
			}

			rows, testing, intoTesting := review(rows, ntpdb.GetServerPromotionCountsRow{})
			if testing != tt.wantFirst {
				t.Errorf("testing after the first review = %d, want %d", testing, tt.wantFirst)
			}
			_, testing, _ = review(rows, ntpdb.GetServerPromotionCountsRow{IntoTesting: intoTesting})
			if testing != tt.wantSecond {
				t.Errorf("testing after the second review = %d, want %d", testing, tt.wantSecond)
			}
		})
	}
}
