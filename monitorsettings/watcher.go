package monitorsettings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	shared "go.ntppool.org/common/config/monitorsettings"
)

// Querier is the minimum DB surface the Watcher needs. Both ntpdb.Queries
// and ntpdb.QuerierTx satisfy it.
type Querier interface {
	GetSystemSetting(ctx context.Context, key string) ([]byte, error)
}

// RefreshInterval is the nominal cadence for background re-reads of the
// system_settings row. The actual sleep is jittered up to RefreshJitter.
const (
	RefreshInterval = time.Hour
	RefreshJitter   = 10 * time.Minute
)

// Watcher caches MonitorSettings and refreshes them from system_settings
// on a background ticker. Concurrent forced refreshes are coalesced via
// singleflight.
type Watcher struct {
	q   Querier
	log *slog.Logger

	mu       sync.RWMutex
	current  MonitorSettings
	loadedAt time.Time

	// findings are the Check results of the last load, logged again only
	// when they change. Only refresh touches them, under sf or in
	// NewWatcher before the refresh goroutine starts.
	findings []Finding
	// logged are the values of the last load as logged, to log only the
	// changed ones after. Only refresh touches them, like findings.
	logged []loggedValue

	sf singleflight.Group
}

// NewWatcher loads settings synchronously once, starts a background refresh
// goroutine, and returns the watcher. Returns an error only if the initial
// load fails in a way that isn't recoverable by falling back to defaults.
func NewWatcher(ctx context.Context, q Querier, log *slog.Logger) (*Watcher, error) {
	if log == nil {
		log = slog.Default()
	}
	w := &Watcher{q: q, log: log}
	if err := w.refresh(ctx, true); err != nil {
		return nil, fmt.Errorf("initial monitor settings load: %w", err)
	}
	go w.run(ctx)
	return w, nil
}

// Current returns a snapshot of the cached settings (with defaults applied).
func (w *Watcher) Current() MonitorSettings {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.current
}

// LoadedAt returns the time of the most recent successful refresh.
func (w *Watcher) LoadedAt() time.Time {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.loadedAt
}

// Refresh forces an immediate re-read. Concurrent callers share a single
// DB query via singleflight.
func (w *Watcher) Refresh(ctx context.Context) error {
	_, err, _ := w.sf.Do("refresh", func() (any, error) {
		return nil, w.refresh(ctx, false)
	})
	return err
}

func (w *Watcher) refresh(ctx context.Context, initial bool) error {
	raw, err := w.q.GetSystemSetting(ctx, shared.SettingsKey)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	parsed, fields, perr := shared.Inspect(raw)
	if perr != nil {
		if !initial {
			// Keep last-known-good settings rather than silently reverting to defaults.
			return perr
		}
		w.log.WarnContext(
			ctx, "could not parse monitor settings; using defaults",
			slog.String("err", perr.Error()),
			slog.String("raw", string(raw)),
		)
	}
	fresh := parsed.WithDefaults()

	w.mu.Lock()
	w.current = fresh
	w.loadedAt = time.Now()
	w.mu.Unlock()

	logFields := fields
	if perr != nil {
		// log the defaults' fields
		var err error
		if _, logFields, err = shared.Inspect(nil); err != nil {
			return err
		}
	}
	logged := loggedValues(logFields, fresh)
	if initial {
		w.logLoaded(ctx, logged, fresh)
	} else {
		w.logChange(ctx, w.logged, logged, fresh)
	}
	w.logged = logged

	findings := Check(fields, fresh, nil)
	if initial || !slices.Equal(findings, w.findings) {
		w.logFindings(ctx, findings)
	}
	w.findings = findings
	return nil
}

// logFindings logs each problem of the stored settings, so a value the
// selector replaces with its default shows up in the log.
func (w *Watcher) logFindings(ctx context.Context, findings []Finding) {
	for _, f := range findings {
		level := slog.LevelWarn
		if f.Severity == SeverityError {
			level = slog.LevelError
		}
		w.log.Log(ctx, level, "monitor settings problem", slog.String("problem", f.Message))
	}
}

// loggedValue is a setting or derived value as the watcher logs it.
type loggedValue struct {
	key, value string
}

// loggedValues returns every known key of fields with the value the
// selector uses, then the sample counts derived from s.
func loggedValues(fields []shared.Field, s MonitorSettings) []loggedValue {
	d := Derive(s)
	values := make([]loggedValue, 0, len(fields)+3)
	for _, f := range fields {
		if f.Problem == shared.ProblemUnknownKey {
			continue
		}
		values = append(values, loggedValue{f.Key, f.Value})
	}
	return append(values,
		loggedValue{"max_samples_in_window", strconv.FormatInt(d.TestingMaxSamples, 10)},
		loggedValue{"min_count_for_active", strconv.FormatInt(d.TestingRequired, 10)},
		loggedValue{"min_count_for_testing", strconv.FormatInt(d.CandidateRequired, 10)},
	)
}

func (w *Watcher) logLoaded(ctx context.Context, values []loggedValue, s MonitorSettings) {
	attrs := make([]slog.Attr, 0, len(values))
	for _, v := range values {
		attrs = append(attrs, slog.String(v.key, v.value))
	}
	w.log.LogAttrs(ctx, slog.LevelInfo, "monitor settings loaded", attrs...)
	w.warnDegraded(ctx, s)
}

// logChange logs the values that differ between prev and fresh.
func (w *Watcher) logChange(ctx context.Context, prev, fresh []loggedValue, s MonitorSettings) {
	before := make(map[string]string, len(prev))
	for _, v := range prev {
		before[v.key] = v.value
	}
	var attrs []slog.Attr
	for _, v := range fresh {
		if old, ok := before[v.key]; !ok || old != v.value {
			attrs = append(attrs, slog.String("prev_"+v.key, old), slog.String("new_"+v.key, v.value))
		}
	}
	if len(attrs) == 0 {
		return
	}
	w.log.LogAttrs(ctx, slog.LevelInfo, "monitor settings changed", attrs...)
	w.warnDegraded(ctx, s)
}

// warnDegraded warns when interval_testing leaves fewer samples in
// sample_window than the historical threshold.
func (w *Watcher) warnDegraded(ctx context.Context, s MonitorSettings) {
	d := Derive(s)
	if d.TestingMaxSamples < HistoricalMinForActive {
		w.log.WarnContext(
			ctx,
			"interval_testing too long for historical 32-sample threshold; using degraded dynamic threshold",
			slog.Duration("interval_testing", s.IntervalTesting.Duration),
			slog.Duration("sample_window", s.SampleWindow.Duration),
			slog.Int64("max_samples_in_window", d.TestingMaxSamples),
			slog.Int64("dynamic_threshold", d.TestingRequired),
		)
	}
}

func (w *Watcher) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(nextDelay()):
		}
		if err := w.Refresh(ctx); err != nil {
			w.log.WarnContext(
				ctx, "monitor settings refresh failed",
				slog.String("err", err.Error()),
			)
		}
	}
}

func nextDelay() time.Duration {
	if RefreshJitter <= 0 {
		return RefreshInterval
	}
	return RefreshInterval + time.Duration(rand.Int64N(int64(RefreshJitter)))
}
