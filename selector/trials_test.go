package selector

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"go.ntppool.org/monitor/ntpdb"
)

const (
	testPool     = 30
	testWindow   = 72 * time.Hour
	testMinCount = int64(9)
)

var trialNow = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

type trialOpt func(*evaluatedMonitor)

func onTrial() trialOpt {
	return func(em *evaluatedMonitor) { em.monitor.StatusSince = trialNow.Add(-testWindow + time.Hour) }
}

func withCount(n int64) trialOpt {
	return func(em *evaluatedMonitor) {
		em.monitor.Count = n
		em.monitor.HasMetrics = n > 0
	}
}

func unhealthy() trialOpt {
	return func(em *evaluatedMonitor) { em.monitor.IsHealthy = false }
}

func withViolation(t constraintViolationType) trialOpt {
	return func(em *evaluatedMonitor) { em.testingViolation = &constraintViolation{Type: t} }
}

func silent() trialOpt {
	return func(em *evaluatedMonitor) { em.monitor.Silent = true }
}

func globally(s ntpdb.MonitorsStatus) trialOpt {
	return func(em *evaluatedMonitor) { em.monitor.GlobalStatus = s }
}

// trialRow builds a row in status; unless an option says otherwise, it has
// been in the status for longer than the trial, has 18 samples and is
// healthy.
func trialRow(id int64, status ntpdb.ServerScoresStatus, opts ...trialOpt) evaluatedMonitor {
	em := evaluatedMonitor{
		monitor: monitorCandidate{
			ID:           id,
			GlobalStatus: ntpdb.MonitorsStatusActive,
			ServerStatus: status,
			StatusSince:  trialNow.Add(-testWindow - time.Hour),
			HasMetrics:   true,
			IsHealthy:    true,
			Count:        18,
		},
		currentViolation: &constraintViolation{Type: violationNone},
		testingViolation: &constraintViolation{Type: violationNone},
	}
	for _, o := range opts {
		o(&em)
	}
	return em
}

func trialRows(first, n int64, status ntpdb.ServerScoresStatus, opts ...trialOpt) []evaluatedMonitor {
	rows := make([]evaluatedMonitor, 0, n)
	for i := range n {
		rows = append(rows, trialRow(first+i, status, opts...))
	}
	return rows
}

func baseTrialInput(candidates, reserves []evaluatedMonitor) trialInput {
	return trialInput{
		candidates: candidates,
		reserves:   reserves,
		now:        trialNow,
		pool:       testPool,
		window:     testWindow,
		minCount:   testMinCount,
		pick:       func(int) int { return 0 },
	}
}

