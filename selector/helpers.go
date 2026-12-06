package selector

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"

	"go.ntppool.org/monitor/ntpdb"
)

// plannedRows holds every row of a server with the status it has after the
// changes planned so far in the review. The constraint checks of the rules
// read it, so a promotion sees the changes planned before it: two
// candidates in the same diversity network aren't both promoted in one
// review, and a row demoted earlier in the review no longer blocks one.
// applySelectionRules applies each rule's changes after the rule;
// attemptPromotion and the swaps also record theirs at once, for the checks
// later in the same rule.
type plannedRows struct {
	rows []monitorCandidate
	// noPlace holds the rows with a soft violation (candidateReplace) that
	// no promotion has moved in this review. See others.
	noPlace map[int64]bool
}

// newPlannedRows returns the rows of evaluated as they are at the start of
// the review.
func newPlannedRows(evaluated []evaluatedMonitor) plannedRows {
	p := plannedRows{
		rows:    make([]monitorCandidate, len(evaluated)),
		noPlace: make(map[int64]bool),
	}
	for i, em := range evaluated {
		p.rows[i] = em.monitor
		if em.recommendedState == candidateReplace {
			p.noPlace[em.monitor.ID] = true
		}
	}
	return p
}

// apply records planned status changes.
func (p plannedRows) apply(changes []statusChange) {
	for _, c := range changes {
		p.setStatus(c.monitorID, c.toStatus)
	}
}

// setStatus records a planned status change of the row of monitor id.
func (p plannedRows) setStatus(id int64, status ntpdb.ServerScoresStatus) {
	for i := range p.rows {
		if p.rows[i].ID == id {
			p.rows[i].ServerStatus = status
			return
		}
	}
}

// promote records a planned promotion of the row of monitor id. From then
// on the row holds a place in the diversity checks.
func (p plannedRows) promote(id int64, status ntpdb.ServerScoresStatus) {
	p.setStatus(id, status)
	delete(p.noPlace, id)
}

