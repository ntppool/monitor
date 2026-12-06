package selector

import (
	"context"
	"fmt"
	"log/slog"

	"go.ntppool.org/monitor/ntpdb"
)

// Constants for monitor selection
const (
	targetActiveMonitors       = 7 // Target number of active monitors per server
	baseTestingTarget          = 5 // Base number of testing monitors
	minGloballyActiveInTesting = 4 // Minimum globally active monitors in testing pool
	BootstrapModeLimit         = 4 // If active monitors <= this, add new ones faster (bootstrap mode)
)

// statusChange represents a planned status transition
type statusChange struct {
	monitorID  int64
	fromStatus ntpdb.ServerScoresStatus
	toStatus   ntpdb.ServerScoresStatus
	reason     string
}

// monitorRemovalConfig configures the gradual removal process for a set of monitors
type monitorRemovalConfig struct {
	monitors      []evaluatedMonitor
	fromStatus    ntpdb.ServerScoresStatus
	toStatus      ntpdb.ServerScoresStatus
	currentCount  int
	safeThreshold int
	removalLimit  int
}

// safetyCheckResult contains analysis of monitors that need removal
type safetyCheckResult struct {
	constraintViolations int
	performanceIssues    int
	totalIssues          int
}

// changeLimits defines separate limits for different types of status changes
type changeLimits struct {
	activeRemovals  int // active → testing demotions
	testingRemovals int // testing → candidate demotions
	promotions      int // testing → active, candidate → testing
}

// selectionContext bundles parameters needed for rule execution
type selectionContext struct {
	evaluatedMonitors []evaluatedMonitor
	server            *serverInfo
	accountLimits     map[int64]*accountLimit
	planned           plannedRows
	limits            changeLimits
	targetNumber      int
	emergencyOverride bool
	budget            *promotionBudget
}

// workingState tracks counts and limits during selection processing
type workingState struct {
	activeCount    int
	testingCount   int
	healthyActive  int
	healthyTesting int
	blockedCount   int
	maxRemovals    int
}

// ruleResult represents the outcome of applying a selection rule
type ruleResult struct {
	changes      []statusChange
	activeCount  int // updated active count after changes
	testingCount int // updated testing count after changes
}

// loadServerInfo loads server details including IP and account
func (sl *Selector) loadServerInfo(
	ctx context.Context,
	db ntpdb.QuerierTx,
	serverID int64,
) (*serverInfo, error) {
	server, err := db.GetServer(ctx, serverID)
	if err != nil {
		return nil, fmt.Errorf("failed to get server: %w", err)
	}

	var accountID *int64
	if server.AccountID.Valid {
		id := server.AccountID.Int64
		accountID = &id
	}

	return &serverInfo{
		ID:        serverID,
		IP:        server.Ip,
		AccountID: accountID,
		IPVersion: string(server.IpVersion),
	}, nil
}

// Rule 1 (Immediate Blocking): Remove monitors that should be blocked immediately
func (sl *Selector) applyRule1ImmediateBlocking(
	ctx context.Context,
	selCtx selectionContext,
	activeMonitors []evaluatedMonitor,
	testingMonitors []evaluatedMonitor,
) []statusChange {
	var changes []statusChange

	// Block active monitors marked for immediate blocking
	for _, em := range activeMonitors {
		if em.recommendedState == candidateBlock {
			changes = append(changes, statusChange{
				monitorID:  em.monitor.ID,
				fromStatus: ntpdb.ServerScoresStatusActive,
				toStatus:   ntpdb.ServerScoresStatusCandidate,
				reason:     "blocked by constraints or global status",
			})
		}
	}

	// Block testing monitors marked for immediate blocking
	for _, em := range testingMonitors {
		if em.recommendedState == candidateBlock {
			changes = append(changes, statusChange{
				monitorID:  em.monitor.ID,
				fromStatus: ntpdb.ServerScoresStatusTesting,
				toStatus:   ntpdb.ServerScoresStatusCandidate,
				reason:     "blocked by constraints or global status",
			})
		}
	}

	return changes
}

// isMandatoryRemoval reports whether a candidateOut monitor is removed like a
// constraint violation, not held back by the safe threshold: it has a hard
// violation, or it is active or testing and has no samples. A silent row
// provides no monitoring, so keeping it to stay above the threshold
// protects nothing; the per-review removal limits still apply. A soft
// violation doesn't count: an unhealthy or globally pending row with one is
// held at the threshold like the same row without it.
func isMandatoryRemoval(em evaluatedMonitor) bool {
	if em.currentViolation != nil && em.currentViolation.Type != violationNone &&
		!em.currentViolation.Type.soft() {
		return true
	}
	return !em.monitor.HasMetrics && inService(em.monitor.ServerStatus)
}

// analyzeSafetyViolations analyzes monitors to categorize removal reasons
func (sl *Selector) analyzeSafetyViolations(monitors []evaluatedMonitor) safetyCheckResult {
	result := safetyCheckResult{}
	for _, em := range monitors {
		if em.recommendedState == candidateOut {
			if isMandatoryRemoval(em) {
				result.constraintViolations++
			} else {
				result.performanceIssues++
			}
		}
	}
	result.totalIssues = result.constraintViolations + result.performanceIssues
	return result
}