func TestApplyTrialRule(t *testing.T) {
	const (
		cand = ntpdb.ServerScoresStatusCandidate
		res  = ntpdb.ServerScoresStatusReserve
	)

	tests := []struct {
		name                 string
		candidates, reserves []evaluatedMonitor
		// pool is testPool when 0
		pool int
		// trialDue is set when no trial started within trial_every
		trialDue bool
		// toReserve maps monitor ID to the reason it moves to reserve
		toReserve map[int64]string
		// started maps monitor ID to the reason it moves from reserve to candidate
		started map[int64]string
	}{
		{
			name:       "past trial beyond the pool, last ranked move; one trial starts",
			candidates: trialRows(1, 40, cand),
			reserves:   trialRows(500, 5, res),
			trialDue:   true,
			toReserve:  idsWithReason(31, 40, reasonTrialEnd),
			started:    map[int64]string{500: reasonTrialStart},
		},
		{
			name:       "no trial starts when one started recently",
			candidates: trialRows(1, 40, cand),
			reserves:   trialRows(500, 5, res),
			toReserve:  idsWithReason(31, 40, reasonTrialEnd),
		},
		{
			name:       "a pool at its size keeps every candidate past its trial",
			candidates: trialRows(1, 30, cand),
		},
		{
			name:       "candidates on trial are not counted in the pool",
			candidates: append(trialRows(1, 30, cand), trialRows(100, 6, cand, onTrial())...),
		},
		{
			name: "on trial with no samples stays, past trial with too few samples goes",
			candidates: []evaluatedMonitor{
				trialRow(1, cand, onTrial(), withCount(0)),
				trialRow(2, cand, withCount(0)),
				trialRow(3, cand, withCount(5)),
				trialRow(4, cand),
			},
			pool:      12,
			toReserve: map[int64]string{2: reasonTrialEnd, 3: reasonTrialEnd},
		},
		{
			name:       "every candidate unhealthy keeps the pool",
			candidates: trialRows(1, 25, cand, unhealthy()),
		},
		{
			name: "blocked by a changeable violation or the global status",
			candidates: []evaluatedMonitor{
				trialRow(1, cand, onTrial(), withViolation(violationNetworkDiversity)),
				trialRow(2, cand, onTrial(), globally(ntpdb.MonitorsStatusPaused)),
				trialRow(3, cand, onTrial(), globally(ntpdb.MonitorsStatusPending)),
				trialRow(4, cand, onTrial()),
			},
			toReserve: map[int64]string{1: reasonReserveBlocked, 2: reasonReserveBlocked, 3: reasonReserveBlocked},
		},
		{
			name: "an unchangeable violation is left to the pause logic",
			candidates: []evaluatedMonitor{
				trialRow(1, cand, onTrial(), withViolation(violationNetworkSameSubnet)),
				trialRow(2, cand, withViolation(violationAccount)),
				trialRow(3, cand, withViolation(violationAccount), globally(ntpdb.MonitorsStatusPaused)),
			},
		},
		{
			// The pause logic pauses them in this review: one without
			// samples isn't moved to reserve first, and one ranked first
			// doesn't push the last good candidate out of the pool.
			name: "a row left to the pause logic is neither moved nor counted in the pool",
			candidates: append([]evaluatedMonitor{
				trialRow(98, cand, withViolation(violationNetworkSameSubnet)),
				trialRow(99, cand, withViolation(violationAccount), withCount(0)),
			}, trialRows(1, 30, cand)...),
		},
		{
			name:       "a blocked row is not counted in the pool",
			candidates: append(trialRows(1, 30, cand), trialRow(99, cand, globally(ntpdb.MonitorsStatusPaused))),
			toReserve:  map[int64]string{99: reasonReserveBlocked},
		},
		{
			name: "reserve rows that can't start a trial",
			reserves: []evaluatedMonitor{
				trialRow(500, res, globally(ntpdb.MonitorsStatusPending)),
				trialRow(501, res, withViolation(violationNetworkDiversity)),
				trialRow(503, res),
			},
			trialDue: true,
			started:  map[int64]string{503: reasonTrialStart},
		},
		{
			name: "a silent monitor's reserve row starts no trial",
			reserves: []evaluatedMonitor{
				trialRow(500, res, silent()),
				trialRow(501, res),
			},
			trialDue: true,
			started:  map[int64]string{501: reasonTrialStart},
		},
		{
			name:     "only silent reserve rows: no trial starts",
			reserves: trialRows(500, 5, res, silent()),
			trialDue: true,
		},
		{
			// Silence only keeps a monitor out of new trials; a candidate
			// leaves through trial_end like any other without samples.
			name: "a silent monitor's candidate is not blocked",
			candidates: []evaluatedMonitor{
				trialRow(1, cand, onTrial(), silent(), withCount(0)),
				trialRow(2, cand, silent(), withCount(0)),
			},
			toReserve: map[int64]string{2: reasonTrialEnd},
		},
		{
			name:     "no eligible reserve row",
			reserves: []evaluatedMonitor{trialRow(500, res, globally(ntpdb.MonitorsStatusPaused))},
			trialDue: true,
		},
		{
			name:       "a row without status_since is never past its trial",
			candidates: trialRows(1, 40, cand, func(em *evaluatedMonitor) { em.monitor.StatusSince = time.Time{} }),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sl := &Selector{log: slog.Default()}
			in := baseTrialInput(tt.candidates, tt.reserves)
			in.trialStartedRecently = !tt.trialDue
			if tt.pool != 0 {
				in.pool = tt.pool
			}
			changes := sl.applyTrialRule(context.Background(), in)

			gotReserve := map[int64]string{}
			gotStarted := map[int64]string{}
			for _, c := range changes {
				switch {
				case c.fromStatus == cand && c.toStatus == res:
					gotReserve[c.monitorID] = c.reason
				case c.fromStatus == res && c.toStatus == cand:
					gotStarted[c.monitorID] = c.reason
				default:
					t.Errorf("unexpected change %+v", c)
				}
			}
			if !maps.Equal(gotReserve, tt.toReserve) {
				t.Errorf("moves to reserve = %v, want %v", gotReserve, tt.toReserve)
			}
			if !maps.Equal(gotStarted, tt.started) {
				t.Errorf("trial starts = %v, want %v", gotStarted, tt.started)
			}
		})
	}
}

