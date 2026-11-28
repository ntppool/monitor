//go:build integration
// +build integration

package selector

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"go.ntppool.org/common/database"
	"go.ntppool.org/monitor/ntpdb"
	"go.ntppool.org/monitor/testutil"
)

// Test helpers for integration tests

func createTestServer(t *testing.T, db *pgxpool.Pool, serverID int64, ip, ipVersion string, accountID *int64) {
	query := `INSERT INTO servers (id, ip, ip_version, account_id) VALUES ($1, $2, $3, $4)`

	var accID pgtype.Int8
	if accountID != nil {
		accID = pgtype.Int8{Int64: *accountID, Valid: true}
	}

	_, err := db.Exec(context.Background(), query, serverID, ip, ipVersion, accID)
	if err != nil {
		t.Fatalf("Failed to create test server: %v", err)
	}
}

func createTestMonitor(t *testing.T, db *pgxpool.Pool, monitorID int64, status string, ip string, accountID *int64) {
	query := `INSERT INTO monitors (id, status, ip, account_id) VALUES ($1, $2, $3, $4)`

	var accID pgtype.Int8
	if accountID != nil {
		accID = pgtype.Int8{Int64: *accountID, Valid: true}
	}

	_, err := db.Exec(context.Background(), query, monitorID, status, ip, accID)
	if err != nil {
		t.Fatalf("Failed to create test monitor: %v", err)
	}
}

func createTestServerScore(t *testing.T, db *pgxpool.Pool, serverID, monitorID int64, status string, score float64) {
	query := `INSERT INTO server_scores (server_id, monitor_id, status, score_raw, created_on) VALUES ($1, $2, $3, $4, NOW())`
	_, err := db.Exec(context.Background(), query, serverID, monitorID, status, score)
	if err != nil {
		t.Fatalf("Failed to create test server score: %v", err)
	}
}

func createTestLogScore(t *testing.T, db *pgxpool.Pool, serverID, monitorID int64, score, offset float64, rtt *int32, ts time.Time) {
	query := `INSERT INTO log_scores (server_id, monitor_id, ts, score, offset, rtt) VALUES ($1, $2, $3, $4, $5, $6)`

	var rttVal pgtype.Int4
	if rtt != nil {
		rttVal = pgtype.Int4{Int32: *rtt, Valid: true}
	}

	_, err := db.Exec(context.Background(), query, serverID, monitorID, ts, score, offset, rttVal)
	if err != nil {
		t.Fatalf("Failed to create test log score: %v", err)
	}
}

// cleanupReviewServer deletes a server, its monitors and accounts, and
// their rows, for tests that use ids outside CleanupTestData's range.
func cleanupReviewServer(t *testing.T, tdb *testutil.TestDB, serverID int64, monitorIDs, accountIDs []int64) {
	t.Helper()
	stmts := []struct {
		q   string
		arg any
	}{
		{"DELETE FROM log_scores WHERE server_id = $1", serverID},
		{"DELETE FROM server_scores WHERE server_id = $1", serverID},
		{"DELETE FROM server_scores_status_log WHERE server_id = $1", serverID},
		{"DELETE FROM servers WHERE id = $1", serverID},
		{"DELETE FROM monitors WHERE id = ANY($1)", monitorIDs},
		{"DELETE FROM accounts WHERE id = ANY($1)", accountIDs},
	}
	for _, st := range stmts {
		if _, err := tdb.Exec(tdb.Context(), st.q, st.arg); err != nil {
			t.Logf("cleanup %q: %v", st.q, err)
		}
	}
}

// newTestSelector returns a selector without a settings watcher.
func newTestSelector(t *testing.T, tdb *testutil.TestDB) *Selector {
	t.Helper()
	return &Selector{ctx: tdb.Context(), log: testutil.NewTestLogger(t).Logger()}
}

// reviewServer runs one review of the server in a transaction.
func reviewServer(t *testing.T, tdb *testutil.TestDB, serverID int64) reviewOutcome {
	t.Helper()
	return reviewServerWith(t, tdb, newTestSelector(t, tdb), serverID)
}

