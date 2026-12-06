package selector

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	shared "go.ntppool.org/common/config/monitorsettings"
	"go.ntppool.org/monitor/monitorsettings"
	"go.ntppool.org/monitor/ntpdb"
)

// maxReserveMovesPerReview limits how many candidates the trial rule moves
// to reserve in one review of a server (trial rules 1-3). A server that
// has many candidates past their trial is brought down to the pool over a
// few reviews; it is a change-limit group of its own.
const maxReserveMovesPerReview = 20

// Reasons for the status changes of the trial rule.
const (
	reasonReserveBlocked = "reserve: blocked"
	reasonTrialEnd       = "trial_end"
	reasonTrialStart     = "trial_start"
)

// trialInput is what the trial rule needs to know about one server.
type trialInput struct {
	serverID int64
	// candidates and reserves are the rows of the server in those statuses
	// that no earlier rule of this review changed, candidates ranked best
	// first.
	candidates, reserves []evaluatedMonitor
	// live are the rows that are active or testing once the changes of the
	// earlier rules are made.
	live []evaluatedMonitor
	// demoted are the rows that an earlier rule of this review moved to
	// candidate (rule 1 blocking, rule 2.5 excess testing monitors). They
	// aren't in candidates, so they don't count toward the shortfall, but
	// they hold their network and account on the server and count in the
	// spread caps.
	demoted []evaluatedMonitor
	// target is the number of candidates a server should have: the pool
	// plus the trials running at once.
	target int
	// accountLimits are the per-server limits of the server's accounts.
	accountLimits map[int64]*accountLimit
	// nearness maps the monitor ID of a reserve row to how near the monitor
	// is to the server: 2 same country, 1 same continent, 0 neither.
	nearness map[int64]int32
	// trialStartedRecently is set when a trial started within trial_every.
	trialStartedRecently bool
	// endedRecently are the monitors whose candidate row moved to reserve
	// within trial_every. They start no trial until then.
	endedRecently map[int64]bool
	now           time.Time
	// pool is the number of candidates a server keeps once trials end.
	pool int
	// window is the length of a trial.
	window time.Duration
	// minCount is the number of samples a candidate needs over the window to
	// stay.
	minCount int64
	// pick returns a random number in [0, n). Nil means rand.IntN.
	pick func(n int) int
}

// trialInputFor builds the trial rule's input from the rows of a review,
// leaving out the rows changed by the selection rules: a candidate changed
// there is neither moved to reserve nor counted in the pool.
func (sl *Selector) trialInputFor(serverID int64, evaluatedMonitors []evaluatedMonitor, changes []statusChange, trialStartedRecently bool, endedRecently map[int64]bool, accountLimits map[int64]*accountLimit, nearness map[int64]int32) trialInput {
	var candidates, reserves []evaluatedMonitor
	for _, em := range withoutChanged(evaluatedMonitors, changes) {
		switch em.monitor.ServerStatus {
		case ntpdb.ServerScoresStatusCandidate:
			candidates = append(candidates, em)
		case ntpdb.ServerScoresStatusReserve:
			reserves = append(reserves, em)
		}
	}

	// live and demoted by the status of each row once the changes are made;
	// a row that isn't a candidate now but is after the changes was moved.
	statusOf := statusAfter(changes)
	var live, demoted []evaluatedMonitor
	for _, em := range evaluatedMonitors {
		status := statusOf(em)
		switch {
		case inService(status):
			live = append(live, em)
		case status == ntpdb.ServerScoresStatusCandidate && em.monitor.ServerStatus != ntpdb.ServerScoresStatusCandidate:
			demoted = append(demoted, em)
		}
	}

	settings := sl.currentSettings()
	return trialInput{
		serverID:             serverID,
		candidates:           candidates,
		reserves:             reserves,
		live:                 live,
		demoted:              demoted,
		target:               shared.NewServerCandidates(settings.CandidatePool, settings.TrialEvery.Duration, settings.CandidateWindow.Duration),
		accountLimits:        accountLimits,
		nearness:             nearness,
		trialStartedRecently: trialStartedRecently,
		endedRecently:        endedRecently,
		now:                  time.Now(),
		pick:                 sl.pickReserve,
		pool:                 settings.CandidatePool,
		window:               settings.CandidateWindow.Duration,
		minCount:             monitorsettings.Derive(settings).CandidateRequired,
	}
}