// processRemovals handles gradual removal for monitors
func (sl *Selector) processRemovals(
	ctx context.Context,
	monitors []evaluatedMonitor,
	fromStatus, toStatus ntpdb.ServerScoresStatus,
	currentCount, safeThreshold, removalLimit, activeCount int,
) []statusChange {
	safety := sl.analyzeSafetyViolations(monitors)
	if safety.totalIssues == 0 {
		return nil
	}

	countAfterConstraints := currentCount - safety.constraintViolations
	skipPerformance := countAfterConstraints <= safeThreshold && safety.performanceIssues > 0

	// Calculate and apply removals
	removalsAllowed := sl.calculateRemovalLimit(
		ctx, fromStatus, currentCount, safeThreshold, removalLimit,
		safety, skipPerformance, activeCount,
	)
	return sl.applyRemovals(monitors, fromStatus, toStatus, safety, skipPerformance, removalsAllowed)
}

// calculateRemovalLimit determines safe removal count
func (sl *Selector) calculateRemovalLimit(
	ctx context.Context,
	fromStatus ntpdb.ServerScoresStatus,
	currentCount, safeThreshold, removalLimit int,
	safety safetyCheckResult,
	skipPerformance bool,
	activeCount int,
) int {
	// Special: zero active allows aggressive testing cleanup
	if fromStatus == ntpdb.ServerScoresStatusTesting && activeCount == 0 && currentCount > safeThreshold {
		return min(min(safety.totalIssues, removalLimit), currentCount-safeThreshold)
	}

	// Skip if at/below threshold with only performance issues
	if (currentCount <= safeThreshold && safety.constraintViolations == 0 && safety.totalIssues > 0) ||
		(skipPerformance && safety.constraintViolations == 0) {
		statusName := "active"
		if fromStatus == ntpdb.ServerScoresStatusTesting {
			statusName = "testing"
		}
		sl.log.WarnContext(ctx, fmt.Sprintf("skipping %s monitor removal due to safety threshold", statusName),
			"current", currentCount, "safeThreshold", safeThreshold,
			"performanceRemovals", safety.performanceIssues,
			"constraintViolations", safety.constraintViolations)
		return 0
	}

	// Calculate based on constraints and performance
	if safety.constraintViolations > 0 && (currentCount <= safeThreshold || skipPerformance) {
		return min(removalLimit, safety.constraintViolations)
	}

	maxSafeRemovals := currentCount - safeThreshold
	if safety.constraintViolations > 0 || !skipPerformance {
		return min(removalLimit, maxSafeRemovals)
	}
	return 0
}

// applyRemovals applies removal logic to monitors
func (sl *Selector) applyRemovals(
	monitors []evaluatedMonitor,
	fromStatus, toStatus ntpdb.ServerScoresStatus,
	safety safetyCheckResult,
	skipPerformance bool,
	removalsAllowed int,
) []statusChange {
	if removalsAllowed <= 0 {
		return nil
	}

	var changes []statusChange
	// Iterate backwards to demote worst performers first
	for i := len(monitors) - 1; i >= 0 && removalsAllowed > 0; i-- {
		em := monitors[i]
		if em.recommendedState != candidateOut {
			continue
		}

		// Skip performance-based removals if only allowing constraint removals
		if skipPerformance && !isMandatoryRemoval(em) {
			continue
		}

		changes = append(changes, statusChange{
			monitorID:  em.monitor.ID,
			fromStatus: fromStatus,
			toStatus:   toStatus,
			reason:     "gradual removal (health or constraints)",
		})
		removalsAllowed--
	}

	return changes
}

// Rule 2 (Gradual Constraint Removal): Gradual removal of candidateOut monitors
func (sl *Selector) applyRule2GradualConstraintRemoval(
	ctx context.Context,
	selCtx selectionContext,
	activeMonitors []evaluatedMonitor,
	testingMonitors []evaluatedMonitor,
	currentActiveMonitors int,
) []statusChange {
	// Process active removals
	activeChanges := sl.processRemovals(ctx, activeMonitors,
		ntpdb.ServerScoresStatusActive, ntpdb.ServerScoresStatusTesting,
		currentActiveMonitors, max(1, selCtx.targetNumber-2),
		selCtx.limits.activeRemovals, currentActiveMonitors)

	// Calculate testing count after demotions
	testingCount := len(testingMonitors)
	for _, c := range activeChanges {
		if c.toStatus == ntpdb.ServerScoresStatusTesting {
			testingCount++
		}
	}

	// Process testing removals with updated count
	testingChanges := sl.processRemovals(ctx, testingMonitors,
		ntpdb.ServerScoresStatusTesting, ntpdb.ServerScoresStatusCandidate,
		testingCount, max(1, baseTestingTarget-2),
		selCtx.limits.testingRemovals, currentActiveMonitors)

	return append(activeChanges, testingChanges...)
}