func idsWithReason(from, to int64, reason string) map[int64]string {
	m := map[int64]string{}
	for id := from; id <= to; id++ {
		m[id] = reason
	}
	return m
}

// Rows an earlier rule changed are left out of the trial rule: neither
// moved, counted in the pool, nor picked for a trial.
func TestTrialInputForLeavesChangedRows(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	rows := append(trialRows(1, 3, ntpdb.ServerScoresStatusCandidate),
		trialRows(500, 2, ntpdb.ServerScoresStatusReserve)...)
	rows = append(rows, trialRow(900, ntpdb.ServerScoresStatusActive))
	changes := []statusChange{{monitorID: 2}, {monitorID: 501}}

	in := sl.trialInputFor(1, rows, changes, true, nil, nil, nil)

	ids := func(rows []evaluatedMonitor) []int64 {
		var out []int64
		for _, em := range rows {
			out = append(out, em.monitor.ID)
		}
		return out
	}
	if got := ids(in.candidates); !slices.Equal(got, []int64{1, 3}) {
		t.Errorf("candidates = %v, want [1 3]", got)
	}
	if got := ids(in.reserves); !slices.Equal(got, []int64{500}) {
		t.Errorf("reserves = %v, want [500]", got)
	}
	if !in.trialStartedRecently {
		t.Error("trialStartedRecently not passed on")
	}
}

func TestApplyTrialRuleMoveCap(t *testing.T) {
	sl := &Selector{log: slog.Default()}

	// 60 candidates past their trial and 5 blocked: the cap is shared by
	// rules 1-3, and rule 1 goes first.
	rows := append(trialRows(1, 60, ntpdb.ServerScoresStatusCandidate),
		trialRows(100, 5, ntpdb.ServerScoresStatusCandidate, globally(ntpdb.MonitorsStatusPaused))...)
	in := baseTrialInput(rows, trialRows(500, 3, ntpdb.ServerScoresStatusReserve))

	changes := sl.applyTrialRule(context.Background(), in)

	toReserve, started := 0, 0
	blocked := 0
	for _, c := range changes {
		if c.toStatus == ntpdb.ServerScoresStatusReserve {
			toReserve++
			if c.reason == reasonReserveBlocked {
				blocked++
			}
		} else {
			started++
		}
	}
	if toReserve != maxReserveMovesPerReview {
		t.Errorf("%d moves to reserve, want %d", toReserve, maxReserveMovesPerReview)
	}
	if blocked != 5 {
		t.Errorf("%d blocked moves, want 5 (rule 1 goes first)", blocked)
	}
	if started != 1 {
		t.Errorf("%d trial starts, want 1 (not limited by the cap)", started)
	}
}

