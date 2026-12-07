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
	"go.ntppool.org/common/config/monitorsettings"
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
	return &Selector{ctx: tdb.Context(), dbconn: tdb.Pool, log: testutil.NewTestLogger(t).Logger()}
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
// candidates from the reserve rows that can, and leaves a reserve row with an unchangeable
// violation alone: it isn't paused and doesn't become a candidate.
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

	// The server is short of its candidates, so the trial rule starts a
	// batch; only the row without a violation of a monitor that isn't silent
	// may be in it.
	sl := newTestSelector(t, tdb)
	if !reviewServerWith(t, tdb, sl, serverID).Changed {
		t.Error("processServer made no changes")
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
		factory.CreateTestMonitor(t, id, "diversity-"+st+".test", monitorAccountID, ip, "active")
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

// geoZoneCount is the number of zones createGeoZones creates.
const geoZoneCount = 7

// createGeoZones creates the zones @, europe, asia, de, nl, uk and jp with
// ids from firstID on: the countries are two levels below the root, as the
// nearness query expects. It returns the zone ids by name.
func createGeoZones(t *testing.T, tdb *testutil.TestDB, firstID int64) map[string]int64 {
	t.Helper()
	zones := []struct{ name, parent string }{
		{"@", ""},
		{"europe", "@"},
		{"asia", "@"},
		{"de", "europe"},
		{"nl", "europe"},
		{"uk", "europe"},
		{"jp", "asia"},
	}
	if len(zones) != geoZoneCount {
		t.Fatalf("%d zones, geoZoneCount is %d", len(zones), geoZoneCount)
	}
	ids := make(map[string]int64, len(zones))
	for i, z := range zones {
		id := firstID + int64(i)
		var parent *int64
		if z.parent != "" {
			parent = ptr(ids[z.parent])
		}
		if _, err := tdb.Exec(tdb.Context(), `INSERT INTO zones (id, name, parent_id) VALUES ($1, $2, $3)`,
			id, z.name, parent); err != nil {
			t.Fatalf("create zone %s: %v", z.name, err)
		}
		ids[z.name] = id
	}
	return ids
}

// joinZone puts the server in the zone.
func joinZone(t *testing.T, tdb *testutil.TestDB, serverID, zoneID int64) {
	t.Helper()
	if _, err := tdb.Exec(tdb.Context(), `INSERT INTO server_zones (server_id, zone_id) VALUES ($1, $2)`,
		serverID, zoneID); err != nil {
		t.Fatalf("join server %d to zone %d: %v", serverID, zoneID, err)
	}
}

// cleanupGeoZones deletes the zones of createGeoZones and the servers'
// membership in them.
func cleanupGeoZones(t *testing.T, tdb *testutil.TestDB, firstID int64) {
	t.Helper()
	ids := make([]int64, 0, geoZoneCount)
	for i := range int64(geoZoneCount) {
		ids = append(ids, firstID+i)
	}
	for _, q := range []string{
		"DELETE FROM server_zones WHERE zone_id = ANY($1)",
		"DELETE FROM zones WHERE id = ANY($1)",
	} {
		if _, err := tdb.Exec(tdb.Context(), q, ids); err != nil {
			t.Logf("cleanup %q: %v", q, err)
		}
	}
}

// The nearness of a reserve row's monitor to the server: 2 in the server's
// country, 1 on its continent, 0 otherwise.
func TestGetReserveNearness(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// Ids outside 1000-9999 (CleanupTestData's range); delete only our rows.
	const (
		accountID     = 93300
		zoneServerID  = 93301
		bareServerID  = 93302
		ukServerID    = 93303
		sameCountryID = 93304
		continentID   = 93305
		otherID       = 93306
		noZoneID      = 93307
		candidateID   = 93308
		gbID          = 93309
		upperCaseID   = 93311
		rootZoneID    = 93320
	)
	serverIDs := []int64{zoneServerID, bareServerID, ukServerID}
	monitorIDs := []int64{sameCountryID, continentID, otherID, noZoneID, candidateID, gbID, upperCaseID}
	cleanup := func() {
		cleanupGeoZones(t, tdb, rootZoneID)
		// the monitors have rows on all the servers
		for _, id := range serverIDs {
			cleanupReviewServer(t, tdb, id, monitorIDs, []int64{accountID})
		}
	}
	cleanup()
	defer cleanup()

	zones := createGeoZones(t, tdb, rootZoneID)

	factory.CreateTestAccount(t, accountID, "nearness-account")
	for i, id := range serverIDs {
		factory.CreateTestServer(t, id, fmt.Sprintf("192.0.2.%d", 230+i), "v4", nil)
	}
	joinZone(t, tdb, zoneServerID, zones["de"])
	joinZone(t, tdb, ukServerID, zones["uk"])

	locations := map[int64]string{
		sameCountryID: "deham1",
		continentID:   "nlams1",
		otherID:       "jptyo1",
		noZoneID:      "xxabc1",
		candidateID:   "deham2",
		gbID:          "gblon1",
		upperCaseID:   "DEHAM1",
	}
	for i, id := range monitorIDs {
		factory.CreateTestMonitor(t, id, fmt.Sprintf("nearness-%d.test", id), accountID, fmt.Sprintf("198.51.100.%d", 230+i), "active")
		if _, err := tdb.Exec(tdb.Context(), `UPDATE monitors SET location = $1 WHERE id = $2`, locations[id], id); err != nil {
			t.Fatalf("set location: %v", err)
		}
		status := "reserve"
		if id == candidateID {
			status = "candidate"
		}
		for _, serverID := range serverIDs {
			factory.CreateTestServerScore(t, serverID, id, status, 0)
		}
	}

	tests := []struct {
		name     string
		serverID int64
		// want maps monitor ID to nearness
		want map[int64]int32
	}{
		{
			// gblon1 is in uk, on the continent of de; DEHAM1 is de
			name:     "server in a country zone",
			serverID: zoneServerID,
			want:     map[int64]int32{sameCountryID: 2, continentID: 1, otherID: 0, noZoneID: 0, gbID: 1, upperCaseID: 2},
		},
		{
			// gb is the uk zone
			name:     "server in the uk zone",
			serverID: ukServerID,
			want:     map[int64]int32{sameCountryID: 1, continentID: 1, otherID: 0, noZoneID: 0, gbID: 2, upperCaseID: 1},
		},
		{
			name:     "server without zone",
			serverID: bareServerID,
			want:     map[int64]int32{sameCountryID: 0, continentID: 0, otherID: 0, noZoneID: 0, gbID: 0, upperCaseID: 0},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := tdb.Queries().GetReserveNearness(tdb.Context(), tt.serverID)
			if err != nil {
				t.Fatalf("GetReserveNearness: %v", err)
			}
			got := map[int64]int32{}
			for _, r := range rows {
				got[r.MonitorID] = r.Nearness
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("nearness = %v, want %v", got, tt.want)
			}
		})
	}
}