// Rule 1.5 (Active Excess Demotion): Demote excess healthy active monitors when over target
func (sl *Selector) applyRule1_5ActiveExcessDemotion(
	ctx context.Context,
	selCtx selectionContext,
	activeMonitors []evaluatedMonitor,
	workingActiveCount int,
	workingTestingCount int,
	demotionsSoFar int,
) ruleResult {
	var changes []statusChange

	if workingActiveCount > selCtx.targetNumber &&
		workingActiveCount > 1 && // Never reduce to 0
		!selCtx.emergencyOverride &&
		selCtx.limits.activeRemovals > demotionsSoFar {

		excessActive := workingActiveCount - selCtx.targetNumber

		// Reserve demotion budget for constraint violations
		constraintDemotionsNeeded := 0
		for _, em := range activeMonitors {
			if em.recommendedState == candidateOut {
				constraintDemotionsNeeded++
			}
		}
		reservedDemotions := min(constraintDemotionsNeeded, selCtx.limits.activeRemovals-demotionsSoFar)
		availableDemotions := max(0, selCtx.limits.activeRemovals-demotionsSoFar-reservedDemotions)
		demotionsNeeded := min(excessActive, availableDemotions)

		if demotionsNeeded > 0 {
			actualDemotions := 0
			demote := func(em evaluatedMonitor) {
				changes = append(changes, statusChange{
					monitorID:  em.monitor.ID,
					fromStatus: ntpdb.ServerScoresStatusActive,
					toStatus:   ntpdb.ServerScoresStatusTesting,
					reason:     "excess active demotion",
				})
				workingActiveCount--
				workingTestingCount++
				actualDemotions++
			}

			// Rows with a soft violation go first, worst first: they
			// only stay until a swap replaces them
			var others []evaluatedMonitor
			for i := len(activeMonitors) - 1; i >= 0 && actualDemotions < demotionsNeeded; i-- {
				if activeMonitors[i].recommendedState == candidateReplace {
					demote(activeMonitors[i])
				}
			}
			for _, em := range activeMonitors {
				if em.recommendedState != candidateReplace {
					others = append(others, em)
				}
			}

			// Use existing sort order - take worst performers from end of list
			startIndex := max(0, len(others)-(demotionsNeeded-actualDemotions))
			for i := startIndex; i < len(others) && actualDemotions < demotionsNeeded; i++ {
				em := others[i]
				// Only demote healthy monitors (not ones already marked for demotion/blocking)
				if em.recommendedState != candidateOut && em.recommendedState != candidateBlock {
					demote(em)
				}
			}

			sl.log.InfoContext(ctx, "demoted excess active monitors",
				"count", actualDemotions,
				"newActiveCount", workingActiveCount,
				"newTestingCount", workingTestingCount)
		}
	}

	return ruleResult{
		changes:      changes,
		activeCount:  workingActiveCount,
		testingCount: workingTestingCount,
	}
}

// Rule 3 (Testing to Active Promotion): Promote from testing to active
func (sl *Selector) applyRule3TestingToActivePromotion(
	ctx context.Context,
	selCtx selectionContext,
	testingMonitors []evaluatedMonitor,
	activeMonitors []evaluatedMonitor,
	workingAccountLimits map[int64]*accountLimit,
	workingActiveCount int,
	workingTestingCount int,
) ruleResult {
	toAdd := max(0, selCtx.targetNumber-workingActiveCount)
	fillLimit := min(toAdd, selCtx.limits.promotions)

	emergency := selCtx.emergencyOverride && fillLimit > 0
	if emergency {
		sl.log.WarnContext(ctx, "emergency: zero active monitors",
			"testingMonitors", len(testingMonitors))
	}

	res := sl.promote(ctx, selCtx, sl.testingToActive(), testingMonitors, activeMonitors, workingAccountLimits, fillLimit)

	if emergency && res.filled == 0 && len(testingMonitors) > 0 {
		sl.log.WarnContext(ctx, "emergency: no testing monitor could be promoted to active (constraints, samples, health or budget)",
			"testingMonitors", len(testingMonitors))
	}

	return ruleResult{
		changes:      res.changes,
		activeCount:  workingActiveCount + res.activeDelta,
		testingCount: workingTestingCount + res.testingDelta,
	}
}

// Rule 5 (Candidate to Testing Promotion): Promote candidates to testing
func (sl *Selector) applyRule5CandidateToTestingPromotion(
	ctx context.Context,
	selCtx selectionContext,
	candidateMonitors []evaluatedMonitor,
	testingMonitors []evaluatedMonitor,
	workingAccountLimits map[int64]*accountLimit,
	workingActiveCount int,
	workingTestingCount int,
) ruleResult {
	if selCtx.limits.promotions <= 0 || len(candidateMonitors) == 0 {
		return ruleResult{activeCount: workingActiveCount, testingCount: workingTestingCount}
	}

	// The testing pool grows with the active gap; fill at most 2 per review
	activeGap := max(0, selCtx.targetNumber-workingActiveCount)
	dynamicTestingTarget := baseTestingTarget + activeGap
	testingCapacity := max(0, dynamicTestingTarget-workingTestingCount)
	fillLimit := min(min(selCtx.limits.promotions, 2), testingCapacity)

	sl.log.InfoContext(
		ctx, "rule 5: capacity-based promotion analysis",
		slog.Int("promotionBudget", selCtx.limits.promotions),
		slog.Int("candidates", len(candidateMonitors)),
		slog.Int("testing", len(testingMonitors)),
		slog.Int("workingActiveCount", workingActiveCount),
		slog.Int("workingTestingCount", workingTestingCount),
		slog.Int("targetNumber", selCtx.targetNumber),
		slog.Int("dynamicTestingTarget", dynamicTestingTarget),
		slog.Int("testingCapacity", testingCapacity),
		slog.Int("fillLimit", fillLimit),
	)

	res := sl.promote(ctx, selCtx, sl.candidateToTesting(), candidateMonitors, testingMonitors, workingAccountLimits, fillLimit)

	return ruleResult{
		changes:      res.changes,
		activeCount:  workingActiveCount + res.activeDelta,
		testingCount: workingTestingCount + res.testingDelta,
	}
}

