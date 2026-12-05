package cmd

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"go.ntppool.org/monitor/client/config"
	"go.ntppool.org/monitor/client/config/checkconfig"
	apiv2 "go.ntppool.org/monitor/gen/monitor/v2"
	apiv2connect "go.ntppool.org/monitor/gen/monitor/v2/monitorv2connect"
)

var (
	t0      = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	errPoll = errors.New("rpc failed")
)

// step is one completed attempt fed to a pollSchedule: the attempt ends
// at offset from t0.
type step struct {
	name     string
	end      time.Duration
	result   pollResult
	err      error
	wantWait time.Duration
}

func runSteps(t *testing.T, s *pollSchedule, steps []step) {
	t.Helper()
	for _, st := range steps {
		now := t0.Add(st.end)
		got := s.next(now, st.result, st.err).Sub(now)
		if got != st.wantWait {
			t.Errorf("%s: wait = %v, want %v", st.name, got, st.wantWait)
		}
	}
}

func work(started time.Duration, minPoll time.Duration) pollResult {
	return pollResult{StartedAt: t0.Add(started), Count: 5, HasWork: true, MinPollInterval: minPoll}
}

func empty(idle time.Duration) pollResult {
	return pollResult{StartedAt: t0, IdleInitialDelay: idle}
}

func TestPollSchedule(t *testing.T) {
	tests := []struct {
		name  string
		steps []step
	}{
		{"partial batch finishing before the floor waits for it", []step{
			{"done at 7s", 7 * time.Second, work(0, 10*time.Second), nil, 3 * time.Second},
		}},
		{"partial batch finishing after the floor polls at once", []step{
			{"done at 12s", 12 * time.Second, work(0, 10*time.Second), nil, 0},
		}},
		{"full batch polls at once", []step{
			{"done", 7 * time.Second, work(0, 0), nil, 0},
		}},
		{"failed partial batch honors the later floor", []step{
			{"failed at 1s", time.Second, work(0, 10*time.Second), errPoll, 9 * time.Second},
		}},
		{"server idle start, later hint ignored until work", []step{
			{"empty 5s hint", 0, empty(5 * time.Second), nil, 5 * time.Second},
			{"empty 8s hint ignored", 0, empty(8 * time.Second), nil, 7500 * time.Millisecond},
			{"empty no hint", 0, empty(0), nil, 11250 * time.Millisecond},
			{"work resets", 0, work(0, 0), nil, 0},
			{"empty 8s hint accepted", 0, empty(8 * time.Second), nil, 8 * time.Second},
		}},
		{"absent hint uses 3s", []step{
			{"empty", 0, empty(0), nil, 3 * time.Second},
			{"empty", 0, empty(0), nil, 4500 * time.Millisecond},
		}},
		{"error during saturated idle keeps idle", append(saturate(), []step{
			{"error", 0, pollResult{StartedAt: t0}, errPoll, 3 * time.Second},
			{"empty", 0, empty(0), nil, maxPollBackoff},
		}...)},
		{"work then a new idle sequence", append(saturate(), []step{
			{"work", 0, work(0, 0), nil, 0},
			{"empty", 0, empty(0), nil, 3 * time.Second},
		}...)},
		{"failed submission resets idle", append(saturate(), []step{
			{"work failed", 0, work(0, 0), errPoll, 3 * time.Second},
			{"empty", 0, empty(0), nil, 3 * time.Second},
		}...)},
		{"success clears error backoff", []step{
			{"error", 0, pollResult{}, errPoll, 3 * time.Second},
			{"error", 0, pollResult{}, errPoll, 4500 * time.Millisecond},
			{"empty", 0, empty(0), nil, 3 * time.Second},
			{"error", 0, pollResult{}, errPoll, 3 * time.Second},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runSteps(t, &pollSchedule{}, tt.steps)
		})
	}
}

// saturate returns enough empty responses to reach the idle cap.
func saturate() []step {
	var steps []step
	wait := 3 * time.Second
	for range 12 {
		steps = append(steps, step{"saturating", 0, empty(0), nil, wait})
		wait = min(time.Duration(float64(wait)*1.5), maxPollBackoff)
	}
	return steps
}