// settingsWithPool returns settings with the default values and a
// candidate pool of its own.
type settingsWithPool int

func (p settingsWithPool) Current() monitorsettings.MonitorSettings {
	s := monitorsettings.MonitorSettings{}.WithDefaults()
	s.CandidatePool = int(p)
	return s
}

// A server with no candidates is short of its target by more than the
// batch threshold: one review makes candidates of the reserve rows it
// can, spread over accounts and networks, nearby ones first.
func TestReviewBackfillsShortServer(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// Ids outside 1000-9999 (CleanupTestData's range); delete only our rows.
	const (
		serverAccountID = 93400
		serverID        = 93401
		firstZoneID     = 93410
		// 2 active monitors, each with an account of its own: 93420-93421;
		// 12 reserve rows, monitor and account ids 93430-93441
		firstActiveID  = 93420
		firstReserveID = 93430
		activeCount    = 2
		reserveCount   = 12
	)
	var monitorIDs, accountIDs []int64
	accountIDs = append(accountIDs, serverAccountID)
	for id := int64(firstActiveID); id < firstActiveID+activeCount; id++ {
		monitorIDs = append(monitorIDs, id)
		accountIDs = append(accountIDs, id)
	}
	for id := int64(firstReserveID); id < firstReserveID+reserveCount; id++ {
		monitorIDs = append(monitorIDs, id)
		accountIDs = append(accountIDs, id)
	}
	// The reserve rows: 4 in the server's country, 4 on its continent, 4
	// elsewhere
	location := func(id int64) string {
		switch (id - firstReserveID) / 4 {
		case 0:
			return "deham1"
		case 1:
			return "nlams1"
		default:
			return "jptyo1"
		}
	}

	tests := []struct {
		name string
		// pool is the candidate pool; the target is the pool + 6
		pool int
		// wantCandidates is the number of reserve rows that become candidates
		wantCandidates int
	}{
		{"the supply is the limit", 30, reserveCount},
		// target 9: 3 random and 6 nearby, so the 4 country rows are all in
		{"nearby rows come first", 3, 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup := func() {
				cleanupReviewServer(t, tdb, serverID, monitorIDs, accountIDs)
				cleanupGeoZones(t, tdb, firstZoneID)
			}
			cleanup()
			defer cleanup()

			now := time.Now()
			accountID := int64(serverAccountID)
			zones := createGeoZones(t, tdb, firstZoneID)
			factory.CreateTestAccount(t, serverAccountID, "backfill-server-account")
			factory.CreateTestServer(t, serverID, "192.0.2.240", "v4", &accountID)
			joinZone(t, tdb, serverID, zones["de"])

			rtt := int32(25000)
			for i := range int64(activeCount) {
				id := int64(firstActiveID) + i
				factory.CreateTestAccount(t, id, fmt.Sprintf("backfill-account-%d", id))
				factory.CreateTestMonitor(t, id, fmt.Sprintf("backfill-active-%d.test", id), id, netIP(i+1), "active")
				factory.CreateTestServerScore(t, serverID, id, "active", 20)
				for j := range 5 {
					factory.CreateTestLogScore(t, serverID, id, 20, 1, &rtt, now.Add(-time.Duration(j)*time.Minute))
				}
			}
			for i := range int64(reserveCount) {
				id := int64(firstReserveID) + i
				factory.CreateTestAccount(t, id, fmt.Sprintf("backfill-account-%d", id))
				factory.CreateTestMonitor(t, id, fmt.Sprintf("backfill-reserve-%d.test", id), id, netIP(activeCount+i+1), "active")
				factory.CreateTestServerScore(t, serverID, id, "reserve", 0)
				if _, err := tdb.Exec(tdb.Context(), `UPDATE monitors SET last_seen = $1, location = $2 WHERE id = $3`,
					now, location(id), id); err != nil {
					t.Fatalf("set last_seen and location: %v", err)
				}
			}
			// The inserts of the rows above are not trial starts of this test.
			if _, err := tdb.Exec(tdb.Context(), `DELETE FROM server_scores_status_log WHERE server_id = $1`, serverID); err != nil {
				t.Fatalf("clear status log: %v", err)
			}

			sl := newTestSelector(t, tdb)
			sl.settings = settingsWithPool(tt.pool)
			if !reviewServerWith(t, tdb, sl, serverID).Changed {
				t.Error("processServer made no changes")
			}

			rows, err := tdb.Query(tdb.Context(),
				`SELECT monitor_id, status FROM server_scores WHERE server_id = $1 AND monitor_id >= $2`,
				serverID, firstReserveID)
			if err != nil {
				t.Fatalf("read statuses: %v", err)
			}
			defer rows.Close()
			candidates := map[int64]bool{}
			for rows.Next() {
				var id int64
				var status string
				if err := rows.Scan(&id, &status); err != nil {
					t.Fatalf("scan: %v", err)
				}
				if status == "candidate" {
					candidates[id] = true
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("read statuses: %v", err)
			}
			if len(candidates) != tt.wantCandidates {
				t.Errorf("%d candidates, want %d", len(candidates), tt.wantCandidates)
			}
			for id := int64(firstReserveID); id < firstReserveID+4; id++ {
				if !candidates[id] {
					t.Errorf("monitor %d in the server's country is still reserve", id)
				}
			}

			var logged int
			if err := tdb.QueryRow(tdb.Context(),
				`SELECT count(*) FROM server_scores_status_log
				  WHERE server_id = $1 AND op = 'update' AND old_status = 'reserve' AND new_status = 'candidate'`,
				serverID).Scan(&logged); err != nil {
				t.Fatalf("count status log: %v", err)
			}
			if logged != tt.wantCandidates {
				t.Errorf("%d reserve -> candidate updates in the status log, want %d", logged, tt.wantCandidates)
			}

			// A second review keeps the picks: the spread caps kept them
			// clear of trial rule 1.
			reviewServerWith(t, tdb, sl, serverID)
			var undone int
			if err := tdb.QueryRow(tdb.Context(),
				`SELECT count(*) FROM server_scores_status_log
				  WHERE server_id = $1 AND op = 'update' AND old_status = 'candidate' AND new_status = 'reserve'`,
				serverID).Scan(&undone); err != nil {
				t.Fatalf("count status log: %v", err)
			}
			if undone != 0 {
				t.Errorf("the second review moved %d candidates back to reserve", undone)
			}
		})
	}
}