// Rule 2.5 (Testing Pool Management): Demote excess testing monitors based on dynamic target
func (sl *Selector) applyRule2_5TestingPoolManagement(
	ctx context.Context,
	selCtx selectionContext,
	testingMonitors []evaluatedMonitor,
	workingActiveCount int,
	workingTestingCount int,
	existingChanges []statusChange,
) ruleResult {
	var changes []statusChange

	// Calculate dynamic testing target based on working active monitor gap
	activeGap := max(0, selCtx.targetNumber-workingActiveCount)
	dynamicTestingTarget := baseTestingTarget + activeGap

	if workingTestingCount > dynamicTestingTarget {
		excessTesting := workingTestingCount - dynamicTestingTarget

		// Count how many testing demotions have already been made
		testingDemotionsSoFar := 0
		for _, change := range existingChanges {
			if change.fromStatus == ntpdb.ServerScoresStatusTesting && change.toStatus == ntpdb.ServerScoresStatusCandidate {
				testingDemotionsSoFar++
			}
		}

		dynamicTestingRemovalsRemaining := max(0, selCtx.limits.testingRemovals-testingDemotionsSoFar)
		demotionsNeeded := min(excessTesting, dynamicTestingRemovalsRemaining)

		if demotionsNeeded > 0 {
			sl.log.InfoContext(ctx, "demoting excess testing monitors",
				"currentTesting", workingTestingCount,
				"dynamicTarget", dynamicTestingTarget,
				"activeGap", activeGap,
				"excessTesting", excessTesting,
				"demotionsNeeded", demotionsNeeded)
		}

		// Demote rows with a soft violation first, then the
		// worst-performing healthy testing monitors, each worst first
		demoted := 0
		eligible := []func(evaluatedMonitor) bool{
			func(em evaluatedMonitor) bool { return em.recommendedState == candidateReplace },
			// Skip if already marked for demotion/blocking or has violations
			func(em evaluatedMonitor) bool {
				return em.recommendedState != candidateOut && em.recommendedState != candidateBlock &&
					(em.currentViolation == nil || em.currentViolation.Type == violationNone)
			},
		}
		for _, ok := range eligible {
			for i := len(testingMonitors) - 1; i >= 0 && demoted < demotionsNeeded; i-- {
				em := testingMonitors[i]
				if !ok(em) {
					continue
				}
				changes = append(changes, statusChange{
					monitorID:  em.monitor.ID,
					fromStatus: ntpdb.ServerScoresStatusTesting,
					toStatus:   ntpdb.ServerScoresStatusCandidate,
					reason:     "excess testing monitors",
				})
				demoted++
				workingTestingCount--
			}
		}
	}

	return ruleResult{
		changes:      changes,
		activeCount:  workingActiveCount, // activeCount stays same
		testingCount: workingTestingCount,
	}
}

// Rule 6 (Bootstrap Promotion): Bootstrap case - if no testing monitors exist, promote candidates
func (sl *Selector) applyRule6BootstrapPromotion(
	ctx context.Context,
	selCtx selectionContext,
	testingMonitors []evaluatedMonitor,
	candidateMonitors []evaluatedMonitor,
	workingAccountLimits map[int64]*accountLimit,
	workingActiveCount int,
	workingTestingCount int,
) ruleResult {
	var changes []statusChange

	// Bootstrap case - if no testing monitors exist, promote candidates to reach target.
	// Candidates without samples aren't eligible, so the log lines and the
	// check below count only the eligible ones.
	var healthyCandidates, otherCandidates []evaluatedMonitor
	if len(testingMonitors) == 0 {
		// Sort candidates by health first, then by global status
		healthyCandidates, otherCandidates = filterBootstrapCandidates(candidateMonitors)
	}
	eligibleCandidates := len(healthyCandidates) + len(otherCandidates)

	if len(testingMonitors) == 0 && len(candidateMonitors) > 0 && eligibleCandidates == 0 {
		sl.log.DebugContext(ctx, "bootstrap: no testing monitors and no eligible candidates",
			"candidates", len(candidateMonitors))
	}

	if eligibleCandidates > 0 {
		// In bootstrap scenario, we can promote up to baseTestingTarget at once
		bootstrapPromotions := baseTestingTarget
		promoted := 0

		sl.log.Info("bootstrap: no testing monitors, promoting candidates to start monitoring",
			"candidatesAvailable", eligibleCandidates,
			"baseTestingTarget", baseTestingTarget,
			"bootstrapPromotions", bootstrapPromotions)

		// Bootstrap candidate groups: healthy first, then others
		bootstrapGroups := []struct {
			monitors []evaluatedMonitor
			name     string
		}{
			{healthyCandidates, "healthy"},
			{otherCandidates, "other"},
		}

		for _, group := range bootstrapGroups {
			for _, em := range group.monitors {
				if promoted >= bootstrapPromotions {
					break
				}

				baseReason := "bootstrap: promoting candidate"
				if group.name == "healthy" {
					baseReason = "bootstrap: promoting healthy candidate"
				}

				req := promotionRequest{
					monitor:       &em.monitor,
					server:        selCtx.server,
					workingLimits: workingAccountLimits,
					planned:       selCtx.planned,
					fromStatus:    ntpdb.ServerScoresStatusCandidate,
					toStatus:      ntpdb.ServerScoresStatusTesting,
					reason:        selCtx.promotionReason(baseReason, ntpdb.ServerScoresStatusTesting, true),
					kind:          promotionFill,
					budget:        selCtx.budget,
				}

				if result := sl.attemptPromotion(req); result.success {
					changes = append(changes, *result.change)
					workingTestingCount += result.testingIncrement
					promoted++
				}
			}
		}

		if promoted == 0 {
			sl.log.Warn("bootstrap: unable to promote any candidates due to constraints or the promotion budget",
				"candidatesAvailable", eligibleCandidates)
		}
	}

	return ruleResult{
		changes:      changes,
		activeCount:  workingActiveCount, // activeCount stays same for candidate->testing
		testingCount: workingTestingCount,
	}
}

