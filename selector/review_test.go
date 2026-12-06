package selector

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.ntppool.org/monitor/monitorsettings"
)

func TestNextReviewIn(t *testing.T) {
	s := monitorsettings.MonitorSettings{}.WithDefaults()

	tests := []struct {
		name string
		in   reviewOutcome
		want time.Duration
	}{
		{"normal, unchanged", reviewOutcome{}, 2 * time.Hour},
		{"normal, changed", reviewOutcome{Changed: true}, 4 * time.Hour},
		{"bootstrap, unchanged", reviewOutcome{Mode: serverMode{Bootstrap: true}}, time.Hour},
		{"bootstrap, changed", reviewOutcome{Changed: true, Mode: serverMode{Bootstrap: true}}, time.Hour},
		{"bootstrap and looks bad, changed", reviewOutcome{Changed: true, Mode: serverMode{Bootstrap: true, LooksBad: true}}, 4 * time.Hour},
		{"bootstrap and looks bad, unchanged", reviewOutcome{Mode: serverMode{Bootstrap: true, LooksBad: true}}, 2 * time.Hour},
		{"looks bad, not bootstrap, unchanged", reviewOutcome{Mode: serverMode{LooksBad: true}}, 2 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextReviewIn(tt.in, s); got != tt.want {
				t.Errorf("nextReviewIn(%+v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestRetryReason(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"deadlock", &pgconn.PgError{Code: "40P01"}, "deadlock"},
		{"wrapped deadlock", fmt.Errorf("review server 1: %w", &pgconn.PgError{Code: "40P01"}), "deadlock"},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, "serialization"},
		{"aborted transaction", &pgconn.PgError{Code: "25P02"}, ""},
		{"not a Postgres error", errors.New("conn closed"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryReason(tt.err); got != tt.want {
				t.Errorf("retryReason(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

// Failed reviews end a one-shot run with an error and are left behind by a
// continuous one; any other error ends both.
func TestRunLoopErr(t *testing.T) {
	failed := &reviewsFailedError{errs: []error{errors.New("review server 1: bad query")}}
	other := errors.New("get servers to review: conn closed")

	tests := []struct {
		name       string
		err        error
		continuous bool
		want       error
	}{
		{"no error, one-shot", nil, false, nil},
		{"no error, continuous", nil, true, nil},
		{"failed reviews, one-shot", failed, false, failed},
		{"failed reviews, continuous", failed, true, nil},
		{"wrapped failed reviews, continuous", fmt.Errorf("run: %w", failed), true, nil},
		{"other error, one-shot", other, false, other},
		{"other error, continuous", other, true, other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runLoopErr(tt.err, tt.continuous); got != tt.want {
				t.Errorf("runLoopErr(%v, %v) = %v, want %v", tt.err, tt.continuous, got, tt.want)
			}
		})
	}
}