func TestGetTrialEndedSince(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	factory := testutil.NewDataFactory(tdb)

	// Ids outside 1000-9999 (CleanupTestData's range); delete only our rows.
	const (
		accountID = 93600
		serverID  = 93601
		// moved candidate -> reserve now
		endedID = 93610
		// moved candidate -> reserve 13h ago
		oldEndID = 93611
		// moved reserve -> candidate now
		startedID = 93612
		// a candidate that stays
		stayedID = 93613
	)
	monitorIDs := []int64{endedID, oldEndID, startedID, stayedID}
	cleanup := func() { cleanupReviewServer(t, tdb, serverID, monitorIDs, []int64{accountID}) }
	cleanup()
	defer cleanup()

	factory.CreateTestAccount(t, accountID, "trial-ended-account")
	factory.CreateTestServer(t, serverID, "192.0.2.250", "v4", nil)
	for i, id := range monitorIDs {
		factory.CreateTestMonitor(t, id, fmt.Sprintf("trial-ended-%d.test", id), accountID, netIP(int64(i+1)), "active")
	}
	factory.CreateTestServerScore(t, serverID, endedID, "candidate", 0)
	factory.CreateTestServerScore(t, serverID, oldEndID, "candidate", 0)
	factory.CreateTestServerScore(t, serverID, startedID, "reserve", 0)
	factory.CreateTestServerScore(t, serverID, stayedID, "candidate", 0)

	for _, st := range []struct {
		q    string
		args []any
	}{
		{
			`UPDATE server_scores SET status = 'reserve' WHERE server_id = $1 AND monitor_id = ANY($2)`,
			[]any{serverID, []int64{endedID, oldEndID}},
		},
		{
			`UPDATE server_scores SET status = 'candidate' WHERE server_id = $1 AND monitor_id = $2`,
			[]any{serverID, startedID},
		},
		{
			`UPDATE server_scores_status_log SET ts = NOW() - interval '13 hours' WHERE server_id = $1 AND monitor_id = $2`,
			[]any{serverID, oldEndID},
		},
	} {
		if _, err := tdb.Exec(tdb.Context(), st.q, st.args...); err != nil {
			t.Fatalf("%s: %v", st.q, err)
		}
	}

	got, err := tdb.Queries().GetTrialEndedSince(tdb.Context(), ntpdb.GetTrialEndedSinceParams{
		ServerID:     serverID,
		SinceSeconds: (12 * time.Hour).Seconds(),
	})
	if err != nil {
		t.Fatalf("GetTrialEndedSince: %v", err)
	}
	if !slices.Equal(got, []int64{endedID}) {
		t.Errorf("GetTrialEndedSince = %v, want [%d]", got, endedID)
	}
}