func TestPollScheduleIdleStaysCapped(t *testing.T) {
	s := &pollSchedule{}
	now := t0
	var last time.Duration
	for now.Sub(t0) < 2*time.Hour {
		next := s.next(now, empty(0), nil)
		last = next.Sub(now)
		if last > maxPollBackoff {
			t.Fatalf("wait %v at %v exceeds %v", last, now.Sub(t0), maxPollBackoff)
		}
		now = next
	}
	if last != maxPollBackoff {
		t.Errorf("wait after 2h of empty responses = %v, want %v", last, maxPollBackoff)
	}
}

func TestPollScheduleErrorEpisode(t *testing.T) {
	s := &pollSchedule{}
	runSteps(t, s, saturate())

	now := t0
	expired := false
	for range 100 {
		next := s.next(now, pollResult{StartedAt: now}, errPoll)
		if s.expired {
			expired = true
			if next != now {
				t.Fatalf("expired episode waits %v, want 0", next.Sub(now))
			}
			// It ends when the next wait, at most the cap, would cross
			// the budget.
			if ran := now.Sub(t0); ran > errorEpisodeBudget || ran <= errorEpisodeBudget-maxPollBackoff {
				t.Fatalf("episode ran %v, want within %v of %v", ran, maxPollBackoff, errorEpisodeBudget)
			}
			break
		}
		now = next
	}
	if !expired {
		t.Fatal("error episode never expired")
	}

	if got := s.next(now, pollResult{StartedAt: now}, errPoll).Sub(now); got != 3*time.Second {
		t.Errorf("first error of a new episode waits %v, want 3s", got)
	}
	if got := s.next(now, empty(0), nil).Sub(now); got != maxPollBackoff {
		t.Errorf("idle after error episode waits %v, want %v (idle kept)", got, maxPollBackoff)
	}
}

func TestPollScheduleReset(t *testing.T) {
	s := &pollSchedule{}
	runSteps(t, s, saturate())
	s.next(t0, pollResult{}, errPoll)
	s.next(t0, pollResult{}, errPoll)
	s.reset()
	runSteps(t, s, []step{
		{"error after reset", 0, pollResult{}, errPoll, 3 * time.Second},
		{"empty after reset", 0, empty(0), nil, 3 * time.Second},
	})
}

func TestPollScheduleJitterBounds(t *testing.T) {
	s := newPollSchedule()
	now := t0
	lo, hi := time.Duration(1<<62), time.Duration(0)
	for i := range 500 {
		wait := s.next(now, empty(0), nil).Sub(now)
		if i < 20 {
			continue // still growing toward the cap
		}
		if wait < 84*time.Second || wait > 156*time.Second {
			t.Fatalf("capped idle wait %v outside 84s to 156s", wait)
		}
		lo, hi = min(lo, wait), max(hi, wait)
	}
	// 480 draws from ±30% around 120s spread well past ±10s; without
	// jitter every wait would be exactly 120s.
	if lo > 110*time.Second || hi < 130*time.Second {
		t.Errorf("capped idle waits span %v to %v, want jitter around 120s", lo, hi)
	}

	s.next(now, pollResult{}, errPoll)
	if s.errs.RandomizationFactor != pollBackoffJitter {
		t.Errorf("error backoff jitter = %v, want %v", s.errs.RandomizationFactor, pollBackoffJitter)
	}
}

func TestPollHints(t *testing.T) {
	servers := []*apiv2.Server{{}}
	tests := []struct {
		name        string
		resp        *apiv2.GetServersResponse
		wantIdle    time.Duration
		wantMinPoll time.Duration
	}{
		{"absent", &apiv2.GetServersResponse{}, 0, 0},
		{"idle on empty", &apiv2.GetServersResponse{IdleInitialDelayMs: 5000}, 5 * time.Second, 0},
		{"idle at the limit", &apiv2.GetServersResponse{IdleInitialDelayMs: 120000}, 2 * time.Minute, 0},
		{"oversized idle", &apiv2.GetServersResponse{IdleInitialDelayMs: 120001}, 0, 0},
		{"min poll on empty is misplaced", &apiv2.GetServersResponse{MinPollIntervalMs: 5000}, 0, 0},
		{"min poll on work", &apiv2.GetServersResponse{Servers: servers, MinPollIntervalMs: 10000}, 0, 10 * time.Second},
		{"oversized min poll", &apiv2.GetServersResponse{Servers: servers, MinPollIntervalMs: 200000}, 0, 0},
		{"idle on work is misplaced", &apiv2.GetServersResponse{Servers: servers, IdleInitialDelayMs: 5000}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idle, minPoll := pollHints(t.Context(), slog.Default(), tt.resp)
			if idle != tt.wantIdle || minPoll != tt.wantMinPoll {
				t.Errorf("pollHints = (%v, %v), want (%v, %v)", idle, minPoll, tt.wantIdle, tt.wantMinPoll)
			}
		})
	}
}

