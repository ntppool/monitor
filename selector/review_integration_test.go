//go:build integration

package selector

import (
	"context"
	"errors"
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
		pausedID    = 94120
		otherServer = 94200
	)
	// An active row of a globally paused monitor: the review moves it to
	// candidate.
	s.addMonitor(pausedID, "192.0.2.10", "active", 3000)
	if _, err := tdb.Exec(ctx, `UPDATE monitors SET status = 'paused' WHERE id = $1`, pausedID); err != nil {
		t.Fatalf("pause monitor: %v", err)
	}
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
	// The other server is reviewed, and the failed review is returned as
	// an error after it, so a one-shot run fails.
	reviewed, err := sl.reviewServers(ctx, ids)
	var failed *reviewsFailedError
	if !errors.As(err, &failed) || len(failed.errs) != 1 {
		t.Errorf("reviewServers error = %v, want one failed review", err)
	}
	if reviewed != 1 {
		t.Errorf("reviewServers reviewed %d servers, want 1", reviewed)
	}

	// The failed review was rolled back and is due again after
	// reviewRetryDelay.
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		pausedID: ntpdb.ServerScoresStatusActive,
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

	// Any other error from a review is handled the same way, counted with
	// the reason "other": a server whose review keeps failing must not
	// stop the reviews of the others.
	for _, errcode := range []string{"lock_not_available", "query_canceled", "check_violation"} {
		dropTrigger()
		dropTrigger = failStatusChanges(t, tdb, s.serverID, errcode)
		for _, id := range ids {
			if _, err := tdb.Exec(ctx, `UPDATE servers_monitor_review SET next_review = '1970-01-01' WHERE server_id = $1`, id); err != nil {
				t.Fatalf("reset next_review of server %d: %v", id, err)
			}
		}
		other := counterValue(t, metrics.ReviewsFailed.WithLabelValues("other"))
		before := time.Now()
		reviewed, err := sl.reviewServers(ctx, ids)
		var failed *reviewsFailedError
		if !errors.As(err, &failed) || len(failed.errs) != 1 || reviewed != 1 {
			t.Errorf("reviewServers with %s = %d, %v; want 1 and one failed review", errcode, reviewed, err)
		}
		if next := nextReview(t, tdb, s.serverID); next.Before(before.Add(reviewRetryDelay)) || next.After(time.Now().Add(reviewRetryDelay)) {
			t.Errorf("%s: next review of the failed server = %v, want %v after the review", errcode, next, reviewRetryDelay)
		}
		if got := counterValue(t, metrics.ReviewsFailed.WithLabelValues("other")); got != other+1 {
			t.Errorf("%s: selector_reviews_failed_total{reason=other} = %v, want %v", errcode, got, other+1)
		}
	}
	if got := counterValue(t, metrics.ReviewsFailed.WithLabelValues("deadlock")); got != 1 {
		t.Errorf("selector_reviews_failed_total{reason=deadlock} after the other errors = %v, want 1", got)
	}

	// A cancelled context ends the run, and the server isn't rescheduled.
	if _, err := tdb.Exec(ctx, `UPDATE servers_monitor_review SET next_review = '1970-01-01' WHERE server_id = $1`, s.serverID); err != nil {
		t.Fatalf("reset next_review: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	reviewed, err = sl.reviewServers(cancelled, ids[:1])
	if err == nil || errors.As(err, &failed) || reviewed != 0 {
		t.Errorf("reviewServers with a cancelled context = %d, %v; want 0 and the context error", reviewed, err)
	}
	if next := nextReview(t, tdb, s.serverID); next.After(time.Now()) {
		t.Errorf("next review after a cancelled context = %v, want the old one", next)
	}

	// Without the trigger the next review makes the change.
	dropTrigger()
	if reviewed, err := sl.reviewServers(ctx, ids[:1]); err != nil || reviewed != 1 {
		t.Fatalf("reviewServers without the trigger = %d, %v; want 1, nil", reviewed, err)
	}
	assertServerStatuses(t, tdb, s.serverID, map[int64]ntpdb.ServerScoresStatus{
		pausedID: ntpdb.ServerScoresStatusCandidate,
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