func TestApplyTrialRuleTooFewSamplesWorstFirst(t *testing.T) {
	sl := &Selector{log: slog.Default()}

	// 30 candidates past their trial with too few samples, more than the
	// cap: rule 2 moves the 20 ranked last and leaves the 10 ranked first
	// for a later review.
	in := baseTrialInput(trialRows(1, 30, ntpdb.ServerScoresStatusCandidate, withCount(5)), nil)

	changes := sl.applyTrialRule(context.Background(), in)

	got := make(map[int64]string)
	for _, c := range changes {
		got[c.monitorID] = c.reason
	}
	if want := idsWithReason(11, 30, reasonTrialEnd); !maps.Equal(got, want) {
		t.Errorf("moved %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}

func TestApplyTrialRuleRandomPick(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	reserves := trialRows(500, 4, ntpdb.ServerScoresStatusReserve)
	reserves[1].monitor.GlobalStatus = ntpdb.MonitorsStatusPaused // not eligible
	reserves[2].monitor.Silent = true                             // not eligible

	var asked []int
	in := baseTrialInput(nil, reserves)
	in.pick = func(n int) int {
		asked = append(asked, n)
		return n - 1
	}
	changes := sl.applyTrialRule(context.Background(), in)

	if len(asked) != 1 || asked[0] != 2 {
		t.Errorf("pick asked with %v, want one call with the 2 eligible rows", asked)
	}
	if len(changes) != 1 || changes[0].monitorID != 503 {
		t.Errorf("changes = %+v, want the last eligible row 503 to start a trial", changes)
	}
}

// The default pick must return rows of the input, never fail.
func TestApplyTrialRuleDefaultPick(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	in := baseTrialInput(nil, trialRows(500, 5, ntpdb.ServerScoresStatusReserve))
	in.pick = nil
	for range 20 {
		changes := sl.applyTrialRule(context.Background(), in)
		if len(changes) != 1 || changes[0].monitorID < 500 || changes[0].monitorID > 504 {
			t.Fatalf("changes = %+v, want one trial start of rows 500-504", changes)
		}
	}
}

func TestRule7UnpausesToReserve(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	paused := trialRow(7, ntpdb.ServerScoresStatusPaused)
	paused.monitor.LastConstraintCheck = nil

	changes := sl.applyRule7ConstraintResolution(context.Background(),
		selectionContext{server: &serverInfo{ID: 1}}, []evaluatedMonitor{paused})

	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want one", changes)
	}
	c := changes[0]
	if c.monitorID != 7 || c.fromStatus != ntpdb.ServerScoresStatusPaused || c.toStatus != ntpdb.ServerScoresStatusReserve {
		t.Errorf("change = %+v, want monitor 7 paused -> reserve", c)
	}
}

// A reserve row takes part in no rule but the trial rule: it is not counted
// as a candidate, and a server with only reserve rows plans only trial starts.
func TestSelectionRulesIgnoreReserve(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	server := &serverInfo{ID: 14, AccountID: ptr(int64(9999)), IP: "192.0.2.1", IPVersion: "4"}

	var rows []evaluatedMonitor
	for i := range int64(150) {
		rows = append(rows, sampledMonitor(sl, 5000+i, ntpdb.ServerScoresStatusReserve, true, 500))
	}
	changes := sl.applySelectionRules(context.Background(), rows, server, map[int64]*accountLimit{},
		sl.promotionBudgetFor(ntpdb.GetServerPromotionCountsRow{}, rows))
	if len(changes) != 0 {
		t.Errorf("reserve rows alone planned %+v, want nothing (no promotion to testing either)", changes)
	}

	// With no candidates the server is short of its whole target, so the
	// trial rule plans a batch: 36 starts, 12 of them random.
	changes = sl.applyTrialRule(context.Background(), sl.trialInputFor(14, rows, nil, false, nil, map[int64]*accountLimit{}, nil))
	reasons := map[string]int{}
	for _, c := range changes {
		if c.fromStatus != ntpdb.ServerScoresStatusReserve || c.toStatus != ntpdb.ServerScoresStatusCandidate {
			t.Errorf("change = %+v, want reserve -> candidate only", c)
		}
		reasons[c.reason]++
	}
	if want := map[string]int{reasonBackfillRandom: 12, reasonBackfillNearby: 24}; !maps.Equal(reasons, want) {
		t.Errorf("changes by reason = %v, want %v", reasons, want)
	}
}

func TestClassifyServerIgnoresReserve(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	var rows []evaluatedMonitor
	for i := range int64(3) {
		rows = append(rows, sampledMonitor(sl, 1+i, ntpdb.ServerScoresStatusActive, true, 500))
	}
	for i := range int64(150) {
		rows = append(rows, sampledMonitor(sl, 5000+i, ntpdb.ServerScoresStatusReserve, false, 500))
	}
	mode := classifyServer(rows)
	if !mode.Bootstrap || mode.LooksBad {
		t.Errorf("mode = %+v, want bootstrap and not looking bad with 3 active rows", mode)
	}
}

func TestApplyTrialRuleBackfill(t *testing.T) {
	const (
		cand   = ntpdb.ServerScoresStatusCandidate
		res    = ntpdb.ServerScoresStatusReserve
		tested = ntpdb.ServerScoresStatusTesting
	)

	tests := []struct {
		name                 string
		candidates, reserves []evaluatedMonitor
		live, demoted        []evaluatedMonitor
		limits               map[int64]*accountLimit
		nearness             map[int64]int32
		// trialDue is set when no trial started within trial_every
		trialDue bool
		// endedRecently are monitors whose candidate row moved to reserve
		// within trial_every
		endedRecently map[int64]bool

		// toReserve maps monitor ID to the reason it moves to reserve
		toReserve map[int64]string
		// backfill random and nearby picks, and trial_start picks
		random, nearby, trialStarts int
		// notPicked are reserve rows that no change may start
		notPicked []int64
	}{
		{
			name:       "short 5 backfills, whatever trial_every says",
			candidates: backfillRows(1, 31, cand, onTrial()),
			reserves:   backfillRows(500, 40, res, ownAccount()),
			nearness:   map[int64]int32{500: 2, 501: 2, 502: 1, 503: 1},
			random:     2,
			nearby:     3,
		},
		{
			name:        "short 4 falls back to rule 4",
			candidates:  backfillRows(1, 32, cand, onTrial()),
			reserves:    backfillRows(500, 40, res, ownAccount()),
			trialDue:    true,
			trialStarts: 1,
		},
		{
			name:       "short 4 with a trial started recently: nothing",
			candidates: backfillRows(1, 32, cand, onTrial()),
			reserves:   backfillRows(500, 40, res, ownAccount()),
		},
		{
			name: "rule 1 moves count toward short",
			candidates: slices.Concat(
				backfillRows(1, 30, cand, onTrial()),
				backfillRows(100, 3, cand, onTrial(), withViolation(violationNetworkDiversity)),
			),
			reserves: backfillRows(500, 40, res, ownAccount()),
			toReserve: map[int64]string{
				100: reasonReserveBlocked, 101: reasonReserveBlocked, 102: reasonReserveBlocked,
			},
			random: 2,
			nearby: 4,
		},
		{
			// 3 of the 33 are past their trial with 5 samples each: 30 stay
			name: "rule 2 moves count toward short",
			candidates: slices.Concat(
				backfillRows(1, 30, cand, onTrial()),
				backfillRows(100, 3, cand, withCount(5)),
			),
			reserves:  backfillRows(500, 40, res, ownAccount()),
			toReserve: idsWithReason(100, 102, reasonTrialEnd),
			random:    2,
			nearby:    4,
		},
		{
			// 33 are past their trial with enough samples, the pool is 30
			name:       "rule 3 moves count toward short",
			candidates: backfillRows(1, 33, cand),
			reserves:   backfillRows(500, 40, res, ownAccount()),
			toReserve:  idsWithReason(31, 33, reasonTrialEnd),
			random:     2,
			nearby:     4,
		},
		{
			name: "rows left to the pause logic don't count",
			candidates: slices.Concat(
				backfillRows(1, 30, cand, onTrial()),
				backfillRows(100, 2, cand, onTrial(), withViolation(violationAccount)),
			),
			reserves: backfillRows(500, 40, res, ownAccount()),
			random:   2,
			nearby:   4,
		},
		{
			name:     "new server",
			live:     backfillRows(900, 3, tested, ownAccount()),
			reserves: backfillRows(500, 50, res, ownAccount()),
			random:   12,
			nearby:   24,
		},
		{
			name: "respects the network of live rows",
			live: backfillRows(900, 1, tested),
			// 500 is first in line, and in the /20 of the testing row
			reserves:  slices.Concat(backfillRows(500, 1, res, withIP(netIP(900))), backfillRows(501, 40, res)),
			random:    12,
			nearby:    24,
			notPicked: []int64{500},
		},
		{
			name:       "respects the network of the candidates that stay",
			candidates: slices.Concat(backfillRows(1, 30, cand, onTrial()), backfillRows(31, 1, cand, onTrial(), withIP(netIP(500)))),
			reserves:   slices.Concat(backfillRows(500, 1, res), backfillRows(501, 40, res)),
			random:     2,
			nearby:     3,
			notPicked:  []int64{500},
		},
		{
			name: "respects the network of rows left to the pause logic",
			// 100 doesn't count toward the shortfall but keeps its /20,
			// which 500 is in
			candidates: slices.Concat(
				backfillRows(1, 31, cand, onTrial()),
				backfillRows(100, 1, cand, onTrial(), withViolation(violationAccount), withIP(netIP(500))),
			),
			reserves:  slices.Concat(backfillRows(500, 1, res), backfillRows(501, 40, res)),
			random:    2,
			nearby:    3,
			notPicked: []int64{500},
		},
		{
			name:       "respects the network of rows an earlier rule moved to candidate",
			candidates: backfillRows(1, 31, cand, onTrial()),
			// 900 is not among the candidates, and 500 is in its /20
			demoted:   backfillRows(900, 1, cand, withIP(netIP(500))),
			reserves:  slices.Concat(backfillRows(500, 1, res), backfillRows(501, 40, res)),
			random:    2,
			nearby:    3,
			notPicked: []int64{500},
		},
		{
			name:      "respects the account cap against live rows",
			live:      backfillRows(900, 3, tested, withAccount(7)),
			limits:    map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 2}},
			reserves:  slices.Concat(backfillRows(500, 5, res, withAccount(7)), backfillRows(600, 40, res, ownAccount())),
			random:    12,
			nearby:    24,
			notPicked: []int64{500, 501, 502, 503, 504},
		},
		{
			name: "respects the account cap against the candidates that stay",
			// account 7 has 3 candidates, its cap of 2 + 1
			candidates: slices.Concat(
				backfillRows(1, 28, cand, onTrial()),
				backfillRows(100, 3, cand, onTrial(), withAccount(7)),
			),
			limits:    map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 2}},
			reserves:  slices.Concat(backfillRows(500, 2, res, withAccount(7)), backfillRows(600, 40, res, ownAccount())),
			random:    2,
			nearby:    3,
			notPicked: []int64{500, 501},
		},
		{
			name:          "no batch pick of a row whose trial just ended",
			candidates:    backfillRows(1, 31, cand, onTrial()),
			reserves:      backfillRows(500, 40, res, ownAccount()),
			endedRecently: map[int64]bool{500: true, 501: true},
			random:        2,
			nearby:        3,
			notPicked:     []int64{500, 501},
		},
		{
			name:          "no single pick of a row whose trial just ended",
			candidates:    backfillRows(1, 32, cand, onTrial()),
			reserves:      backfillRows(500, 1, res, ownAccount()),
			endedRecently: map[int64]bool{500: true},
			trialDue:      true,
		},
		{
			name:       "fewer eligible rows than the batch wants",
			candidates: backfillRows(1, 10, cand, onTrial()),
			reserves: slices.Concat(
				backfillRows(500, 4, res, ownAccount()),
				backfillRows(600, 3, res, ownAccount(), silent()),
				backfillRows(700, 3, res, ownAccount(), globally(ntpdb.MonitorsStatusPaused)),
				backfillRows(800, 3, res, ownAccount(), withViolation(violationNetworkDiversity)),
			),
			// the random share is 9, more than there is
			random:    4,
			notPicked: []int64{600, 601, 602, 700, 701, 702, 800, 801, 802},
		},
		{
			// short 5; every eligible reserve row is in the /20 of a
			// candidate, so the caps refuse them all and the batch is
			// empty: the single start still runs after trial_every
			name:        "caps refuse every row: one trial starts when due",
			candidates:  backfillRows(1, 31, cand, onTrial()),
			reserves:    backfillRows(500, 3, res, ownAccount(), withIP(netIP(1))),
			trialDue:    true,
			trialStarts: 1,
		},
		{
			name:       "caps refuse every row, trial started recently: nothing",
			candidates: backfillRows(1, 31, cand, onTrial()),
			reserves:   backfillRows(500, 3, res, ownAccount(), withIP(netIP(1))),
		},
		{
			name:       "no eligible rows",
			candidates: backfillRows(1, 10, cand, onTrial()),
			reserves:   backfillRows(500, 5, res, silent()),
		},
		{
			name:     "no reserve rows and no candidates",
			trialDue: true,
		},
		{
			// A batch is not followed by rule 4's single pick.
			name:       "a batch and no trial_start",
			candidates: backfillRows(1, 20, cand, onTrial()),
			reserves:   backfillRows(500, 40, res, ownAccount()),
			trialDue:   true,
			random:     6,
			nearby:     10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sl := &Selector{log: slog.Default()}
			in := baseTrialInput(tt.candidates, tt.reserves)
			in.target = 36
			in.trialStartedRecently = !tt.trialDue
			in.pick = keepOrder
			in.live = tt.live
			in.demoted = tt.demoted
			in.accountLimits = tt.limits
			in.nearness = tt.nearness
			in.endedRecently = tt.endedRecently

			changes := sl.applyTrialRule(context.Background(), in)

			gotReserve := map[int64]string{}
			reasons := map[string]int{}
			started := map[int64]bool{}
			for _, c := range changes {
				switch {
				case c.fromStatus == cand && c.toStatus == res:
					gotReserve[c.monitorID] = c.reason
				case c.fromStatus == res && c.toStatus == cand:
					reasons[c.reason]++
					if started[c.monitorID] {
						t.Errorf("monitor %d started twice", c.monitorID)
					}
					started[c.monitorID] = true
				default:
					t.Errorf("unexpected change %+v", c)
				}
			}
			if !maps.Equal(gotReserve, tt.toReserve) {
				t.Errorf("moves to reserve = %v, want %v", gotReserve, tt.toReserve)
			}
			want := map[string]int{}
			if tt.random != 0 {
				want[reasonBackfillRandom] = tt.random
			}
			if tt.nearby != 0 {
				want[reasonBackfillNearby] = tt.nearby
			}
			if tt.trialStarts != 0 {
				want[reasonTrialStart] = tt.trialStarts
			}
			if !maps.Equal(reasons, want) {
				t.Errorf("starts by reason = %v, want %v", reasons, want)
			}
			for _, id := range tt.notPicked {
				if started[id] {
					t.Errorf("reserve row %d was started", id)
				}
			}
		})
	}
}