// others returns the rows a promotion's diversity check counts. A row with
// a soft violation is left out while an active or testing row without one
// keeps its network's place, as the review's own check leaves out rows
// with a violation: it stays until a swap replaces it, and the row that
// keeps the place can still be promoted. Once no such row is left in the
// network, in the planned statuses, the soft row counts again, so nothing
// is promoted into its network beside it.
func (p plannedRows) others() []monitorCandidate {
	if len(p.noPlace) == 0 {
		return p.rows
	}
	held := make(map[netip.Prefix]bool)
	for _, m := range p.rows {
		if !inService(m.ServerStatus) || p.noPlace[m.ID] {
			continue
		}
		if prefix, ok := networkKey(m.IP); ok {
			held[prefix] = true
		}
	}
	out := make([]monitorCandidate, 0, len(p.rows))
	for _, m := range p.rows {
		if p.noPlace[m.ID] {
			if prefix, ok := networkKey(m.IP); ok && held[prefix] {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// promotionRequest represents all data needed for a monitor promotion attempt
type promotionRequest struct {
	monitor       *monitorCandidate
	server        *serverInfo
	workingLimits map[int64]*accountLimit
	planned       plannedRows
	fromStatus    ntpdb.ServerScoresStatus
	toStatus      ntpdb.ServerScoresStatus
	reason        string // see selectionContext.promotionReason
	kind          promotionKind
	budget        *promotionBudget
}

// promotionResult represents the outcome of a promotion attempt
type promotionResult struct {
	change           *statusChange
	success          bool
	budgetRefused    bool // the constraints allowed it, the promotion budget did not
	activeIncrement  int  // +1 if promoting to active, -1 if demoting from active, 0 otherwise
	testingIncrement int  // +1 if promoting to testing, -1 if demoting from testing, 0 otherwise
}

// attemptPromotion attempts to promote a monitor and returns the result with count changes
func (sl *Selector) attemptPromotion(req promotionRequest) promotionResult {
	var canPromote bool

	switch req.toStatus {
	case ntpdb.ServerScoresStatusActive:
		canPromote = sl.canPromoteToActive(req.monitor, req.server, req.workingLimits, req.planned.others())
	case ntpdb.ServerScoresStatusTesting:
		canPromote = sl.canPromoteToTesting(req.monitor, req.server, req.workingLimits, req.planned.others())
	default:
		return promotionResult{success: false}
	}

	if !canPromote {
		return promotionResult{success: false}
	}

	// The daily budget comes after the constraint checks, so a promotion the
	// constraints block is not counted as refused by the budget
	if !req.budget.allow(req.toStatus, req.kind) {
		return promotionResult{success: false, budgetRefused: true}
	}
	req.budget.record(req.toStatus)
	req.planned.promote(req.monitor.ID, req.toStatus)

	change := statusChange{
		monitorID:  req.monitor.ID,
		fromStatus: req.fromStatus,
		toStatus:   req.toStatus,
		reason:     req.reason,
	}

	// Update working account limits
	sl.updateAccountLimitsForPromotion(req.workingLimits, req.monitor, req.fromStatus, req.toStatus)

	// Calculate count changes
	var activeIncrement, testingIncrement int

	// Handle changes from active status
	if req.fromStatus == ntpdb.ServerScoresStatusActive {
		activeIncrement = -1
	}
	// Handle changes to active status
	if req.toStatus == ntpdb.ServerScoresStatusActive {
		activeIncrement = 1
	}

	// Handle changes from testing status
	if req.fromStatus == ntpdb.ServerScoresStatusTesting {
		testingIncrement = -1
	}
	// Handle changes to testing status
	if req.toStatus == ntpdb.ServerScoresStatusTesting {
		testingIncrement = 1
	}

	return promotionResult{
		change:           &change,
		success:          true,
		activeIncrement:  activeIncrement,
		testingIncrement: testingIncrement,
	}
}

// withoutChanged returns the monitors that have no change in changes, so a
// later rule doesn't plan a second change for a monitor already changed in
// this review.
func withoutChanged(monitors []evaluatedMonitor, changes []statusChange) []evaluatedMonitor {
	if len(changes) == 0 {
		return monitors
	}
	changed := make(map[int64]bool, len(changes))
	for _, c := range changes {
		changed[c.monitorID] = true
	}
	out := make([]evaluatedMonitor, 0, len(monitors))
	for _, em := range monitors {
		if !changed[em.monitor.ID] {
			out = append(out, em)
		}
	}
	return out
}

// statusAfter returns a function giving the status of a row once changes
// are made: the toStatus of its change, or its current status.
func statusAfter(changes []statusChange) func(evaluatedMonitor) ntpdb.ServerScoresStatus {
	to := make(map[int64]ntpdb.ServerScoresStatus, len(changes))
	for _, c := range changes {
		to[c.monitorID] = c.toStatus
	}
	return func(em evaluatedMonitor) ntpdb.ServerScoresStatus {
		if status, ok := to[em.monitor.ID]; ok {
			return status
		}
		return em.monitor.ServerStatus
	}
}

// promotionReason is the reason of a promotion: base, or on a server with no
// active monitors its emergency variant (getEmergencyReason).
func (c selectionContext) promotionReason(base string, to ntpdb.ServerScoresStatus, bootstrap bool) string {
	if c.emergencyOverride {
		return getEmergencyReason(base, to, bootstrap)
	}
	return base
}

// getEmergencyReason returns the appropriate emergency reason text
func getEmergencyReason(baseReason string, toStatus ntpdb.ServerScoresStatus, isBootstrap bool) string {
	prefix := "emergency promotion"
	if isBootstrap {
		prefix = "bootstrap emergency promotion"
	}

	switch toStatus {
	case ntpdb.ServerScoresStatusActive:
		return prefix + ": zero active monitors"
	case ntpdb.ServerScoresStatusTesting:
		return prefix + " to testing: zero active monitors"
	default:
		return baseReason
	}
}

// filterMonitorsByGlobalStatus filters evaluated monitors by their global status
func filterMonitorsByGlobalStatus(monitors []evaluatedMonitor, status ntpdb.MonitorsStatus) []evaluatedMonitor {
	var filtered []evaluatedMonitor
	for _, em := range monitors {
		if em.monitor.GlobalStatus == status {
			filtered = append(filtered, em)
		}
	}
	return filtered
}

// filterBootstrapCandidates separates candidate monitors into healthy and other categories
// Only returns monitors that are eligible for bootstrap (globally active or
// testing, with samples in the sample window)
func filterBootstrapCandidates(monitors []evaluatedMonitor) (healthy, other []evaluatedMonitor) {
	for _, em := range monitors {
		isEligible := em.monitor.GlobalStatus == ntpdb.MonitorsStatusActive ||
			em.monitor.GlobalStatus == ntpdb.MonitorsStatusTesting

		// A candidate that has not reported recently isn't promoted to start monitoring
		if !isEligible || !em.monitor.HasMetrics {
			continue
		}

		if em.monitor.IsHealthy {
			healthy = append(healthy, em)
		} else {
			other = append(other, em)
		}
	}
	return
}

// monitorOutperformsMonitor compares performance between two monitors using the database-calculated priority
// Returns true if the better monitor significantly outperforms the worse monitor
//
// A row without samples reports priority 0, the best possible value, so
// samples decide first: a row without samples never outperforms one with
// samples, and any row with samples outperforms one without.
func (sl *Selector) monitorOutperformsMonitor(ctx context.Context, better, worse evaluatedMonitor) bool {
	if !better.monitor.HasMetrics {
		return false
	}
	if !worse.monitor.HasMetrics {
		return true
	}

	// First compare by health - healthy monitors are always better than unhealthy
	if better.monitor.IsHealthy && !worse.monitor.IsHealthy {
		sl.log.DebugContext(ctx, "monitor outperforms by health",
			slog.Uint64("betterMonitorID", uint64(better.monitor.ID)),
			slog.Bool("better_healthy", better.monitor.IsHealthy),
			slog.Uint64("worseMonitorID", uint64(worse.monitor.ID)),
			slog.Bool("worse_healthy", worse.monitor.IsHealthy),
		)
		return true
	}
	if !better.monitor.IsHealthy && worse.monitor.IsHealthy {
		return false
	}

	// Calculate performance improvement (lower priority = better performance)
	priorityDiff := better.monitor.Priority - worse.monitor.Priority

	// Handle division by zero case
	var percentImprovement float64
	if worse.monitor.Priority == 0 {
		// If worse monitor has priority 0, any better priority is infinite improvement
		if better.monitor.Priority < 0 {
			percentImprovement = -100.0 // Treat as significant improvement
		} else {
			percentImprovement = 100.0 // Worse performance
		}
	} else {
		percentImprovement = float64(priorityDiff) / float64(worse.monitor.Priority) * 100
	}

	// Require significant improvement: -5% AND at least -5 priority points (negative because lower is better)
	meetsThreshold := percentImprovement <= -5.0 && float64(priorityDiff) <= -5.0

	// Special logging for monitors 106 and 160
	logLevel := slog.LevelDebug
	if better.monitor.ID == 106 || better.monitor.ID == 160 || worse.monitor.ID == 106 || worse.monitor.ID == 160 {
		logLevel = slog.LevelInfo
	}

	sl.log.LogAttrs(ctx, logLevel, "evaluating monitor replacement",
		slog.Uint64("betterMonitorID", uint64(better.monitor.ID)),
		slog.Int("better_priority", better.monitor.Priority),
		slog.Uint64("worseMonitorID", uint64(worse.monitor.ID)),
		slog.Int("worse_priority", worse.monitor.Priority),
		slog.Int("priority_diff", priorityDiff),
		slog.String("percent_improvement", fmt.Sprintf("%.1f%%", percentImprovement)),
		slog.Bool("percent_check", percentImprovement <= -5.0),
		slog.Bool("point_check", float64(priorityDiff) <= -5.0),
		slog.Bool("meets_threshold", meetsThreshold),
	)

	return meetsThreshold
}

// candidateOutperformsTestingMonitor compares performance between a candidate and testing monitor
// Returns true if the candidate is better performing than the testing monitor
func (sl *Selector) candidateOutperformsTestingMonitor(ctx context.Context, candidate, testingMonitor evaluatedMonitor) bool {
	return sl.monitorOutperformsMonitor(ctx, candidate, testingMonitor)
}

// copyAccountLimits creates a deep copy of account limits map for testing scenarios
func (sl *Selector) copyAccountLimits(original map[int64]*accountLimit) map[int64]*accountLimit {
	copy := make(map[int64]*accountLimit)
	for k, v := range original {
		copy[k] = &accountLimit{
			AccountID:    v.AccountID,
			MaxPerServer: v.MaxPerServer,
			ActiveCount:  v.ActiveCount,
			TestingCount: v.TestingCount,
		}
	}
	return copy
}
