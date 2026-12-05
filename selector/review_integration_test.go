//go:build integration

package selector

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.ntppool.org/monitor/ntpdb"
	"go.ntppool.org/monitor/testutil"
)

// A review that fails with a deadlock is rolled back and scheduled again
// soon, and the other servers are still reviewed. In prod a deadlock in
// one status change aborted the transaction and the selector exited.
func TestReviewServersSurvivesDeadlock(t *testing.T) {
	tdb := testutil.NewTestDB(t)
	defer tdb.Close()
	ctx := tdb.Context()

	// Ids outside 1000-9999 (CleanupTestData's range)
	s := newReviewScenario(t, tdb, 94100)
	defer s.cleanup()

	const (
		betterID    = 94120
		worseID     = 94121
		otherServer = 94200
	)
	// Two testing monitors in one /20: the review demotes the worse one.
	s.addMonitor(betterID, "192.0.2.10", "testing", 16000)
	s.addMonitor(worseID, "192.0.2.11", "testing", 20000)
	s.clearStatusLog()

	cleanupOther := func() { cleanupReviewServer(t, tdb, otherServer, nil, nil) }
	cleanupOther()
	defer cleanupOther()
	s.factory.CreateTestServer(t, otherServer, "198.51.100.95", "v4", nil)

	ids := []int64{s.serverID, otherServer}
	// The cleanups delete the servers, and their review rows with them.
	for _, id := range ids {
		if _, err := tdb.Exec(ctx, `INSERT INTO servers_monitor_review (server_id, next_review) VALUES ($1, '1970-01-01')`, id); err != nil {
			t.Fatalf("insert review row for server %d: %v", id, err)
		}
	}

	// Status changes on the server fail as Postgres fails the losing side
	// of a deadlock.
	dropTrigger := failStatusChanges(t, tdb, s.serverID, "deadlock_detected")
	defer dropTrigger()

	metrics := NewMetrics(prometheus.NewRegistry())
	sl := newTestSelector(t, tdb)
	sl.metrics = metrics

	before := time.Now()
	reviewed, err := sl.reviewServers(ctx, ids)
	if err != nil {
		t.Fatalf("reviewServers: %v", err)
	}
	if reviewed != 1 {
		t.Errorf("reviewServers reviewed %d servers, want 1", reviewed)
	}

	// The failed review was rolled back and is due again after
	// reviewRetryDelay.
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		betterID: ntpdb.ServerScoresStatusTesting,
		worseID:  ntpdb.ServerScoresStatusTesting,
	})
	if next := nextReview(t, tdb, s.serverID); next.Before(before.Add(reviewRetryDelay)) || next.After(time.Now().Add(reviewRetryDelay)) {
		t.Errorf("next review of the failed server = %v, want %v after the review", next, reviewRetryDelay)
	}
	var lastReview *time.Time
	if err := tdb.QueryRow(ctx, `SELECT last_review FROM servers_monitor_review WHERE server_id = $1`, s.serverID).Scan(&lastReview); err != nil {
		t.Fatalf("read last_review: %v", err)
	}
	if lastReview != nil {
		t.Errorf("last_review of the failed server = %v, want none: the review was rolled back", *lastReview)
	}
	if got := counterValue(t, metrics.ReviewsFailed.WithLabelValues("deadlock")); got != 1 {
		t.Errorf("selector_reviews_failed_total{reason=deadlock} = %v, want 1", got)
	}
	if got := counterValue(t, metrics.ChangesFailed); got != 1 {
		t.Errorf("selector_changes_failed_total = %v, want 1", got)
	}

	// The server after it was reviewed as usual
	if next := nextReview(t, tdb, otherServer); !next.After(time.Now().Add(30 * time.Minute)) {
		t.Errorf("next review of the other server = %v, want the usual schedule", next)
	}

	// Any other error ends the run, and the server isn't rescheduled.
	dropTrigger()
	dropTrigger = failStatusChanges(t, tdb, s.serverID, "check_violation")
	if reviewed, err := sl.reviewServers(ctx, ids[:1]); err == nil || reviewed != 0 {
		t.Errorf("reviewServers with a check violation = %d, %v; want 0 and an error", reviewed, err)
	}
	if got := counterValue(t, metrics.ReviewsFailed.WithLabelValues("deadlock")); got != 1 {
		t.Errorf("selector_reviews_failed_total{reason=deadlock} after the check violation = %v, want 1", got)
	}

	// Without the trigger the next review makes the change.
	dropTrigger()
	if reviewed, err := sl.reviewServers(ctx, ids[:1]); err != nil || reviewed != 1 {
		t.Fatalf("reviewServers without the trigger = %d, %v; want 1, nil", reviewed, err)
	}
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		betterID: ntpdb.ServerScoresStatusTesting,
		worseID:  ntpdb.ServerScoresStatusCandidate,
	})
	if got := counterValue(t, metrics.ReviewsFailed.WithLabelValues("deadlock")); got != 1 {
		t.Errorf("selector_reviews_failed_total{reason=deadlock} after the retry = %v, want 1", got)
	}
}

// failStatusChanges makes status updates of the server's server_scores rows
// fail with the Postgres error condition errcode, and returns a function
// that removes the trigger. A trigger left by an interrupted run is
// replaced.
func failStatusChanges(t *testing.T, tdb *testutil.TestDB, serverID int64, errcode string) func() {
	t.Helper()
	drop := func() {
		for _, q := range []string{
			`DROP TRIGGER IF EXISTS test_selector_fail_status ON server_scores`,
			`DROP FUNCTION IF EXISTS test_selector_fail_status()`,
		} {
			if _, err := tdb.Exec(tdb.Context(), q); err != nil {
				t.Errorf("drop status trigger: %v", err)
			}
		}
	}
	drop()
	for _, q := range []string{
		fmt.Sprintf(`CREATE FUNCTION test_selector_fail_status() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN RAISE EXCEPTION 'test failure' USING ERRCODE = '%s'; END $$`, errcode),
		fmt.Sprintf(`CREATE TRIGGER test_selector_fail_status BEFORE UPDATE OF status ON server_scores
		 FOR EACH ROW WHEN (NEW.server_id = %d) EXECUTE FUNCTION test_selector_fail_status()`, serverID),
	} {
		if _, err := tdb.Exec(tdb.Context(), q); err != nil {
			t.Fatalf("create status trigger: %v", err)
		}
	}
	return drop
}

// nextReview returns the next_review of the server.
func nextReview(t *testing.T, tdb *testutil.TestDB, serverID int64) time.Time {
	t.Helper()
	var next time.Time
	if err := tdb.QueryRow(tdb.Context(), `SELECT next_review FROM servers_monitor_review WHERE server_id = $1`, serverID).Scan(&next); err != nil {
		t.Fatalf("read next_review of server %d: %v", serverID, err)
	}
	return next
}

// counterValue returns the value of a counter.
func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}