type serversHandler struct {
	apiv2connect.UnimplementedMonitorServiceHandler
	resp *apiv2.GetServersResponse
}

func (h *serversHandler) GetServers(context.Context, *apiv2.GetServersRequest) (*apiv2.GetServersResponse, error) {
	return h.resp, nil
}

func TestDoMonitorBatchHints(t *testing.T) {
	tests := []struct {
		name     string
		resp     *apiv2.GetServersResponse
		wantIdle time.Duration
	}{
		{"idle hint", &apiv2.GetServersResponse{IdleInitialDelayMs: 5000}, 5 * time.Second},
		{"oversized idle hint ignored", &apiv2.GetServersResponse{IdleInitialDelayMs: 300000}, 0},
		{"misplaced min poll ignored", &apiv2.GetServersResponse{MinPollIntervalMs: 5000}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := connect.NewServer()
			apiv2connect.RegisterMonitorServiceHandler(srv, &serversHandler{resp: tt.resp})
			client := apiv2connect.NewMonitorServiceClient(connect.NewClient(connectinprocess.New(srv)))

			ip := netip.MustParseAddr("192.0.2.1")
			var started time.Time
			cmd := &monitorCmd{}
			result, err := cmd.doMonitorBatch(t.Context(), config.IPConfig{IP: &ip}, client,
				checkconfig.NewConfigger(nil), func(t time.Time) { started = t })
			if err != nil {
				t.Fatal(err)
			}
			if started.IsZero() || !result.StartedAt.Equal(started) {
				t.Errorf("StartedAt = %v, poll start hook got %v", result.StartedAt, started)
			}
			if result.HasWork || result.Count != 0 {
				t.Errorf("empty batch: HasWork=%v Count=%d", result.HasWork, result.Count)
			}
			if result.IdleInitialDelay != tt.wantIdle || result.MinPollInterval != 0 {
				t.Errorf("hints = (%v, %v), want (%v, 0)", result.IdleInitialDelay, result.MinPollInterval, tt.wantIdle)
			}
		})
	}
}

// fakeLoop drives a pollLoop with a fake clock and records what it does.
type fakeLoop struct {
	now     time.Time
	events  []string
	sleeps  []time.Duration
	clockOK []bool // localOK results, in order; then true
	paused  []bool // gate results, in order; then not paused
	results []fakeAttempt
	samples []sample
	cancel  context.CancelFunc
}

type fakeAttempt struct {
	result pollResult
	err    error
}

func (f *fakeLoop) loop(once bool) *pollLoop {
	return &pollLoop{
		log:      slog.Default(),
		once:     once,
		schedule: &pollSchedule{},
		sampler: &pollSampler{record: func(seconds float64, previous pollOutcome) {
			f.samples = append(f.samples, sample{seconds, previous})
		}},
		now: func() time.Time { return f.now },
		sleepUntil: func(ctx context.Context, t time.Time) bool {
			if ctx.Err() != nil {
				return false
			}
			if d := t.Sub(f.now); d > 0 {
				f.sleeps = append(f.sleeps, d)
				f.now = t
			}
			return true
		},
		gates: func(ctx context.Context) (bool, bool) {
			f.events = append(f.events, "gate")
			if len(f.paused) > 0 {
				p := f.paused[0]
				f.paused = f.paused[1:]
				if p {
					f.events = append(f.events, "paused")
				}
				return p, true
			}
			return false, true
		},
		localOK: f,
		batch: func(ctx context.Context, onPollStart func(time.Time)) (pollResult, error) {
			f.events = append(f.events, "batch")
			onPollStart(f.now)
			if len(f.results) == 0 {
				f.cancel()
				return pollResult{StartedAt: f.now}, nil
			}
			a := f.results[0]
			f.results = f.results[1:]
			a.result.StartedAt = f.now
			return a.result, a.err
		},
	}
}