// reviewServerWith runs one review of the server with sl in a transaction.
func reviewServerWith(t *testing.T, tdb *testutil.TestDB, sl *Selector, serverID int64) reviewOutcome {
	t.Helper()
	var outcome reviewOutcome
	err := database.WithTransaction(tdb.Context(), tdb.Queries(), func(ctx context.Context, tx ntpdb.QuerierTx) error {
		var err error
		outcome, err = sl.processServer(ctx, tx, serverID)
		return err
	})
	if err != nil {
		t.Fatalf("processServer: %v", err)
	}
	return outcome
}

// assertServerStatuses checks the server_scores status of each monitor.
func assertServerStatuses(t *testing.T, tdb *testutil.TestDB, serverID int64, want map[int64]ntpdb.ServerScoresStatus) {
	t.Helper()
	for id, wantStatus := range want {
		row, err := tdb.Queries().GetServerScore(tdb.Context(), ntpdb.GetServerScoreParams{ServerID: serverID, MonitorID: id})
		if err != nil {
			t.Fatalf("read status of monitor %d: %v", id, err)
		}
		if row.Status != wantStatus {
			t.Errorf("monitor %d status = %q, want %q", id, row.Status, wantStatus)
		}
	}
}

func int32Ptr(v int32) *int32 {
	return &v
}

// int64Ptr is defined in helpers_test.go

func TestSelectorIntegration_CompleteFlow(t *testing.T) {
	t.Skip("Integration tests require database setup")

	// This test would require a test database setup
	// The actual test implementation would go here
}

func TestSelectorIntegration_ConstraintViolations(t *testing.T) {
	t.Skip("Integration tests require database setup")

	// Test constraint violation detection and tracking
}

func TestSelectorIntegration_GrandfatheredConstraints(t *testing.T) {
	t.Skip("Integration tests require database setup")

	// Test grandfathering logic for existing violations
}

func TestSelectorIntegration_LoadBalancing(t *testing.T) {
	t.Skip("Integration tests require database setup")

	// Test that monitors are distributed evenly across servers
}

