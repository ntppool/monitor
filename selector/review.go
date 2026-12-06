package selector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"go.ntppool.org/common/database"
	"go.ntppool.org/monitor/monitorsettings"
	"go.ntppool.org/monitor/ntpdb"
)

// reviewRetryDelay is the time until the next review of a server whose
// review failed and was rolled back.
const reviewRetryDelay = time.Minute

// reviewOutcome is what one review of a server found, used to pick the time
// of the next review.
type reviewOutcome struct {
	// Changed is set when the review changed a status.
	Changed bool
	// Mode is the mode of the server when the review started.
	Mode serverMode
}

// nextReviewIn returns the time until the next review of a server. A server
// in bootstrap mode needs monitors soon and is reviewed often, unless it
// looks bad: more reviews then change nothing and only add work.
func nextReviewIn(o reviewOutcome, s monitorsettings.MonitorSettings) time.Duration {
	switch {
	case o.Mode.Bootstrap && !o.Mode.LooksBad:
		return s.ReviewBootstrap.Duration
	case o.Changed:
		return s.ReviewAfterChange.Duration
	default:
		return s.ReviewEvery.Duration
	}
}

// reviewsFailedError holds the errors of the server reviews that failed and
// were scheduled for a retry, in a run where the other servers were still
// reviewed.
type reviewsFailedError struct {
	errs []error
}

func (e *reviewsFailedError) Error() string {
	return fmt.Sprintf("%d server reviews failed and were scheduled for a retry: %v", len(e.errs), errors.Join(e.errs...))
}

func (e *reviewsFailedError) Unwrap() []error { return e.errs }

// reviewServers reviews each server in its own transaction and returns the
// number of reviews that were committed. A review that fails is rolled
// back, logged and scheduled again after reviewRetryDelay, and the other
// servers are still reviewed, so one server whose review keeps failing
// doesn't stop the reviews of the rest. The failure is counted by reason:
// deadlock, serialization or other. Once every server was tried, the
// failed reviews are returned as a *reviewsFailedError. A cancelled
// context, or an error scheduling the retry, ends the run at once with the
// error.
func (sl *Selector) reviewServers(ctx context.Context, ids []int64) (int, error) {
	reviewed := 0
	var failed []error
	for _, serverID := range ids {
		_, err := sl.reviewServer(ctx, serverID)
		if err == nil {
			reviewed++
			continue
		}
		if ctx.Err() != nil {
			return reviewed, err
		}
		reason := retryReason(err)
		if reason == "" {
			reason = "other"
		}

		sl.log.ErrorContext(ctx, "server review failed and was rolled back",
			"serverID", serverID,
			"reason", reason,
			"retryIn", reviewRetryDelay,
			"error", err)
		if sl.metrics != nil {
			sl.metrics.ReviewsFailed.WithLabelValues(reason).Inc()
		}
		if err := sl.scheduleRetry(ctx, serverID); err != nil {
			return reviewed, err
		}
		failed = append(failed, err)
	}
	if len(failed) > 0 {
		return reviewed, &reviewsFailedError{errs: failed}
	}
	return reviewed, nil
}

// runLoopErr returns the error that ends the selector after a Run that
// returned err. Failed reviews were scheduled for a retry and logged, so a
// continuous selector carries on; a one-shot run returns them and exits
// with an error. Any other error ends both.
func runLoopErr(err error, continuous bool) error {
	var failed *reviewsFailedError
	if continuous && errors.As(err, &failed) {
		return nil
	}
	return err
}

// reviewServer reviews one server and schedules its next review in one
// transaction.
func (sl *Selector) reviewServer(ctx context.Context, serverID int64) (reviewOutcome, error) {
	var outcome reviewOutcome
	err := database.WithTransaction(ctx, ntpdb.New(sl.dbconn), func(ctx context.Context, db ntpdb.QuerierTx) error {
		var err error
		outcome, err = sl.processServer(ctx, db, serverID)
		if err != nil {
			return fmt.Errorf("review server %d: %w", serverID, err)
		}
		return sl.scheduleNextReview(ctx, db, serverID, outcome)
	})
	return outcome, err
}

// retryReason returns "deadlock" or "serialization" for the Postgres errors
// that come from concurrent transactions, and "" for other errors.
func retryReason(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40P01": // deadlock_detected
			return "deadlock"
		case "40001": // serialization_failure, with a stricter isolation level than read committed
			return "serialization"
		}
	}
	return ""
}

// scheduleNextReview records the review and sets the time of the next one.
func (sl *Selector) scheduleNextReview(ctx context.Context, db ntpdb.QuerierTx, serverID int64, o reviewOutcome) error {
	next := pgtype.Timestamptz{Time: time.Now().Add(nextReviewIn(o, sl.currentSettings())), Valid: true}

	if o.Changed {
		err := db.UpdateServersMonitorReviewChanged(ctx, ntpdb.UpdateServersMonitorReviewChangedParams{
			ServerID:   serverID,
			NextReview: next,
		})
		if err != nil {
			return fmt.Errorf("schedule review of server %d: %w", serverID, err)
		}
		return nil
	}

	err := db.UpdateServersMonitorReview(ctx, ntpdb.UpdateServersMonitorReviewParams{
		ServerID:   serverID,
		NextReview: next,
	})
	if err != nil {
		return fmt.Errorf("schedule review of server %d: %w", serverID, err)
	}
	return nil
}

// scheduleRetry sets the next review of a server whose review was rolled
// back to reviewRetryDelay from now, outside the rolled-back transaction.
// last_review is left alone.
func (sl *Selector) scheduleRetry(ctx context.Context, serverID int64) error {
	err := ntpdb.New(sl.dbconn).UpdateServersMonitorNextReview(ctx, ntpdb.UpdateServersMonitorNextReviewParams{
		ServerID:   serverID,
		NextReview: pgtype.Timestamptz{Time: time.Now().Add(reviewRetryDelay), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("schedule retry of server %d: %w", serverID, err)
	}
	return nil
}