// reviewScenario is a server with six active monitors, each in its own /20,
// for tests of consecutive reviews. The server has the id base, monitors
// and their accounts ids from base+1 to base+99; cleanup deletes them all.
type reviewScenario struct {
	t        *testing.T
	tdb      *testutil.TestDB
	factory  *testutil.DataFactory
	serverID int64
	now      time.Time
}

func newReviewScenario(t *testing.T, tdb *testutil.TestDB, base int64) *reviewScenario {
	t.Helper()
	s := &reviewScenario{t: t, tdb: tdb, factory: testutil.NewDataFactory(tdb), serverID: base, now: time.Now()}
	s.cleanup()

	s.factory.CreateTestAccount(t, base, "server-account")
	s.factory.CreateTestServer(t, base, "198.51.100.1", "v4", &base)
	for i := range int64(6) {
		s.addMonitor(base+1+i, fmt.Sprintf("198.18.%d.1", i*16), "active", 3000)
	}
	return s
}

// addMonitor adds a monitor in its own account with a row of the given
// status on the server and 12 samples over the last 12 hours.
func (s *reviewScenario) addMonitor(id int64, ip, status string, rttMicros int32) {
	s.t.Helper()
	s.factory.CreateTestAccount(s.t, id, fmt.Sprintf("account-%d", id))
	s.factory.CreateTestMonitor(s.t, id, fmt.Sprintf("monitor-%d.test", id), id, ip, "active")
	s.factory.CreateTestServerScore(s.t, s.serverID, id, status, 20)
	for i := range 12 {
		s.factory.CreateTestLogScore(s.t, s.serverID, id, 20, 1, &rttMicros, s.now.Add(-time.Duration(i)*time.Hour))
	}
}