func TestSelectorIntegration_EmergencyRecoveryScenarios(t *testing.T) {
	t.Skip("Integration tests require database setup - run with -tags=integration")

	// These tests would require actual database setup using test-db.sh
	// They test emergency override behavior in realistic constraint scenarios

	testCases := []struct {
		name        string
		description string
		setupFunc   func(t *testing.T, db *pgxpool.Pool)
		expectFunc  func(t *testing.T, changes []statusChange)
	}{
		{
			name:        "zero_active_all_candidates_have_account_limits",
			description: "Emergency recovery when all candidates exceed account limits",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create server with account 1
				createTestServer(t, db, 1, "192.168.1.1", "v4", int64Ptr(1))

				// Create monitors from account 2 (different from server)
				createTestMonitor(t, db, 1, "active", "10.0.0.1", int64Ptr(2))
				createTestMonitor(t, db, 2, "active", "10.0.0.2", int64Ptr(2))
				createTestMonitor(t, db, 3, "active", "10.0.0.3", int64Ptr(2))

				// Create candidates from same account 2 (would normally violate account limits)
				createTestMonitor(t, db, 4, "active", "10.0.0.4", int64Ptr(2))
				createTestMonitor(t, db, 5, "active", "10.0.0.5", int64Ptr(2))

				// Set account limits: max 2 per server for account 2
				// This would normally prevent promotion of monitors 4,5 since we already have 3 testing

				// Create server_scores for existing monitors (all as candidate to simulate zero active)
				createTestServerScore(t, db, 1, 1, "candidate", 100.0)
				createTestServerScore(t, db, 1, 2, "candidate", 95.0)
				createTestServerScore(t, db, 1, 3, "candidate", 90.0)
				createTestServerScore(t, db, 1, 4, "candidate", 85.0)
				createTestServerScore(t, db, 1, 5, "candidate", 80.0)
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				// Should promote candidates despite account limit violations due to emergency override
				promotionCount := 0
				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						promotionCount++
						// Verify emergency reason is used
						if !containsString(change.reason, "emergency promotion") {
							t.Errorf("Expected emergency promotion reason, got: %s", change.reason)
						}
					}
				}
				if promotionCount == 0 {
					t.Error("Expected at least one promotion due to emergency override")
				}
			},
		},
		{
			name:        "zero_active_all_candidates_have_network_conflicts",
			description: "Emergency recovery when all candidates have network diversity violations",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create server
				createTestServer(t, db, 1, "10.0.0.1", "v4", int64Ptr(1))

				// Create monitors from different accounts to avoid account conflicts
				createTestMonitor(t, db, 1, "active", "192.168.1.10", int64Ptr(1))
				createTestMonitor(t, db, 2, "active", "192.168.1.20", int64Ptr(2)) // Same /24 subnet
				createTestMonitor(t, db, 3, "active", "192.168.1.30", int64Ptr(3)) // Same /24 subnet

				// Create candidates that would have network diversity violations
				createTestMonitor(t, db, 4, "active", "192.168.1.40", int64Ptr(4)) // Same /24 subnet
				createTestMonitor(t, db, 5, "active", "192.168.1.50", int64Ptr(5)) // Same /24 subnet

				// All as candidates to simulate zero active monitors
				createTestServerScore(t, db, 1, 1, "candidate", 100.0)
				createTestServerScore(t, db, 1, 2, "testing", 95.0) // Testing status to create network conflict
				createTestServerScore(t, db, 1, 3, "testing", 90.0) // Testing status to create network conflict
				createTestServerScore(t, db, 1, 4, "candidate", 85.0)
				createTestServerScore(t, db, 1, 5, "candidate", 80.0)
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				// Should promote candidates despite network conflicts due to emergency override
				promotionCount := 0
				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						promotionCount++
						if !containsString(change.reason, "emergency promotion") {
							t.Errorf("Expected emergency promotion reason, got: %s", change.reason)
						}
					}
				}
				if promotionCount == 0 {
					t.Error("Expected at least one promotion due to emergency override")
				}
			},
		},
		{
			name:        "bootstrap_emergency_with_constraints",
			description: "Bootstrap scenario with emergency override when no testing monitors exist",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create server
				createTestServer(t, db, 1, "10.0.0.1", "v4", int64Ptr(1))

				// Create candidates that would normally have constraint violations
				createTestMonitor(t, db, 1, "active", "192.168.1.10", int64Ptr(1)) // Same account as server
				createTestMonitor(t, db, 2, "active", "192.168.1.20", int64Ptr(1)) // Same account as server
				createTestMonitor(t, db, 3, "active", "192.168.1.30", int64Ptr(1)) // Same account as server

				// All monitors are candidates (no active, no testing = bootstrap + emergency)
				createTestServerScore(t, db, 1, 1, "candidate", 100.0)
				createTestServerScore(t, db, 1, 2, "candidate", 95.0)
				createTestServerScore(t, db, 1, 3, "candidate", 90.0)
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				// Should promote candidates for bootstrap despite constraint violations
				promotionCount := 0
				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						promotionCount++
						if !containsString(change.reason, "bootstrap emergency promotion") {
							t.Errorf("Expected bootstrap emergency promotion reason, got: %s", change.reason)
						}
					}
				}
				if promotionCount == 0 {
					t.Error("Expected at least one bootstrap promotion due to emergency override")
				}
			},
		},
		{
			name:        "normal_operations_respect_constraints",
			description: "Verify normal operations still respect constraints when not in emergency",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create server with account 1
				createTestServer(t, db, 1, "192.168.1.1", "v4", int64Ptr(1))

				// Create some active monitors (non-emergency scenario)
				createTestMonitor(t, db, 1, "active", "10.0.0.1", int64Ptr(2))
				createTestMonitor(t, db, 2, "active", "10.0.0.2", int64Ptr(3))

				// Create candidates that would violate account limits
				createTestMonitor(t, db, 3, "active", "10.0.0.3", int64Ptr(2))
				createTestMonitor(t, db, 4, "active", "10.0.0.4", int64Ptr(2))

				// Some active monitors, some candidates
				createTestServerScore(t, db, 1, 1, "active", 100.0)
				createTestServerScore(t, db, 1, 2, "active", 95.0)
				createTestServerScore(t, db, 1, 3, "candidate", 90.0)
				createTestServerScore(t, db, 1, 4, "candidate", 85.0)

				// Set strict account limits for account 2
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				// Should NOT promote candidates that violate constraints (no emergency)
				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						if containsString(change.reason, "emergency") {
							t.Errorf("Should not use emergency promotion in non-emergency scenario: %s", change.reason)
						}
					}
				}
			},
		},
		{
			name:        "emergency_still_requires_global_status",
			description: "Emergency override still requires monitors to be globally active/testing",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create server
				createTestServer(t, db, 1, "10.0.0.1", "v4", int64Ptr(1))

				// Create monitors with pending/paused global status
				createTestMonitor(t, db, 1, "pending", "192.168.1.10", int64Ptr(2))
				createTestMonitor(t, db, 2, "paused", "192.168.1.20", int64Ptr(3))
				createTestMonitor(t, db, 3, "active", "192.168.1.30", int64Ptr(4)) // Only this one is eligible

				// All as candidates to simulate zero active monitors
				createTestServerScore(t, db, 1, 1, "candidate", 100.0)
				createTestServerScore(t, db, 1, 2, "candidate", 95.0)
				createTestServerScore(t, db, 1, 3, "candidate", 90.0)
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				// Should only promote the globally active monitor, not pending/paused ones
				promotionCount := 0
				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						promotionCount++
						// Only monitor 3 should be promoted
						if change.monitorID != 3 {
							t.Errorf("Only globally active monitor should be promoted, got monitor ID: %d", change.monitorID)
						}
					}
				}
				if promotionCount != 1 {
					t.Errorf("Expected exactly 1 promotion, got: %d", promotionCount)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// This test setup would require database connection
			// In actual implementation:
			// 1. Setup test database using test-db.sh
			// 2. Run tc.setupFunc to create test data
			// 3. Create selector and run ProcessStatusChanges
			// 4. Run tc.expectFunc to verify results

			t.Logf("Test case: %s", tc.description)
			t.Skip("Requires integration test database setup")
		})
	}
}