// Check and NextCheckIn make fakeLoop the loop's localClock.
func (f *fakeLoop) Check(context.Context) bool {
	if len(f.clockOK) == 0 {
		return true
	}
	ok := f.clockOK[0]
	f.clockOK = f.clockOK[1:]
	if !ok {
		f.events = append(f.events, "clock-wait")
	}
	return ok
}

func (f *fakeLoop) NextCheckIn() time.Duration { return 30 * time.Second }

func TestPollLoop(t *testing.T) {
	workResult := pollResult{HasWork: true, Count: 3}
	tests := []struct {
		name       string
		once       bool
		clockOK    []bool
		paused     []bool
		results    []fakeAttempt
		wantEvents []string
		wantSleeps []time.Duration
	}{
		{
			name:       "once returns after empty",
			once:       true,
			results:    []fakeAttempt{{pollResult{}, nil}},
			wantEvents: []string{"gate", "batch"},
		},
		{
			name:       "once returns after work",
			once:       true,
			results:    []fakeAttempt{{workResult, nil}},
			wantEvents: []string{"gate", "batch"},
		},
		{
			name:       "once retries errors and checks gates before each retry",
			once:       true,
			results:    []fakeAttempt{{pollResult{}, errPoll}, {pollResult{}, errPoll}, {pollResult{}, nil}},
			wantEvents: []string{"gate", "batch", "gate", "batch", "gate", "batch"},
			wantSleeps: []time.Duration{3 * time.Second, 4500 * time.Millisecond},
		},
		{
			name:       "once local clock wait makes no RPC",
			once:       true,
			clockOK:    []bool{false},
			wantEvents: []string{"gate", "clock-wait"},
			wantSleeps: []time.Duration{30 * time.Second},
		},
		{
			name:       "local clock wait resets the schedule",
			clockOK:    []bool{true, true, false},
			results:    []fakeAttempt{{pollResult{}, nil}, {pollResult{}, nil}},
			wantEvents: []string{"gate", "batch", "gate", "batch", "gate", "clock-wait", "gate", "batch"},
			wantSleeps: []time.Duration{3 * time.Second, 4500 * time.Millisecond, 30 * time.Second},
		},
		{
			name:       "gate pause resets the schedule and rechecks gates",
			paused:     []bool{false, false, true},
			results:    []fakeAttempt{{pollResult{}, nil}, {pollResult{}, nil}, {pollResult{}, nil}},
			wantEvents: []string{"gate", "batch", "gate", "batch", "gate", "paused", "gate", "batch", "gate", "batch"},
			wantSleeps: []time.Duration{3 * time.Second, 4500 * time.Millisecond, 3 * time.Second},
		},
		{
			name:       "gate is checked before a retry during idle",
			paused:     []bool{false, false, true},
			results:    []fakeAttempt{{pollResult{}, nil}, {pollResult{}, errPoll}},
			wantEvents: []string{"gate", "batch", "gate", "batch", "gate", "paused", "gate", "batch"},
			wantSleeps: []time.Duration{3 * time.Second, 3 * time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &fakeLoop{now: t0, clockOK: tt.clockOK, paused: tt.paused, results: tt.results, cancel: cancel}
			if err := f.loop(tt.once).run(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.events, tt.wantEvents) {
				t.Errorf("events = %v, want %v", f.events, tt.wantEvents)
			}
			if !slices.Equal(f.sleeps, tt.wantSleeps) {
				t.Errorf("sleeps = %v, want %v", f.sleeps, tt.wantSleeps)
			}
		})
	}
}

func TestPollLoopReportsLocalCheckPauseAndRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeLoop{now: t0, clockOK: []bool{false, true}, cancel: cancel}
	loop := f.loop(false)
	loop.reportLocalCheckPause = func(paused bool) {
		if paused {
			f.events = append(f.events, "reported pause")
		} else {
			f.events = append(f.events, "reported recovery")
		}
	}
	if err := loop.run(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"gate", "clock-wait", "reported pause", "gate", "reported recovery", "batch"}
	if !slices.Equal(f.events, want) {
		t.Errorf("events = %v, want %v", f.events, want)
	}
}