// What is left of a server's candidates after earlier rules: the rows live
// or demoted to candidate after the changes of the selection rules, and the
// settings-based target.
func TestTrialInputForLive(t *testing.T) {
	sl := &Selector{log: slog.Default()}
	const (
		active = ntpdb.ServerScoresStatusActive
		tested = ntpdb.ServerScoresStatusTesting
		cand   = ntpdb.ServerScoresStatusCandidate
		res    = ntpdb.ServerScoresStatusReserve
		paused = ntpdb.ServerScoresStatusPaused
	)
	rows := []evaluatedMonitor{
		trialRow(1, cand),   // promoted to testing: live
		trialRow(2, active), // demoted to candidate: not live
		trialRow(3, res),    // never live
		trialRow(4, paused), // never live
		trialRow(5, active), // unchanged: live
		trialRow(6, tested), // unchanged: live
		trialRow(7, tested), // demoted to candidate: not live
		trialRow(8, active), // paused: not live
		trialRow(9, tested), // promoted to active: live
		trialRow(10, cand),  // unchanged candidate: not live
	}
	changes := []statusChange{
		{monitorID: 1, fromStatus: cand, toStatus: tested},
		{monitorID: 2, fromStatus: active, toStatus: cand},
		{monitorID: 7, fromStatus: tested, toStatus: cand},
		{monitorID: 8, fromStatus: active, toStatus: paused},
		{monitorID: 9, fromStatus: tested, toStatus: active},
	}

	in := sl.trialInputFor(42, rows, changes, false, nil, nil, nil)

	var live []int64
	for _, em := range in.live {
		live = append(live, em.monitor.ID)
	}
	slices.Sort(live)
	if !slices.Equal(live, []int64{1, 5, 6, 9}) {
		t.Errorf("live = %v, want [1 5 6 9]", live)
	}
	var demoted []int64
	for _, em := range in.demoted {
		demoted = append(demoted, em.monitor.ID)
	}
	slices.Sort(demoted)
	if !slices.Equal(demoted, []int64{2, 7}) {
		t.Errorf("demoted = %v, want [2 7]", demoted)
	}
	// candidate_pool 30 and 6 trials at once with the default settings
	if in.target != 36 {
		t.Errorf("target = %d, want 36", in.target)
	}
}