// TestPromotionHelperIntegration tests the refactored promotion helpers in realistic scenarios
func TestPromotionHelperIntegration(t *testing.T) {
	testCases := []struct {
		name        string
		description string
		setupFunc   func(t *testing.T, db *pgxpool.Pool)
		expectFunc  func(t *testing.T, changes []statusChange)
	}{
		{
			name:        "multiple_promotion_paths",
			description: "Tests that promotion helpers work correctly with multiple candidate groups",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create test server
				createTestServer(t, db, 1, "192.168.1.1", "4", int64Ptr(100))

				// Create globally active and testing monitors with different accounts
				createTestMonitor(t, db, 1, "active", "10.0.1.1", int64Ptr(200))  // Globally active
				createTestMonitor(t, db, 2, "testing", "10.0.1.2", int64Ptr(201)) // Globally testing
				createTestMonitor(t, db, 3, "active", "10.0.1.3", int64Ptr(202))  // Globally active

				// All as candidates for promotion
				createTestServerScore(t, db, 1, 1, "candidate", 95.0)
				createTestServerScore(t, db, 1, 2, "candidate", 90.0)
				createTestServerScore(t, db, 1, 3, "candidate", 85.0)
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				promotions := 0
				activePromotions := 0
				testingPromotions := 0

				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						promotions++
						// Check that globally active monitors are promoted first
						if change.monitorID == 1 || change.monitorID == 3 {
							activePromotions++
						} else if change.monitorID == 2 {
							testingPromotions++
						}

						// Verify emergency reason handling
						if containsString(change.reason, "emergency") {
							t.Errorf("Should not use emergency promotion in normal scenario: %s", change.reason)
						}
					}
				}

				// Should have promotions from candidate groups
				if promotions == 0 {
					t.Error("Expected candidate promotions, got none")
				}

				// Globally active monitors should be preferred over testing
				if activePromotions > 0 && testingPromotions > 0 && activePromotions <= testingPromotions {
					t.Error("Expected globally active monitors to be promoted before testing monitors")
				}
			},
		},
		{
			name:        "bootstrap_promotion_priority",
			description: "Tests that bootstrap promotions prioritize healthy candidates",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create test server
				createTestServer(t, db, 2, "192.168.2.1", "4", int64Ptr(300))

				// Create healthy and unhealthy monitors
				createTestMonitor(t, db, 10, "active", "10.0.2.1", int64Ptr(400))  // Healthy, globally active
				createTestMonitor(t, db, 11, "active", "10.0.2.2", int64Ptr(401))  // Unhealthy, globally active
				createTestMonitor(t, db, 12, "testing", "10.0.2.3", int64Ptr(402)) // Healthy, globally testing

				// All as candidates, simulate no testing monitors scenario
				createTestServerScore(t, db, 2, 10, "candidate", 95.0)
				createTestServerScore(t, db, 2, 11, "candidate", 90.0)
				createTestServerScore(t, db, 2, 12, "candidate", 85.0)

				// Add log scores to determine health status
				now := time.Now()
				createTestLogScore(t, db, 2, 10, 0.1, 0.05, int32Ptr(10), now.Add(-5*time.Minute)) // Healthy
				createTestLogScore(t, db, 2, 11, 1.0, 0.5, int32Ptr(100), now.Add(-5*time.Minute)) // Unhealthy
				createTestLogScore(t, db, 2, 12, 0.2, 0.1, int32Ptr(15), now.Add(-5*time.Minute))  // Healthy
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				bootstrapPromotions := 0
				healthyPromotions := 0

				for _, change := range changes {
					if change.toStatus == ntpdb.ServerScoresStatusTesting {
						bootstrapPromotions++

						// Check for bootstrap promotion reasons
						if containsString(change.reason, "bootstrap") {
							if containsString(change.reason, "healthy") {
								healthyPromotions++
							}
						}
					}
				}

				if bootstrapPromotions == 0 {
					t.Error("Expected bootstrap promotions in zero-testing scenario")
				}

				if healthyPromotions == 0 {
					t.Error("Expected at least one healthy candidate to be promoted first")
				}
			},
		},
		{
			name:        "working_count_accuracy",
			description: "Tests that working count tracking in promotion helpers is accurate",
			setupFunc: func(t *testing.T, db *pgxpool.Pool) {
				// Create test server
				createTestServer(t, db, 3, "192.168.3.1", "4", int64Ptr(500))

				// Create mix of active, testing, and candidate monitors
				createTestMonitor(t, db, 20, "active", "10.0.3.1", int64Ptr(600))
				createTestMonitor(t, db, 21, "active", "10.0.3.2", int64Ptr(601))
				createTestMonitor(t, db, 22, "active", "10.0.3.3", int64Ptr(602))

				// Server scores: some active, some testing, some candidates
				createTestServerScore(t, db, 3, 20, "active", 95.0)
				createTestServerScore(t, db, 3, 21, "testing", 90.0)
				createTestServerScore(t, db, 3, 22, "candidate", 85.0)

				// Add log scores for health
				now := time.Now()
				createTestLogScore(t, db, 3, 20, 0.1, 0.05, int32Ptr(10), now.Add(-5*time.Minute))
				createTestLogScore(t, db, 3, 21, 0.2, 0.1, int32Ptr(15), now.Add(-5*time.Minute))
				createTestLogScore(t, db, 3, 22, 0.3, 0.2, int32Ptr(20), now.Add(-5*time.Minute))
			},
			expectFunc: func(t *testing.T, changes []statusChange) {
				// Count expected state transitions
				activeToTesting := 0
				testingToActive := 0
				candidateToTesting := 0

				for _, change := range changes {
					switch {
					case change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus == ntpdb.ServerScoresStatusTesting:
						activeToTesting++
					case change.fromStatus == ntpdb.ServerScoresStatusTesting && change.toStatus == ntpdb.ServerScoresStatusActive:
						testingToActive++
					case change.fromStatus == ntpdb.ServerScoresStatusCandidate && change.toStatus == ntpdb.ServerScoresStatusTesting:
						candidateToTesting++
					}
				}

				// Verify that count increments match expected state transitions
				// This test would need access to internal working counts to be fully effective
				// but verifies that the promotion logic produces consistent results

				totalTransitions := activeToTesting + testingToActive + candidateToTesting
				if totalTransitions == 0 {
					t.Log("No status transitions in this scenario - this is valid if monitors are properly balanced")
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// This test setup would require database connection
			// In actual implementation:
			// 1. Setup test database using test-db.sh
			// 2. Run tc.setupFunc to create test data
			// 3. Create selector and run ProcessStatusChanges
			// 4. Run tc.expectFunc to verify results

			t.Logf("Test case: %s", tc.description)
			t.Skip("Requires integration test database setup")
		})
	}
}