func TestPollLoopOnceErrorEpisodeExpires(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeLoop{now: t0, cancel: cancel}
	for range 100 {
		f.results = append(f.results, fakeAttempt{pollResult{}, errPoll})
	}
	if err := f.loop(true).run(ctx); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("ran out of scripted errors; the error episode never ended")
	}
	if elapsed := f.now.Sub(t0); elapsed > errorEpisodeBudget || elapsed <= errorEpisodeBudget-maxPollBackoff {
		t.Errorf("retried for %v, want within %v of %v", elapsed, maxPollBackoff, errorEpisodeBudget)
	}
	if len(f.results) == 99 {
		t.Error("once mode did not retry")
	}
}

func TestSleepUntilCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if sleepUntil(ctx, start.Add(time.Hour)) {
		t.Error("sleepUntil returned true after cancel")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancel took %v to interrupt the timer", d)
	}
}

type sample struct {
	seconds  float64
	previous pollOutcome
}

func TestPollIntervalSamples(t *testing.T) {
	var got []sample
	s := &pollSampler{record: func(seconds float64, previous pollOutcome) {
		got = append(got, sample{seconds, previous})
	}}

	s.start(t0)
	if len(got) != 0 {
		t.Fatalf("first poll recorded %v", got)
	}
	s.finish(pollWork)
	s.start(t0.Add(10 * time.Second))
	s.finish(pollEmpty)
	s.start(t0.Add(13 * time.Second))
	s.finish(pollError)
	s.start(t0.Add(16 * time.Second))
	s.finish(pollEmpty)
	s.pause()
	s.start(t0.Add(100 * time.Second))
	s.finish(pollWork)
	s.start(t0.Add(101 * time.Second))

	want := []sample{{10, pollWork}, {3, pollEmpty}, {3, pollError}, {1, pollWork}}
	if !slices.Equal(got, want) {
		t.Errorf("samples = %v, want %v", got, want)
	}
}

func TestPollIntervalSamplesPerFamily(t *testing.T) {
	got := map[string][]sample{}
	sampler := func(family string) *pollSampler {
		return &pollSampler{record: func(seconds float64, previous pollOutcome) {
			got[family] = append(got[family], sample{seconds, previous})
		}}
	}
	v4, v6 := sampler("ipv4"), sampler("ipv6")

	v4.start(t0)
	v6.start(t0.Add(time.Second))
	v4.finish(pollWork)
	v6.finish(pollEmpty)
	v6.start(t0.Add(4 * time.Second))
	v4.start(t0.Add(5 * time.Second))
	v6.finish(pollError)
	v4.finish(pollEmpty)
	v4.start(t0.Add(7 * time.Second))
	v6.start(t0.Add(7 * time.Second))

	if want := []sample{{5, pollWork}, {2, pollEmpty}}; !slices.Equal(got["ipv4"], want) {
		t.Errorf("ipv4 samples = %v, want %v", got["ipv4"], want)
	}
	if want := []sample{{3, pollEmpty}, {3, pollError}}; !slices.Equal(got["ipv6"], want) {
		t.Errorf("ipv6 samples = %v, want %v", got["ipv6"], want)
	}
}

func TestPollLoopSamples(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeLoop{
		now:     t0,
		paused:  []bool{false, false, false, true},
		clockOK: []bool{true, true, true, true, false},
		results: []fakeAttempt{
			{pollResult{HasWork: true, MinPollInterval: 10 * time.Second}, nil},
			{pollResult{}, errPoll},
			{pollResult{}, nil},
			{pollResult{}, nil},
			{pollResult{}, nil},
		},
		cancel: cancel,
	}
	if err := f.loop(false).run(ctx); err != nil {
		t.Fatal(err)
	}
	// work, error and empty attempts each give a sample; the gate pause
	// and the local clock wait each drop the next one.
	want := []sample{{10, pollWork}, {3, pollError}, {3, pollEmpty}}
	if !slices.Equal(f.samples, want) {
		t.Errorf("samples = %v, want %v (events %v)", f.samples, want, f.events)
	}
}
