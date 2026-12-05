package cmd

import (
	"context"
	"log/slog"
	"time"

	"github.com/cenkalti/backoff/v5"

	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
)

const (
	// defaultIdleInitialDelay is the first wait after an empty batch when
	// the API sends no idle_initial_delay_ms.
	defaultIdleInitialDelay = 3 * time.Second
	// defaultErrorInitialDelay is the first wait after a failed attempt.
	defaultErrorInitialDelay = 3 * time.Second
	// maxPollBackoff caps the GetServers idle and error backoff.
	maxPollBackoff = 2 * time.Minute
	// maxPollHint is the largest poll hint the agent uses from the API. An
	// idle start above the backoff cap would not be a backoff.
	maxPollHint = maxPollBackoff
	// errorEpisodeBudget is how long consecutive errors back off before
	// the error sequence starts over.
	errorEpisodeBudget = 15 * time.Minute

	pollBackoffMultiplier = 1.5
	pollBackoffJitter     = 0.3
)

// pollOutcome is how a GetServers attempt ended.
type pollOutcome string

const (
	pollEmpty pollOutcome = "empty"
	pollWork  pollOutcome = "work"
	pollError pollOutcome = "error"
)

// pollResult describes one GetServers attempt. doMonitorBatch returns it
// with any error, so a batch that fails after the handout still reports
// HasWork and its hints.
type pollResult struct {
	// StartedAt is when the GetServers call started.
	StartedAt time.Time
	// Count is the number of results submitted.
	Count int
	// HasWork is set when GetServers handed out servers with a valid
	// configuration and batch ID.
	HasWork bool
	// IdleInitialDelay is the API's first idle wait; zero when absent.
	IdleInitialDelay time.Duration
	// MinPollInterval is the API's least time between GetServers starts
	// after a partial batch; zero when absent.
	MinPollInterval time.Duration
}

func (r pollResult) outcome(err error) pollOutcome {
	switch {
	case err != nil:
		return pollError
	case r.HasWork:
		return pollWork
	default:
		return pollEmpty
	}
}

// pollHints returns the valid poll hints in resp. It logs and drops a hint
// over maxPollHint or one sent with the wrong kind of batch.
func pollHints(ctx context.Context, log *slog.Logger, resp *apiv2.GetServersResponse) (idle, minPoll time.Duration) {
	hasWork := len(resp.GetServers()) > 0
	hint := func(name string, ms uint32, wantWork bool) time.Duration {
		if ms == 0 {
			return 0
		}
		d := time.Duration(ms) * time.Millisecond
		switch {
		case hasWork != wantWork:
			log.WarnContext(ctx, "ignoring poll hint sent with the wrong kind of batch", "hint", name, "value", d, "servers", len(resp.GetServers()))
			return 0
		case d > maxPollHint:
			log.WarnContext(ctx, "ignoring oversized poll hint", "hint", name, "value", d, "max", maxPollHint)
			return 0
		}
		return d
	}
	return hint("idle_initial_delay_ms", resp.GetIdleInitialDelayMs(), false),
		hint("min_poll_interval_ms", resp.GetMinPollIntervalMs(), true)
}

func newPollBackoff(initial time.Duration, jitter float64) *backoff.ExponentialBackOff {
	return &backoff.ExponentialBackOff{
		InitialInterval:     initial,
		RandomizationFactor: jitter,
		Multiplier:          pollBackoffMultiplier,
		MaxInterval:         maxPollBackoff,
	}
}

// pollSchedule decides when one IP family polls GetServers next. Empty
// batches back off from the idle start until a work handout; errors back
// off separately and leave the idle sequence alone.
type pollSchedule struct {
	jitter float64

	idle *backoff.ExponentialBackOff // nil outside an idle sequence

	errs     *backoff.ExponentialBackOff // nil outside an error episode
	errStart time.Time                   // start of the current error episode

	// expired is set when the last next call ended an error episode.
	expired bool
}

func newPollSchedule() *pollSchedule {
	return &pollSchedule{jitter: pollBackoffJitter}
}

// reset ends the idle sequence and the error episode.
func (s *pollSchedule) reset() {
	s.idle = nil
	s.errs = nil
}