// Helper function for integration tests
func containsString(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) &&
		(s[:len(substr)] == substr || containsString(s[1:], substr)))
}

// A paused row that has no recent samples (a monitor that stopped reporting
// while paused, or never reported) is still seen by the selector, so Rule 7
// can unpause it once its constraint no longer applies.
func TestPausedRowWithoutSamplesUnpauses(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// Ids outside 1000-9999 (CleanupTestData's range); delete only our rows.
	const (
		serverAccountID  = 92000
		monitorAccountID = 92001
		serverID         = 92002
		activeMonitorID  = 92003
		oldSampleID      = 92004
		neverSampledID   = 92005
	)
	cleanup := func() {
		cleanupReviewServer(t, tdb, serverID,
			[]int64{activeMonitorID, oldSampleID, neverSampledID},
			[]int64{serverAccountID, monitorAccountID})
	}
	cleanup()
	defer cleanup()

	now := time.Now()
	accountID := int64(serverAccountID)

	factory.CreateTestAccount(t, serverAccountID, "server-account")
	factory.CreateTestAccount(t, monitorAccountID, "monitor-account")
	factory.CreateTestServer(t, serverID, "192.0.2.202", "v4", &accountID)

	// One healthy active monitor keeps the server out of the emergency block
	// that stops all changes when no monitor is healthy.
	factory.CreateTestMonitor(t, activeMonitorID, "unpause-active.test", monitorAccountID, "198.51.100.202", "active")
	factory.CreateTestServerScore(t, serverID, activeMonitorID, "active", 20)
	rtt := int32(25000)
	for i := range 5 {
		factory.CreateTestLogScore(t, serverID, activeMonitorID, 20, 1, &rtt, now.Add(-time.Duration(i)*time.Minute))
	}

	// Paused for an account constraint that no longer applies (the monitor's
	// account differs from the server's): one with only a 30h old sample,
	// one that never had a sample.
	for id, ip := range map[int64]string{oldSampleID: "203.0.113.202", neverSampledID: "203.0.113.203"} {
		factory.CreateTestMonitor(t, id, fmt.Sprintf("paused-%d.test", id), monitorAccountID, ip, "active")
		factory.CreateTestServerScore(t, serverID, id, "paused", 0)
		_, err := tdb.Exec(tdb.Context(), `UPDATE server_scores
			SET pause_reason = 'constraint', constraint_violation_type = 'account',
			    constraint_violation_since = $3, last_constraint_check = $3
			WHERE server_id = $1 AND monitor_id = $2`, serverID, id, now.Add(-48*time.Hour))
		if err != nil {
			t.Fatalf("mark monitor %d paused: %v", id, err)
		}
	}
	factory.CreateTestLogScore(t, serverID, oldSampleID, 20, 1, &rtt, now.Add(-30*time.Hour))

	if !reviewServer(t, tdb, serverID).Changed {
		t.Error("processServer made no changes")
	}

	assertServerStatuses(t, tdb, serverID, map[int64]ntpdb.ServerScoresStatus{
		oldSampleID:    ntpdb.ServerScoresStatusReserve,
		neverSampledID: ntpdb.ServerScoresStatusReserve,
	})
}

