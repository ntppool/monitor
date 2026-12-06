package selector

import (
	"log/slog"
	"testing"
	"time"

	"go.ntppool.org/common/timeutil"

	"go.ntppool.org/monitor/monitorsettings"
)

// staticSettings is a settingsProvider with fixed settings.
type staticSettings monitorsettings.MonitorSettings

func (s staticSettings) Current() monitorsettings.MonitorSettings {
	return monitorsettings.MonitorSettings(s)
}

// TestPromotionThresholds pins the sample counts Rule 3, Rule 5 and the
// trial rule require, for the default settings and for intervals and
// windows at the edges of the allowed range (the minimums, and intervals as
// long as or longer than their window). The values are worked out by hand
// from the formula in README.md: min(floor, ceil(0.8 × window/interval)),
// at least 8, with floor 32 for testing → active and 9 for candidate →
// testing.
func TestPromotionThresholds(t *testing.T) {
	tests := []struct {
		name              string
		intervalTesting   time.Duration
		sampleWindow      time.Duration
		intervalCandidate time.Duration
		candidateWindow   time.Duration
		wantActive        int64 // testing -> active
		wantTesting       int64 // candidate -> testing
	}{
		{
			name:       "defaults",
			wantActive: 32, // 30m over 24h: 48 samples, 39 capped at 32
			// 2h over 72h: 36 samples, 29 capped at 9
			wantTesting: 9,
		},
		{
			name:              "minimum intervals",
			intervalTesting:   time.Minute,      // 1440 samples
			intervalCandidate: 10 * time.Minute, // 432 samples
			wantActive:        32,
			wantTesting:       9,
		},
		{
			name:              "minimum intervals and windows",
			intervalTesting:   time.Minute, // 60 samples, 48
			sampleWindow:      time.Hour,
			intervalCandidate: 10 * time.Minute, // 6 samples, 5
			candidateWindow:   time.Hour,
			wantActive:        32,
			wantTesting:       8,
		},
		{
			name:            "default intervals, minimum windows",
			sampleWindow:    time.Hour, // 2 samples
			candidateWindow: time.Hour, // 0 samples
			wantActive:      8,
			wantTesting:     8,
		},
		{
			name:              "between the floors",
			intervalTesting:   45 * time.Minute, // 32 samples, 26
			intervalCandidate: 8 * time.Hour,    // 9 samples, 8
			wantActive:        26,
			wantTesting:       8,
		},
		{
			name:              "intervals as long as the windows",
			intervalTesting:   24 * time.Hour,
			intervalCandidate: 72 * time.Hour,
			wantActive:        8,
			wantTesting:       8,
		},
		{
			name:              "intervals longer than the windows",
			intervalTesting:   48 * time.Hour,
			intervalCandidate: 96 * time.Hour,
			wantActive:        8,
			wantTesting:       8,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := monitorsettings.MonitorSettings{
				IntervalTesting:   timeutil.Duration{Duration: tt.intervalTesting},
				SampleWindow:      timeutil.Duration{Duration: tt.sampleWindow},
				IntervalCandidate: timeutil.Duration{Duration: tt.intervalCandidate},
				CandidateWindow:   timeutil.Duration{Duration: tt.candidateWindow},
			}.WithDefaults()
			sl := &Selector{log: slog.Default(), settings: staticSettings(s)}

			if got := sl.testingToActive().minCount; got != tt.wantActive {
				t.Errorf("rule 3 minCount = %d, want %d", got, tt.wantActive)
			}
			if got := sl.candidateToTesting().minCount; got != tt.wantTesting {
				t.Errorf("rule 5 minCount = %d, want %d", got, tt.wantTesting)
			}
			if got := sl.trialInputFor(1, nil, nil, false, nil, nil, nil).minCount; got != tt.wantTesting {
				t.Errorf("trial rule minCount = %d, want %d", got, tt.wantTesting)
			}
		})
	}
}