// Rule 7 (Constraint Resolution): Check paused monitors for constraint resolution
func (sl *Selector) applyRule7ConstraintResolution(
	ctx context.Context,
	selCtx selectionContext,
	pausedMonitors []evaluatedMonitor,
) []statusChange {
	var changes []statusChange

	for _, eval := range pausedMonitors {
		monitor := eval.monitor

		// Get pause reason from the monitor
		var pauseReasonValue pauseReason
		if monitor.PauseReason != nil {
			pauseReasonValue = pauseReason(*monitor.PauseReason)
		} else {
			// Default to constraint violation for backward compatibility
			pauseReasonValue = pauseConstraintViolation
		}

		// Check if we should evaluate this monitor based on timing
		if !sl.shouldCheckConstraintResolution(monitor, pauseReasonValue) {
			continue
		}

		// Check if constraints are now resolved
		if sl.checkConstraintResolution(monitor, selCtx.server, selCtx.accountLimits) {
			changes = append(changes, statusChange{
				monitorID:  monitor.ID,
				fromStatus: ntpdb.ServerScoresStatusPaused,
				toStatus:   ntpdb.ServerScoresStatusReserve,
				reason:     "constraint resolution: unpausing resolved constraint",
			})

			sl.log.Info("unpausing monitor due to constraint resolution",
				"serverID", selCtx.server.ID,
				"monitorID", monitor.ID,
				"pauseReason", pauseReasonValue,
				"violationType", monitor.ConstraintViolationType)

			// Limit constraint resolution changes per run to prevent oscillation
			if len(changes) >= 2 {
				break
			}
		}
		// Always update last constraint check timestamp for evaluated monitors
		// Note: This will be handled by the status change tracking or in the main selector loop
	}

	return changes
}

// Rule 8 (Out-of-Order Optimization): Handle out-of-order situations (currently disabled)
func (sl *Selector) applyRule8OutOfOrderOptimization(
	ctx context.Context,
	selCtx selectionContext,
) ruleResult {
	// Rule 8 (Out-of-Order Optimization): Handle out-of-order situations (disabled for now to respect change limits)
	// TODO: Implement out-of-order logic that respects allowedChanges limits
	return ruleResult{
		changes:      []statusChange{},
		activeCount:  0, // No changes
		testingCount: 0, // No changes
	}
}

// initializeWorkingCounts sets up initial working state from monitor counts
func (sl *Selector) initializeWorkingCounts(
	activeMonitors []evaluatedMonitor,
	testingMonitors []evaluatedMonitor,
	evaluatedMonitors []evaluatedMonitor,
) workingState {
	return workingState{
		activeCount:    len(activeMonitors),
		testingCount:   len(testingMonitors),
		healthyActive:  sl.countHealthy(activeMonitors),
		healthyTesting: sl.countHealthy(testingMonitors),
		blockedCount:   sl.countBlocked(evaluatedMonitors),
	}
}

// updateWorkingCountsForChanges applies planned changes to working counts
func (sl *Selector) updateWorkingCountsForChanges(
	state workingState,
	changes []statusChange,
) workingState {
	for _, change := range changes {
		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus != ntpdb.ServerScoresStatusActive {
			state.activeCount--
		}
		if change.toStatus == ntpdb.ServerScoresStatusTesting {
			state.testingCount++
		}
		if change.fromStatus == ntpdb.ServerScoresStatusTesting && change.toStatus != ntpdb.ServerScoresStatusTesting {
			state.testingCount--
		}
	}
	return state
}

// calculateSafetyLimits applies emergency safeguards and safety checks
func (sl *Selector) calculateSafetyLimits(
	ctx context.Context,
	state workingState,
	targetNumber int,
	limits changeLimits,
	evaluatedMonitors []evaluatedMonitor,
) workingState {
	// Emergency safeguards
	if targetNumber > len(evaluatedMonitors) && state.healthyActive < state.activeCount {
		sl.log.Warn("emergency: not enough healthy monitors available",
			"targetNumber", targetNumber,
			"totalMonitors", len(evaluatedMonitors),
			"healthyActive", state.healthyActive,
			"currentActive", state.activeCount)
		state.maxRemovals = 0 // No changes in emergency situation
		return state
	}

	maxRemovals := limits.activeRemovals

	// Safety: don't remove monitors if we're at/below target and don't have enough healthy
	if state.activeCount <= targetNumber && state.healthyActive < targetNumber {
		if state.activeCount > 0 {
			maxRemovals = 0
		}
	}

	// Emergency: never remove all active monitors
	if maxRemovals >= state.activeCount && state.activeCount > 0 {
		maxRemovals = state.activeCount - 1
		sl.log.Warn("emergency: limiting removals to prevent zero active monitors",
			"originalMaxRemovals", limits.activeRemovals,
			"adjustedMaxRemovals", maxRemovals,
			"currentActive", state.activeCount)
	}

	state.maxRemovals = maxRemovals
	return state
}