// A review moves a candidate past its trial without samples to reserve, starts
// a trial with a reserve row, and leaves a reserve row with an unchangeable
// violation alone: it isn't paused and doesn't start a trial.
func TestReviewWithReserveRows(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// Ids outside 1000-9999 (CleanupTestData's range); delete only our rows.
	const (
		serverAccountID  = 93100
		monitorAccountID = 93101
		serverID         = 93102
		activeID         = 93103
		silentCandidate  = 93104
		sameAccountID    = 93105
		freeReserveID    = 93106
		silentReserveID  = 93107
	)
	cleanup := func() {
		cleanupReviewServer(t, tdb, serverID,
			[]int64{activeID, silentCandidate, sameAccountID, freeReserveID, silentReserveID},
			[]int64{serverAccountID, monitorAccountID})
	}
	cleanup()
	defer cleanup()

	now := time.Now()
	accountID := int64(serverAccountID)

	factory.CreateTestAccount(t, serverAccountID, "server-account")
	factory.CreateTestAccount(t, monitorAccountID, "monitor-account")
	factory.CreateTestServer(t, serverID, "192.0.2.212", "v4", &accountID)

	factory.CreateTestMonitor(t, activeID, "reserve-review-active.test", monitorAccountID, "198.51.100.212", "active")
	factory.CreateTestServerScore(t, serverID, activeID, "active", 20)
	rtt := int32(25000)
	for i := range 5 {
		factory.CreateTestLogScore(t, serverID, activeID, 20, 1, &rtt, now.Add(-time.Duration(i)*time.Minute))
	}

	factory.CreateTestMonitor(t, silentCandidate, "silent.test", monitorAccountID, "203.0.113.212", "active")
	factory.CreateTestServerScore(t, serverID, silentCandidate, "candidate", 0)
	factory.CreateTestMonitor(t, sameAccountID, "same-account.test", serverAccountID, "203.0.113.213", "active")
	factory.CreateTestServerScore(t, serverID, sameAccountID, "reserve", 0)
	factory.CreateTestMonitor(t, freeReserveID, "free.test", monitorAccountID, "203.0.113.214", "active")
	factory.CreateTestServerScore(t, serverID, freeReserveID, "reserve", 0)
	// never seen by monitor-api: silent, so it starts no trial
	factory.CreateTestMonitor(t, silentReserveID, "silent-reserve.test", monitorAccountID, "203.0.113.215", "active")
	factory.CreateTestServerScore(t, serverID, silentReserveID, "reserve", 0)
	if _, err := tdb.Exec(tdb.Context(), `UPDATE monitors SET last_seen = $1 WHERE id = $2`, now, freeReserveID); err != nil {
		t.Fatalf("set last_seen: %v", err)
	}

	// The candidate has been one for longer than the trial; the inserts of
	// the rows above are not trial starts of this test.
	if _, err := tdb.Exec(tdb.Context(),
		`UPDATE server_scores SET status_since = $2 WHERE server_id = $1 AND monitor_id = $3`,
		serverID, now.Add(-100*time.Hour), silentCandidate); err != nil {
		t.Fatalf("set status_since: %v", err)
	}
	if _, err := tdb.Exec(tdb.Context(), `DELETE FROM server_scores_status_log WHERE server_id = $1`, serverID); err != nil {
		t.Fatalf("clear status log: %v", err)
	}

	// Only the row without a violation of a monitor that isn't silent may be
	// offered to the pick.
	var offered []int
	pick := func(n int) int {
		offered = append(offered, n)
		return 0
	}
	sl := newTestSelector(t, tdb)
	sl.pickReserve = pick
	if !reviewServerWith(t, tdb, sl, serverID).Changed {
		t.Error("processServer made no changes")
	}
	if !slices.Equal(offered, []int{1}) {
		t.Errorf("reserve rows offered to the trial pick = %v, want [1]", offered)
	}

	assertServerStatuses(t, tdb, serverID, map[int64]ntpdb.ServerScoresStatus{
		activeID:        ntpdb.ServerScoresStatusActive,
		silentCandidate: ntpdb.ServerScoresStatusReserve,
		sameAccountID:   ntpdb.ServerScoresStatusReserve,
		freeReserveID:   ntpdb.ServerScoresStatusCandidate,
		silentReserveID: ntpdb.ServerScoresStatusReserve,
	})
}