// clearStatusLog removes the log entries of the inserts, which are neither
// promotions nor trial starts.
func (s *reviewScenario) clearStatusLog() {
	s.t.Helper()
	if _, err := s.tdb.Exec(s.tdb.Context(), `DELETE FROM server_scores_status_log WHERE server_id = $1`, s.serverID); err != nil {
		s.t.Fatalf("clear status log: %v", err)
	}
}

// demotions counts the server's testing -> candidate changes.
func (s *reviewScenario) demotions() int {
	s.t.Helper()
	var n int
	err := s.tdb.QueryRow(s.tdb.Context(), `
		SELECT count(*) FROM server_scores_status_log
		 WHERE server_id = $1 AND old_status = 'testing' AND new_status = 'candidate'`,
		s.serverID).Scan(&n)
	if err != nil {
		s.t.Fatalf("count demotions: %v", err)
	}
	return n
}

func (s *reviewScenario) cleanup() {
	ids := make([]int64, 0, 99)
	for i := range int64(99) {
		ids = append(ids, s.serverID+1+i)
	}
	cleanupReviewServer(s.t, s.tdb, s.serverID, ids, append(ids, s.serverID))
}

// A review must not promote what the next review demotes again. Server 68131
// in prod had its two best candidates, in the same /20, promoted to testing
// in one review; the next review found them in conflict with each other and
// moved both back to candidate.
func TestNextReviewKeepsPromotions(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	// Ids outside 1000-9999 (CleanupTestData's range)
	s := newReviewScenario(t, tdb, 93300)
	defer s.cleanup()

	const (
		pairFirstID  = 93320
		pairSecondID = 93321
		otherID      = 93322
	)
	// The best two candidates share a /20; the third is in another one.
	// The pair's priorities (rtt in whole ms) differ, so the first is the
	// better one by rtt and not only by the monitor id tie-break.
	s.addMonitor(pairFirstID, "192.0.2.10", "candidate", 16000)
	s.addMonitor(pairSecondID, "192.0.2.11", "candidate", 17000)
	s.addMonitor(otherID, "203.0.113.10", "candidate", 30000)
	s.clearStatusLog()

	if !reviewServer(t, tdb, s.serverID).Changed {
		t.Fatal("first review made no changes")
	}
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		pairFirstID:  ntpdb.ServerScoresStatusTesting,
		pairSecondID: ntpdb.ServerScoresStatusCandidate,
		otherID:      ntpdb.ServerScoresStatusTesting,
	})

	// The second review may move the blocked candidate to reserve, but the
	// promoted rows stay in testing.
	reviewServer(t, tdb, s.serverID)
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		pairFirstID: ntpdb.ServerScoresStatusTesting,
		otherID:     ntpdb.ServerScoresStatusTesting,
	})
	if n := s.demotions(); n != 0 {
		t.Errorf("testing -> candidate demotions = %d, want 0", n)
	}
}