// pastTrial reports whether a candidate has been a candidate for a whole
// trial. A row without a status_since is treated as still on trial, so the
// selector never ends a trial it can't date.
func (in trialInput) pastTrial(em evaluatedMonitor) bool {
	since := em.monitor.StatusSince
	return !since.IsZero() && in.now.Sub(since) >= in.window
}

// hasViolation reports whether a promotion of the row to testing would run
// into a constraint violation.
func hasViolation(em evaluatedMonitor) bool {
	return em.testingViolation != nil && em.testingViolation.Type != violationNone
}

// violates reports whether the row breaks a constraint in its current
// status.
func violates(em evaluatedMonitor) bool {
	return em.currentViolation != nil && em.currentViolation.Type != violationNone
}

// globallyLive reports whether the monitor is active or testing globally.
func globallyLive(em evaluatedMonitor) bool {
	g := em.monitor.GlobalStatus
	return g == ntpdb.MonitorsStatusActive || g == ntpdb.MonitorsStatusTesting
}

// leftToPause reports whether the row has a violation that can't change
// (same account, same subnet as the server); the pause logic pauses such a
// candidate in this review.
func leftToPause(em evaluatedMonitor) bool {
	return hasViolation(em) && isUnchangeableConstraint(em.testingViolation.Type)
}

// trialBlocked reports whether a candidate is blocked by its global status
// or a violation the selector can resolve by moving it. A row left to the
// pause logic isn't.
func trialBlocked(em evaluatedMonitor) bool {
	if hasViolation(em) {
		return !leftToPause(em)
	}
	return !globallyLive(em)
}

// eligibleForTrial reports whether a reserve row can start a trial.
func eligibleForTrial(em evaluatedMonitor) bool {
	return !hasViolation(em) && globallyLive(em) && !em.monitor.Silent
}