// A candidate that can't be promoted to testing because a testing monitor is
// in its network diversity prefix (/20) is moved to reserve, also on trial,
// and a reserve row in that position doesn't start a trial.
func TestReviewBlockedByNetworkDiversity(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// Ids outside 1000-9999 (CleanupTestData's range); delete only our rows.
	const (
		serverAccountID  = 93200
		monitorAccountID = 93201
		serverID         = 93202
		activeID         = 93203
		testingID        = 93204
		candidateID      = 93205
		reserveID        = 93206
		freeCandidateID  = 93207
	)
	monitorIDs := []int64{activeID, testingID, candidateID, reserveID, freeCandidateID}
	cleanup := func() {
		cleanupReviewServer(t, tdb, serverID, monitorIDs, []int64{serverAccountID, monitorAccountID})
	}
	cleanup()
	defer cleanup()

	now := time.Now()
	accountID := int64(serverAccountID)

	factory.CreateTestAccount(t, serverAccountID, "server-account")
	factory.CreateTestAccount(t, monitorAccountID, "monitor-account")
	factory.CreateTestServer(t, serverID, "192.0.2.222", "v4", &accountID)

	rtt := int32(25000)
	for id, st := range map[int64]string{activeID: "active", testingID: "testing"} {
		ip := "198.51.100.222"
		if id == testingID {
			ip = "203.0.113.10"
		}
		factory.CreateTestMonitor(t, id, st+".test", monitorAccountID, ip, "active")
		factory.CreateTestServerScore(t, serverID, id, st, 20)
		for i := range 5 {
			factory.CreateTestLogScore(t, serverID, id, 20, 1, &rtt, now.Add(-time.Duration(i)*time.Minute))
		}
	}

	// Both are in 203.0.113.10's /20. The candidate has just become one, so
	// it is on trial; the freeCandidate is in another /20 and stays.
	factory.CreateTestMonitor(t, candidateID, "blocked-candidate.test", monitorAccountID, "203.0.113.20", "active")
	factory.CreateTestServerScore(t, serverID, candidateID, "candidate", 0)
	factory.CreateTestMonitor(t, reserveID, "blocked-reserve.test", monitorAccountID, "203.0.113.30", "active")
	factory.CreateTestServerScore(t, serverID, reserveID, "reserve", 0)
	factory.CreateTestMonitor(t, freeCandidateID, "free-candidate.test", monitorAccountID, "198.18.0.40", "active")
	factory.CreateTestServerScore(t, serverID, freeCandidateID, "candidate", 0)
	// seen recently, so only the violation keeps the reserve row from a trial
	if _, err := tdb.Exec(tdb.Context(), `UPDATE monitors SET last_seen = $1 WHERE id = $2`, now, reserveID); err != nil {
		t.Fatalf("set last_seen: %v", err)
	}

	// The inserts of the rows above are not trial starts of this test.
	if _, err := tdb.Exec(tdb.Context(), `DELETE FROM server_scores_status_log WHERE server_id = $1`, serverID); err != nil {
		t.Fatalf("clear status log: %v", err)
	}

	// No trial may start: the pick must not be called with a blocked row.
	var offered []int
	pick := func(n int) int {
		offered = append(offered, n)
		return 0
	}
	reg := prometheus.NewRegistry()
	sl := newTestSelector(t, tdb)
	sl.pickReserve = pick
	sl.metrics = NewMetrics(reg)
	if !reviewServerWith(t, tdb, sl, serverID).Changed {
		t.Error("processServer made no changes")
	}
	if len(offered) != 0 {
		t.Errorf("reserve rows offered to the trial pick = %v, want none", offered)
	}

	assertServerStatuses(t, tdb, serverID, map[int64]ntpdb.ServerScoresStatus{
		activeID:        ntpdb.ServerScoresStatusActive,
		testingID:       ntpdb.ServerScoresStatusTesting,
		candidateID:     ntpdb.ServerScoresStatusReserve,
		reserveID:       ntpdb.ServerScoresStatusReserve,
		freeCandidateID: ntpdb.ServerScoresStatusCandidate,
	})

	// The status change counter has the reason of each change
	counted := map[string]float64{}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "selector_status_changes_total" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range metric.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			counted[labels["from_status"]+">"+labels["to_status"]+" "+labels["reason"]] += metric.GetCounter().GetValue()
		}
	}
	// the blocked candidate and nothing else
	want := map[string]float64{"candidate>reserve " + reasonReserveBlocked: 1}
	if !maps.Equal(counted, want) {
		t.Errorf("status changes = %v, want %v", counted, want)
	}
}