// Two testing monitors in one /20 conflict with each other; the review
// flags only the worse one, as it does for an account over its limit. The
// worse one stays in testing until a candidate replaces it.
func TestReviewReplacesWorseOfPair(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	s := newReviewScenario(t, tdb, 93400)
	defer s.cleanup()

	const (
		betterID    = 93420
		worseID     = 93421
		candidateID = 93430
	)
	// 7 active and 5 testing rows, the targets, so the candidate can only
	// come in by a swap
	s.addMonitor(93407, "198.18.96.1", "active", 3000)
	s.addMonitor(betterID, "192.0.2.10", "testing", 16000)
	s.addMonitor(worseID, "192.0.2.11", "testing", 20000)
	for i := range int64(3) {
		s.addMonitor(93422+i, fmt.Sprintf("198.18.%d.1", 112+i*16), "testing", 18000)
	}
	s.clearStatusLog()

	reviewServer(t, tdb, s.serverID)
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		betterID: ntpdb.ServerScoresStatusTesting,
		worseID:  ntpdb.ServerScoresStatusTesting,
	})
	for id, want := range map[int64]string{betterID: "", worseID: string(violationNetworkDiversity)} {
		var got *string
		err := tdb.QueryRow(tdb.Context(), `
			SELECT constraint_violation_type FROM server_scores
			 WHERE server_id = $1 AND monitor_id = $2`, s.serverID, id).Scan(&got)
		if err != nil {
			t.Fatalf("read violation of monitor %d: %v", id, err)
		}
		if (got == nil && want != "") || (got != nil && *got != want) {
			t.Errorf("monitor %d violation = %v, want %q", id, got, want)
		}
	}

	// A candidate ranked below both replaces the worse one
	s.addMonitor(candidateID, "203.0.113.10", "candidate", 30000)
	if !reviewServer(t, tdb, s.serverID).Changed {
		t.Fatal("review with a candidate made no changes")
	}
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		betterID:    ntpdb.ServerScoresStatusTesting,
		worseID:     ntpdb.ServerScoresStatusCandidate,
		candidateID: ntpdb.ServerScoresStatusTesting,
	})
	if n := s.demotions(); n != 1 {
		t.Errorf("testing -> candidate demotions = %d, want 1", n)
	}
}