// performFinalValidation validates final counts against targets
func (sl *Selector) performFinalValidation(
	ctx context.Context,
	state workingState,
	targetActiveMonitors int,
	server *serverInfo,
) {
	if state.activeCount > targetActiveMonitors {
		sl.log.ErrorContext(ctx, "CRITICAL: active monitor count exceeds target after selection",
			"finalActiveCount", state.activeCount,
			"target", targetActiveMonitors,
			"serverID", server.ID)
	}

	finalTestingTarget := baseTestingTarget + max(0, targetActiveMonitors-state.activeCount)
	if state.testingCount > finalTestingTarget {
		sl.log.ErrorContext(ctx, "CRITICAL: testing monitor count exceeds target after selection",
			"finalTestingCount", state.testingCount,
			"target", finalTestingTarget,
			"serverID", server.ID)
	}
}

// applySelectionRules determines what status changes should be made
//
// Selection Rules (executed in order):
//
//	Rule 1 (Immediate Blocking): Remove monitors that should be blocked immediately
//	Rule 2 (Gradual Constraint Removal): Gradual removal of candidateOut monitors (with limits)
//	Rule 1.5 (Active Excess Demotion): Demote excess healthy active monitors when over target
//	Rule 3 (Testing to Active Promotion): Promote from testing to active (iterative constraint checking)
//	Rule 5 (Candidate to Testing Promotion): Promote candidates to testing (iterative constraint checking)
//	Rule 2.5 (Testing Pool Management): Demote excess testing monitors based on dynamic target
//	Rule 6 (Bootstrap Promotion): Bootstrap case - if no testing monitors exist, promote candidates to reach target
//	Rule 7 (Constraint Resolution): Check paused monitors for constraint resolution; they go to reserve
//	Rule 8 (Out-of-Order Optimization): Handle out-of-order situations (disabled for now)
//
// Reserve rows take no part in any rule but Rule 7 (as its target): they
// are left out of every count and safeguard. The trial rule (applyTrialRule)
// runs after these rules.
func (sl *Selector) applySelectionRules(
	ctx context.Context,
	evaluatedMonitors []evaluatedMonitor,
	server *serverInfo,
	accountLimits map[int64]*accountLimit,
	budget *promotionBudget,
) []statusChange {
	// Categorize monitors by current status. Reserve rows are dropped and
	// evaluatedMonitors holds the others from here on.
	var (
		activeMonitors    []evaluatedMonitor
		testingMonitors   []evaluatedMonitor
		candidateMonitors []evaluatedMonitor
		pausedMonitors    []evaluatedMonitor
	)

	allEvaluated := evaluatedMonitors
	evaluatedMonitors = make([]evaluatedMonitor, 0, len(allEvaluated))
	for _, em := range allEvaluated {
		if em.monitor.ServerStatus == ntpdb.ServerScoresStatusReserve {
			continue
		}
		evaluatedMonitors = append(evaluatedMonitors, em)

		switch em.monitor.ServerStatus {
		case ntpdb.ServerScoresStatusActive:
			activeMonitors = append(activeMonitors, em)
		case ntpdb.ServerScoresStatusTesting:
			testingMonitors = append(testingMonitors, em)
		case ntpdb.ServerScoresStatusCandidate:
			candidateMonitors = append(candidateMonitors, em)
		case ntpdb.ServerScoresStatusPaused:
			pausedMonitors = append(pausedMonitors, em)
		}
	}

	// Initialize working state and limits. Safeguards that compare against the
	// number of monitors available only look at rows with samples; candidate
	// and paused rows that haven't reported would otherwise change them.
	sampled := withSamples(evaluatedMonitors)
	targetNumber := targetActiveMonitors
	limits := calculateChangeLimits(len(activeMonitors), sl.countBlocked(sampled))
	state := sl.initializeWorkingCounts(activeMonitors, testingMonitors, sampled)
	emergencyOverride := (len(activeMonitors) == 0)

	// Apply safety limits and emergency safeguards
	state = sl.calculateSafetyLimits(ctx, state, targetNumber, limits, sampled)

	// Check if there are any constraint violations to process. Active and
	// testing rows without samples count: demoting them is the cleanup the
	// emergency check below must not block.
	hasConstraintViolations := false
	for _, em := range evaluatedMonitors {
		if em.recommendedState != candidateOut {
			continue
		}
		if em.monitor.HasMetrics || inService(em.monitor.ServerStatus) {
			hasConstraintViolations = true
			break
		}
	}

	// Only block ALL changes in truly dire emergency situations:
	// 1. We need more monitors than exist AND
	// 2. We have no healthy monitors to work with AND
	// 3. There are no constraint violations to clean up
	emergencyBlockAll := targetNumber > len(sampled) &&
		state.healthyActive == 0 && state.healthyTesting == 0 &&
		!hasConstraintViolations

	if emergencyBlockAll {
		return []statusChange{} // Emergency: no changes
	}

	// Log initial state
	sl.log.Debug("current monitor counts and limits",
		"active", state.activeCount,
		"healthyActive", state.healthyActive,
		"testing", state.testingCount,
		"healthyTesting", state.healthyTesting,
		"candidates", len(candidateMonitors),
		"blocked", state.blockedCount,
		"allowedChanges", limits.activeRemovals,
		"maxRemovals", state.maxRemovals)

	// Create working copy of account limits for iterative constraint checking
	workingAccountLimits := make(map[int64]*accountLimit)
	for k, v := range accountLimits {
		workingAccountLimits[k] = &accountLimit{
			AccountID:    v.AccountID,
			MaxPerServer: v.MaxPerServer,
			ActiveCount:  v.ActiveCount,
			TestingCount: v.TestingCount,
		}
	}

	// Create selection context for all rules
	selCtx := selectionContext{
		evaluatedMonitors: evaluatedMonitors,
		server:            server,
		accountLimits:     accountLimits,
		planned:           newPlannedRows(allEvaluated),
		limits:            limits,
		targetNumber:      targetNumber,
		emergencyOverride: emergencyOverride,
		budget:            budget,
	}

	// record adds a rule's changes to the review and to selCtx.planned, so
	// the rules after it check their promotions against them.
	var allChanges []statusChange
	record := func(changes []statusChange) {
		allChanges = append(allChanges, changes...)
		selCtx.planned.apply(changes)
	}

	// unchanged leaves out the rows changed earlier in the review, so a
	// rule doesn't promote, swap out or demote a row a rule before it
	// already moved. Rules 1, 2 and 1.5 pick rows by recommended state and
	// can't pick each other's rows, so they get the full lists.
	unchanged := func(monitors []evaluatedMonitor) []evaluatedMonitor {
		return withoutChanged(monitors, allChanges)
	}

	// Rule 1 (Immediate Blocking): Remove monitors that should be blocked immediately
	rule1Changes := sl.applyRule1ImmediateBlocking(ctx, selCtx, activeMonitors, testingMonitors)
	record(rule1Changes)
	state = sl.updateWorkingCountsForChanges(state, rule1Changes)

	// Rule 2 (Gradual Constraint Removal): Gradual removal of candidateOut monitors
	rule2Changes := sl.applyRule2GradualConstraintRemoval(ctx, selCtx, activeMonitors, testingMonitors, len(activeMonitors))
	record(rule2Changes)
	state = sl.updateWorkingCountsForChanges(state, rule2Changes)

	// Count demotions so far for Rule 1.5
	demotionsSoFar := 0
	for _, change := range allChanges {
		if change.fromStatus == ntpdb.ServerScoresStatusActive && change.toStatus != ntpdb.ServerScoresStatusActive {
			demotionsSoFar++
		}
	}

	// Rule 1.5 (Active Excess Demotion): Demote excess healthy active monitors when over target
	rule1_5Result := sl.applyRule1_5ActiveExcessDemotion(ctx, selCtx, activeMonitors, state.activeCount, state.testingCount, demotionsSoFar)
	record(rule1_5Result.changes)
	state.activeCount = rule1_5Result.activeCount
	state.testingCount = rule1_5Result.testingCount

	// Rule 3 (Testing to Active Promotion): Promote from testing to active
	sl.log.InfoContext(
		ctx, "Rule 3: starting testing to active promotion",
		slog.Int("promotion_budget_before", selCtx.limits.promotions),
		slog.Int("active_count", state.activeCount),
		slog.Int("testing_count", state.testingCount),
	)
	rule3Result := sl.applyRule3TestingToActivePromotion(ctx, selCtx, unchanged(testingMonitors), unchanged(activeMonitors), workingAccountLimits, state.activeCount, state.testingCount)
	record(rule3Result.changes)
	state.activeCount = rule3Result.activeCount
	state.testingCount = rule3Result.testingCount

	// Update promotion budget after Rule 3
	promotionsUsedByRule3 := len(rule3Result.changes)
	selCtx.limits.promotions = max(0, selCtx.limits.promotions-promotionsUsedByRule3)

	sl.log.InfoContext(
		ctx, "Rule 3: completed testing to active promotion",
		slog.Int("promotions_used", promotionsUsedByRule3),
		slog.Int("promotion_budget_remaining", selCtx.limits.promotions),
	)

	// Rule 5 (Candidate to Testing Promotion): Promote candidates to testing
	sl.log.InfoContext(
		ctx, "Rule 5: starting candidate to testing promotion",
		slog.Int("promotion_budget", selCtx.limits.promotions),
		slog.Int("candidates", len(candidateMonitors)),
		slog.Int("testing", len(testingMonitors)),
	)
	rule5Result := sl.applyRule5CandidateToTestingPromotion(ctx, selCtx, unchanged(candidateMonitors), unchanged(testingMonitors), workingAccountLimits, state.activeCount, state.testingCount)
	record(rule5Result.changes)
	state.testingCount = rule5Result.testingCount

	// Rule 2.5 (Testing Pool Management): Demote excess testing monitors based on dynamic target
	rule2_5Result := sl.applyRule2_5TestingPoolManagement(ctx, selCtx, unchanged(testingMonitors), state.activeCount, state.testingCount, allChanges)
	record(rule2_5Result.changes)
	state.testingCount = rule2_5Result.testingCount

	// Rule 7 (Constraint Resolution): Check paused monitors for constraint resolution
	rule7Changes := sl.applyRule7ConstraintResolution(ctx, selCtx, pausedMonitors)
	record(rule7Changes)

	// Rule 6 (Bootstrap Promotion): Bootstrap case - if no testing monitors exist, promote candidates.
	// Candidates Rule 5 already promoted are left out so they aren't promoted twice.
	rule6Result := sl.applyRule6BootstrapPromotion(ctx, selCtx, testingMonitors, unchanged(candidateMonitors), workingAccountLimits, state.activeCount, state.testingCount)
	record(rule6Result.changes)
	state.testingCount = rule6Result.testingCount

	// Rule 8 (Out-of-Order Optimization): Handle out-of-order situations (disabled)
	_ = sl.applyRule8OutOfOrderOptimization(ctx, selCtx)

	// Final safety validation
	sl.performFinalValidation(ctx, state, targetNumber, server)

	// Legacy logging for backward compatibility
	allowedChanges := limits.activeRemovals
	sl.log.Debug("planned changes",
		"totalChanges", len(allChanges),
		"allowedChanges", allowedChanges,
		"finalActiveCount", state.activeCount,
		"finalTestingCount", state.testingCount)

	return allChanges
}