// A candidate or reserve row of a monitor in the server's account breaks a
// constraint that can't change: the pause logic pauses a candidate, and the
// trial rule moves it nowhere. The review loads a limit for every account
// on the server, the server's own included, and the same-account check
// still has to win over the limit.
func TestSameAccountRowIsLeftToPause(t *testing.T) {
	const (
		serverAccount = 5
		cand          = ntpdb.ServerScoresStatusCandidate
		res           = ntpdb.ServerScoresStatusReserve
	)
	server := &serverInfo{ID: 1, AccountID: ptr(serverAccount), IP: "203.0.113.1", IPVersion: "v4"}

	tests := []struct {
		name   string
		status ntpdb.ServerScoresStatus
	}{
		{"candidate on trial", cand},
		{"reserve row", res},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sl := &Selector{log: slog.Default()}
			row := trialRow(10, tt.status, onTrial(), withIP("192.0.2.10"), withAccount(serverAccount)).monitor
			limits := map[int64]*accountLimit{serverAccount: {AccountID: serverAccount, MaxPerServer: 2}}

			evaluated := sl.evaluateMonitors([]monitorCandidate{row}, server, limits, nil)

			em := evaluated[0]
			if em.currentViolation.Type != violationAccount {
				t.Errorf("current violation = %q, want %q", em.currentViolation.Type, violationAccount)
			}
			if em.testingViolation.Type != violationAccount {
				t.Errorf("testing violation = %q, want %q", em.testingViolation.Type, violationAccount)
			}

			in := sl.trialInputFor(server.ID, evaluated, nil, false, nil, limits, nil)
			in.now = trialNow
			if changes := sl.applyTrialRule(context.Background(), in); len(changes) != 0 {
				t.Errorf("trial rule changes = %+v, want none", changes)
			}
		})
	}
}