// A row that leaves anyway doesn't keep its network's place: an active row
// of a globally paused monitor is blocked, and the testing row in its /20
// stays.
func TestReviewLeavingRowHoldsNoPlace(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	s := newReviewScenario(t, tdb, 93500)
	defer s.cleanup()

	const (
		pausedID  = 93520
		testingID = 93521
	)
	s.addMonitor(pausedID, "192.0.2.10", "active", 3000)
	s.addMonitor(testingID, "192.0.2.11", "testing", 20000)
	if _, err := tdb.Exec(tdb.Context(), `UPDATE monitors SET status = 'paused' WHERE id = $1`, pausedID); err != nil {
		t.Fatalf("pause monitor: %v", err)
	}
	s.clearStatusLog()

	if !reviewServer(t, tdb, s.serverID).Changed {
		t.Fatal("review made no changes")
	}
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		pausedID:  ntpdb.ServerScoresStatusCandidate,
		testingID: ntpdb.ServerScoresStatusTesting,
	})
}

// A candidate of a monitor in the server's account is paused in one step.
// It used to be moved to reserve first ("reserve: blocked") and then
// paused, which logged a trial end and used a reserve move.
func TestReviewPausesSameAccountCandidate(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	s := newReviewScenario(t, tdb, 94300)
	defer s.cleanup()

	const sameAccountID = 94320
	rtt := int32(10000)
	s.factory.CreateTestMonitor(t, sameAccountID, "same-account.test", s.serverID, "192.0.2.10", "active")
	s.factory.CreateTestServerScore(t, s.serverID, sameAccountID, "candidate", 20)
	for i := range 12 {
		s.factory.CreateTestLogScore(t, s.serverID, sameAccountID, 20, 1, &rtt, s.now.Add(-time.Duration(i)*time.Hour))
	}
	s.clearStatusLog()

	reviewServer(t, tdb, s.serverID)

	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		sameAccountID: ntpdb.ServerScoresStatusPaused,
	})
	var toReserve int
	if err := tdb.QueryRow(tdb.Context(), `
		SELECT count(*) FROM server_scores_status_log
		 WHERE server_id = $1 AND monitor_id = $2 AND new_status = 'reserve'`,
		s.serverID, sameAccountID).Scan(&toReserve); err != nil {
		t.Fatalf("count moves to reserve: %v", err)
	}
	if toReserve != 0 {
		t.Errorf("moves to reserve = %d, want 0", toReserve)
	}
}

// An account over its limit loses its worst row as GetMonitorPriority
// ranks them: a row without samples (priority 0) or an unhealthy row ranks
// after the healthy ones, so it is the one with the limit violation, and the
// two healthy rows of the account stay without one. Before, the silent row
// counted as the best and the worse healthy row got the violation.
func TestReviewAccountLimitFlagsWorstRow(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	tests := []struct {
		name string
		base int64
		// step of the third row's samples; it has none when 0
		step float64
	}{
		{"row without samples", 94400, 0},
		{"unhealthy row", 94500, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newReviewScenario(t, tdb, tt.base)
			defer s.cleanup()

			var (
				accountID = tt.base + 50
				betterID  = tt.base + 51
				worseID   = tt.base + 52
				thirdID   = tt.base + 53
			)
			// 4 of the scenario's active rows and the account's 3: 7, the
			// target
			if _, err := tdb.Exec(tdb.Context(), `DELETE FROM server_scores WHERE server_id = $1 AND monitor_id IN ($2, $3)`,
				s.serverID, s.serverID+5, s.serverID+6); err != nil {
				t.Fatalf("delete rows: %v", err)
			}
			s.factory.CreateTestAccount(t, accountID, "limit-account")
			for _, m := range []struct {
				id   int64
				ip   string
				rtt  int32
				step float64
			}{{betterID, "192.0.2.10", 16000, 1}, {worseID, "198.19.0.10", 20000, 1}, {thirdID, "203.0.113.10", 10000, tt.step}} {
				s.factory.CreateTestMonitor(t, m.id, fmt.Sprintf("monitor-%d.test", m.id), accountID, m.ip, "active")
				s.factory.CreateTestServerScore(t, s.serverID, m.id, "active", 20)
				if m.step == 0 {
					continue
				}
				for i := range 12 {
					s.factory.CreateTestLogScore(t, s.serverID, m.id, 20, m.step, &m.rtt, s.now.Add(-time.Duration(i)*time.Hour))
				}
			}
			s.clearStatusLog()

			reviewServer(t, tdb, s.serverID)

			assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
				betterID: ntpdb.ServerScoresStatusActive,
				worseID:  ntpdb.ServerScoresStatusActive,
			})
			for id, want := range map[int64]string{betterID: "", worseID: "", thirdID: string(violationLimit)} {
				var got *string
				if err := tdb.QueryRow(tdb.Context(), `
					SELECT constraint_violation_type FROM server_scores
					 WHERE server_id = $1 AND monitor_id = $2`, s.serverID, id).Scan(&got); err != nil {
					t.Fatalf("read violation of monitor %d: %v", id, err)
				}
				if got == nil {
					got = new(string)
				}
				if *got != want {
					t.Errorf("monitor %d violation = %q, want %q", id, *got, want)
				}
			}
			var thirdStatus ntpdb.ServerScoresStatus
			if err := tdb.QueryRow(tdb.Context(), `
				SELECT status FROM server_scores WHERE server_id = $1 AND monitor_id = $2`,
				s.serverID, thirdID).Scan(&thirdStatus); err != nil {
				t.Fatalf("read status of the third row: %v", err)
			}
			if thirdStatus == ntpdb.ServerScoresStatusActive {
				t.Errorf("third row is still active")
			}
		})
	}
}