// applyTrialRule moves candidates to reserve and starts trials. Only
// candidates and reserve rows are looked at, and only from the status log
// and the sample counts, so a server with every candidate unhealthy keeps
// its pool.
//
//  1. a candidate that is blocked (global status, changeable violation)
//  2. a candidate past its trial with fewer than minCount samples, last
//     ranked first
//  3. candidates past their trial beyond the pool, last ranked first
//  4. a server short of its target by backfillMinShort candidates or more
//     (counted after rules 1-3) gets a batch of reserve rows as candidates
//     (pickBatch): a third at random, the rest nearby, and spread over
//     networks and accounts. The batch isn't held back by trial_every.
//     Otherwise, or when the spread caps refuse every eligible row, one
//     random reserve row becomes a candidate when no trial started within
//     trial_every; it isn't held to the caps. Never a row of a silent
//     monitor, nor of a monitor whose candidate row moved to reserve
//     within trial_every.
//
// Rules 1-3 share maxReserveMovesPerReview. A batch is a change group of
// its own.
func (sl *Selector) applyTrialRule(ctx context.Context, in trialInput) []statusChange {
	var changes []statusChange
	moved := make(map[int64]bool)

	move := func(em evaluatedMonitor, reason string) {
		moved[em.monitor.ID] = true
		changes = append(changes, statusChange{
			monitorID:  em.monitor.ID,
			fromStatus: ntpdb.ServerScoresStatusCandidate,
			toStatus:   ntpdb.ServerScoresStatusReserve,
			reason:     reason,
		})
	}
	room := func() bool { return len(changes) < maxReserveMovesPerReview }

	// Rule 1
	for _, em := range in.candidates {
		if !room() {
			break
		}
		if trialBlocked(em) {
			move(em, reasonReserveBlocked)
		}
	}

	// A row left to the pause logic is neither moved by rules 2-3 nor
	// counted in the pool.
	judged := func(em evaluatedMonitor) bool {
		return !moved[em.monitor.ID] && in.pastTrial(em) && !leftToPause(em)
	}

	// Rule 2, last ranked first: when more rows have too few samples than
	// the cap allows, the better ranked ones wait for a later review, and
	// meanwhile get the probes the rows moved now leave over.
	for i := len(in.candidates) - 1; i >= 0 && room(); i-- {
		if em := in.candidates[i]; judged(em) && em.monitor.Count < in.minCount {
			move(em, reasonTrialEnd)
		}
	}

	// The candidates past their trial that stay, best first, for rule 3. A
	// row with too few samples the cap left is not among them, but rule 3
	// moves nothing then: the cap is used up.
	var kept []evaluatedMonitor
	for _, em := range in.candidates {
		if judged(em) && em.monitor.Count >= in.minCount {
			kept = append(kept, em)
		}
	}

	// Rule 3
	for i := len(kept) - 1; i >= in.pool && room(); i-- {
		move(kept[i], reasonTrialEnd)
	}

	// The candidates that stay: held are all of them, which count in the
	// spread caps; remaining leaves out the rows left to the pause logic,
	// for the shortfall. A row left to pause keeps its network and account
	// until it is paused.
	var held, remaining []evaluatedMonitor
	for _, em := range in.candidates {
		if moved[em.monitor.ID] {
			continue
		}
		held = append(held, em)
		if !leftToPause(em) {
			remaining = append(remaining, em)
		}
	}

	var eligible []evaluatedMonitor
	for _, em := range in.reserves {
		if eligibleForTrial(em) && !in.endedRecently[em.monitor.ID] {
			eligible = append(eligible, em)
		}
	}
	pick := in.pick
	if pick == nil {
		pick = rand.IntN
	}

	// Rule 4
	start := func(em evaluatedMonitor, reason string) {
		changes = append(changes, statusChange{
			monitorID:  em.monitor.ID,
			fromStatus: ntpdb.ServerScoresStatusReserve,
			toStatus:   ntpdb.ServerScoresStatusCandidate,
			reason:     reason,
		})
	}
	batched := false
	if short := in.target - len(remaining); short >= backfillMinShort {
		caps := newSpreadCaps(slices.Concat(in.live, in.demoted, held), in.accountLimits)
		batch := pickBatch(short, eligible, caps, in.nearness, pick)
		var kinds [pickOther + 1]int
		for _, p := range batch.picks {
			kinds[p.kind]++
			start(p.em, p.kind.reason())
		}
		batched = len(batch.picks) > 0
		if batched {
			sl.log.InfoContext(ctx, "trial rule: backfill",
				slog.Int64("server_id", in.serverID),
				slog.Int("target", in.target),
				slog.Int("candidates", len(remaining)),
				slog.Int("short", short),
				slog.Int("eligible", len(eligible)),
				slog.Int("random", kinds[pickRandom]),
				slog.Int("country", kinds[pickCountry]),
				slog.Int("continent", kinds[pickContinent]),
				slog.Int("other", kinds[pickOther]),
				slog.Int("skipped_network", batch.skippedNetwork),
				slog.Int("skipped_account", batch.skippedAccount))
		}
	}
	// The single start, also when the spread caps refused every eligible
	// row for the batch: it isn't held to the caps
	if !batched && !in.trialStartedRecently && len(eligible) > 0 {
		start(eligible[pick(len(eligible))], reasonTrialStart)
	}

	if len(changes) > 0 {
		sl.log.DebugContext(ctx, "trial rule",
			slog.Int("candidates", len(in.candidates)),
			slog.Int("reserves", len(in.reserves)),
			slog.Int("changes", len(changes)))
	}
	return changes
}