// calculateChangeLimits determines separate limits for different status change types
func calculateChangeLimits(currentActiveMonitors, blockedMonitors int) changeLimits {
	// Per-status limits can be more generous since they don't compete with each other
	base := 2 // Increased from 1 to allow more efficient processing
	if blockedMonitors > 1 {
		base = 3 // Increased from 2
	}
	if currentActiveMonitors == 0 {
		base = 4 // bootstrap mode (unchanged)
	}

	return changeLimits{
		activeRemovals:  base,
		testingRemovals: base,
		promotions:      base,
	}
}

// applyStatusChange executes a single status change
func (sl *Selector) applyStatusChange(
	ctx context.Context,
	db ntpdb.QuerierTx,
	serverID int64,
	change statusChange,
	monitor *monitorCandidate,
) error {
	// All transitions now involve existing server_scores entries
	err := db.UpdateServerScoreStatus(ctx, ntpdb.UpdateServerScoreStatusParams{
		MonitorID: change.monitorID,
		ServerID:  serverID,
		Status:    change.toStatus,
	})
	if err != nil {
		return fmt.Errorf("failed to update server score status: %w", err)
	}

	// Track successful status change in metrics
	if sl.metrics != nil {
		sl.metrics.TrackStatusChange(monitor, change.fromStatus, change.toStatus, change.reason)
	}

	return nil
}