// A row with a hard violation (here the server's subnet) is paused in the
// review, so it takes none of its account's slots: with limit 2 and rows A
// (same subnet, best), B and C, A is paused and B and C stay without a
// violation. Before, A counted as the account's best row and C got a limit
// violation, which left the account one row below its limit.
func TestReviewHardRowTakesNoAccountSlot(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()

	s := newReviewScenario(t, tdb, 94600)
	defer s.cleanup()

	var (
		accountID = s.serverID + 50
		hardID    = s.serverID + 51
		betterID  = s.serverID + 52
		worseID   = s.serverID + 53
	)
	// 4 of the scenario's active rows and the account's 3: 7, the target
	if _, err := tdb.Exec(tdb.Context(), `DELETE FROM server_scores WHERE server_id = $1 AND monitor_id IN ($2, $3)`,
		s.serverID, s.serverID+5, s.serverID+6); err != nil {
		t.Fatalf("delete rows: %v", err)
	}
	s.factory.CreateTestAccount(t, accountID, "limit-account")
	for _, m := range []struct {
		id  int64
		ip  string
		rtt int32
	}{{hardID, "198.51.100.10", 10000}, {betterID, "192.0.2.10", 16000}, {worseID, "203.0.113.10", 20000}} {
		s.factory.CreateTestMonitor(t, m.id, fmt.Sprintf("monitor-%d.test", m.id), accountID, m.ip, "active")
		s.factory.CreateTestServerScore(t, s.serverID, m.id, "active", 20)
		for i := range 12 {
			s.factory.CreateTestLogScore(t, s.serverID, m.id, 20, 1, &m.rtt, s.now.Add(-time.Duration(i)*time.Hour))
		}
	}
	s.clearStatusLog()

	reviewServer(t, tdb, s.serverID)

	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		hardID:   ntpdb.ServerScoresStatusPaused,
		betterID: ntpdb.ServerScoresStatusActive,
		worseID:  ntpdb.ServerScoresStatusActive,
	})
	for id, want := range map[int64]string{hardID: string(violationNetworkSameSubnet), betterID: "", worseID: ""} {
		var got *string
		if err := tdb.QueryRow(tdb.Context(), `
			SELECT constraint_violation_type FROM server_scores
			 WHERE server_id = $1 AND monitor_id = $2`, s.serverID, id).Scan(&got); err != nil {
			t.Fatalf("read violation of monitor %d: %v", id, err)
		}
		if got == nil {
			got = new(string)
		}
		if *got != want {
			t.Errorf("monitor %d violation = %q, want %q", id, *got, want)
		}
	}
}