// next returns when to start the next GetServers call after an attempt
// that ended at now.
func (s *pollSchedule) next(now time.Time, result pollResult, err error) time.Time {
	s.expired = false

	deadline := now
	if result.HasWork {
		s.idle = nil
		deadline = later(deadline, result.StartedAt.Add(result.MinPollInterval))
	}

	if err != nil {
		if s.errs == nil {
			s.errs = newPollBackoff(defaultErrorInitialDelay, s.jitter)
			s.errStart = now
		}
		wait := s.errs.NextBackOff()
		if now.Sub(s.errStart)+wait > errorEpisodeBudget {
			s.errs = nil
			s.expired = true
			return deadline
		}
		return later(deadline, now.Add(wait))
	}

	s.errs = nil

	if result.HasWork {
		return deadline
	}

	if s.idle == nil {
		initial := result.IdleInitialDelay
		if initial <= 0 {
			initial = defaultIdleInitialDelay
		}
		s.idle = newPollBackoff(initial, s.jitter)
	}
	return now.Add(s.idle.NextBackOff())
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// sleepUntil waits until t. It returns false if ctx ends first.
func sleepUntil(ctx context.Context, t time.Time) bool {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// pollSampler records the seconds between GetServers starts of one IP
// family, by how the earlier attempt ended.
type pollSampler struct {
	record func(seconds float64, previous pollOutcome)

	last    time.Time   // start of the previous attempt; zero after a pause
	outcome pollOutcome // how it ended; empty until it returns
}

// start is called just before GetServers.
func (s *pollSampler) start(t time.Time) {
	if !s.last.IsZero() && s.outcome != "" {
		s.record(t.Sub(s.last).Seconds(), s.outcome)
	}
	s.last = t
	s.outcome = ""
}

// finish records how the attempt that called start ended.
func (s *pollSampler) finish(o pollOutcome) {
	s.outcome = o
}

// pause drops the pending sample.
func (s *pollSampler) pause() {
	s.last = time.Time{}
	s.outcome = ""
}

type localClock interface {
	Check(ctx context.Context) bool
	NextCheckIn() time.Duration
}

// pollLoop runs the GetServers attempts for one IP family.
type pollLoop struct {
	log      *slog.Logger
	once     bool
	schedule *pollSchedule
	sampler  *pollSampler

	now        func() time.Time
	sleepUntil func(ctx context.Context, t time.Time) bool
	// gates waits while the family is inactive or MQTT takeover backoff
	// is active. paused reports whether it waited; ok is false when ctx
	// ended.
	gates                 func(ctx context.Context) (paused, ok bool)
	localOK               localClock
	reportLocalCheckPause func(paused bool)
	batch                 func(ctx context.Context, onPollStart func(time.Time)) (pollResult, error)
}

func (p *pollLoop) run(ctx context.Context) error {
	var deadline time.Time
	for {
		if !p.sleepUntil(ctx, deadline) {
			return nil
		}

		paused, ok := p.gates(ctx)
		if !ok {
			return nil
		}
		if paused {
			p.pause()
			continue
		}

		localOK := p.localOK.Check(ctx)
		if p.reportLocalCheckPause != nil {
			p.reportLocalCheckPause(!localOK)
		}
		if !localOK {
			wait := p.localOK.NextCheckIn()
			p.log.WarnContext(ctx, "local clock might not be okay", "waiting", wait.Round(time.Second).String())
			if !p.sleepUntil(ctx, p.now().Add(wait)) {
				p.log.DebugContext(ctx, "localOK context done")
				return nil
			}
			if p.once {
				p.log.InfoContext(ctx, "asked to only run once")
				return nil
			}
			p.pause()
			continue
		}

		result, err := p.batch(ctx, p.sampler.start)
		p.sampler.finish(result.outcome(err))
		if err == nil && result.Count > 0 {
			p.log.InfoContext(ctx, "batch processing", "count", result.Count)
		}

		deadline = p.schedule.next(p.now(), result, err)
		if p.schedule.expired {
			if p.once {
				p.log.ErrorContext(ctx, "errors continued past the retry budget, giving up", "budget", errorEpisodeBudget)
				return nil
			}
			p.log.ErrorContext(ctx, "errors continued past the retry budget, starting a new error sequence", "budget", errorEpisodeBudget)
		}
		if p.once && err == nil {
			p.log.InfoContext(ctx, "asked to only run once")
			return nil
		}
	}
}

// pause starts the schedule over and drops the pending cadence sample
// after the loop waited on a gate.
func (p *pollLoop) pause() {
	p.schedule.reset()
	p.sampler.pause()
}