// Helper methods for selection logic

// countHealthy counts the healthy rows that stay: candidateIn, and
// candidateReplace rows, which keep monitoring until they are replaced.
func (sl *Selector) countHealthy(monitors []evaluatedMonitor) int {
	count := 0
	for _, em := range monitors {
		if em.monitor.IsHealthy &&
			(em.recommendedState == candidateIn || em.recommendedState == candidateReplace) {
			count++
		}
	}
	return count
}

func (sl *Selector) countGloballyActive(monitors []evaluatedMonitor) int {
	count := 0
	for _, em := range monitors {
		if em.monitor.GlobalStatus == ntpdb.MonitorsStatusActive {
			count++
		}
	}
	return count
}

func (sl *Selector) countBlocked(monitors []evaluatedMonitor) int {
	count := 0
	for _, em := range monitors {
		if em.recommendedState == candidateBlock {
			count++
		}
	}
	return count
}

func (sl *Selector) countCandidateOut(monitors []evaluatedMonitor) int {
	count := 0
	for _, em := range monitors {
		if em.recommendedState == candidateOut {
			count++
		}
	}
	return count
}

// min returns the smaller of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// max returns the larger of two integers
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (sl *Selector) calculateNeededCandidates(active, testing, candidates int) int {
	// We want a buffer of candidates ready to be promoted
	// Target: enough to replace both active and testing pools (using base testing target)
	targetCandidates := targetActiveMonitors + baseTestingTarget
	current := candidates

	if current < targetCandidates {
		return targetCandidates - current
	}
	return 0
}

func (sl *Selector) handleOutOfOrder(
	active []evaluatedMonitor,
	testing []evaluatedMonitor,
	changes []statusChange,
) []statusChange {
	// Build newStatusList to check for out-of-order situations
	nsl := newStatusList{}

	// The status of each row accounts for the planned changes
	statusOf := statusAfter(changes)
	for _, em := range append(active, testing...) {
		nsl = append(nsl, newStatus{
			MonitorID:     em.monitor.ID,
			CurrentStatus: statusOf(em),
			NewState:      em.recommendedState,
		})
	}

	// Check if out of order
	if bestID, replaceID, found := nsl.IsOutOfOrder(); found {
		// Add swap changes
		changes = append(changes, statusChange{
			monitorID:  bestID,
			fromStatus: ntpdb.ServerScoresStatusTesting,
			toStatus:   ntpdb.ServerScoresStatusActive,
			reason:     "out-of-order promotion",
		})
		changes = append(changes, statusChange{
			monitorID:  replaceID,
			fromStatus: ntpdb.ServerScoresStatusActive,
			toStatus:   ntpdb.ServerScoresStatusTesting,
			reason:     "out-of-order demotion",
		})
	}

	return changes
}
