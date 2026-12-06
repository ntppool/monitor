package selector

import (
	"context"
	"fmt"
	"log/slog"

	"go.ntppool.org/monitor/monitorsettings"
	"go.ntppool.org/monitor/ntpdb"
)

// promotionStep is the promotion across one status boundary: testing to
// active (Rule 3) or candidate to testing (Rule 5). Both rules fill free
// slots first, then let better rows replace worse ones; promote runs both
// phases for either rule.
type promotionStep struct {
	rule string // for log messages
	from ntpdb.ServerScoresStatus
	to   ntpdb.ServerScoresStatus

	// minCount is the sample count a row needs to be promoted.
	minCount int64
	// fillEligible, when set, limits the rows promoted into free slots.
	fillEligible func(evaluatedMonitor) bool
	fillReason   string

	// A replacement promotes a row from from to to and demotes a row from
	// to to from.
	swapPromoteReason string
	swapDemoteReason  string
	// swapCost is the promotion budget one replacement uses.
	swapCost int
}

// testingToActive is the step of Rule 3.
func (sl *Selector) testingToActive() promotionStep {
	return promotionStep{
		rule:              "rule 3",
		from:              ntpdb.ServerScoresStatusTesting,
		to:                ntpdb.ServerScoresStatusActive,
		minCount:          monitorsettings.Derive(sl.currentSettings()).TestingRequired,
		fillReason:        "promotion to active",
		swapPromoteReason: "active-testing swap (promote)",
		swapDemoteReason:  "active-testing swap (demote)",
		swapCost:          2,
	}
}

// candidateToTesting is the step of Rule 5. Only globally active or
// testing monitors that aren't unhealthy fill free slots: Rule 2 would
// demote an unhealthy one on the next review. Rule 6 (bootstrap) has its
// own fallback to unhealthy candidates.
func (sl *Selector) candidateToTesting() promotionStep {
	return promotionStep{
		rule:     "rule 5",
		from:     ntpdb.ServerScoresStatusCandidate,
		to:       ntpdb.ServerScoresStatusTesting,
		minCount: monitorsettings.Derive(sl.currentSettings()).CandidateRequired,
		fillEligible: func(em evaluatedMonitor) bool {
			return globallyLive(em) && !(em.monitor.HasMetrics && !em.monitor.IsHealthy)
		},
		fillReason:        "candidate to testing",
		swapPromoteReason: "replacement promotion",
		swapDemoteReason:  "replaced by better candidate",
		swapCost:          1,
	}
}

// promoteResult is the outcome of promote.
type promoteResult struct {
	changes      []statusChange
	filled       int // promotions into free slots
	activeDelta  int
	testingDelta int
}

// promote promotes rows of promotable (sorted best first) across step:
// first up to fillLimit of them into free slots, then, within the rest of
// the promotion budget, the ones not promoted yet replace worse rows of
// targets. The callers pass only rows with no change earlier in the review.
func (sl *Selector) promote(
	ctx context.Context,
	selCtx selectionContext,
	step promotionStep,
	promotable []evaluatedMonitor,
	targets []evaluatedMonitor,
	workingAccountLimits map[int64]*accountLimit,
	fillLimit int,
) promoteResult {
	var res promoteResult

	// Phase 1: fill free slots
	for _, em := range promotable {
		if res.filled >= fillLimit {
			break
		}
		if step.fillEligible != nil && !step.fillEligible(em) {
			continue
		}
		if em.monitor.Count < step.minCount {
			sl.log.DebugContext(
				ctx, step.rule+": skip monitor with insufficient data points",
				slog.Uint64("monitorID", uint64(em.monitor.ID)),
				slog.Int64("count", em.monitor.Count),
				slog.Int64("minRequired", step.minCount),
			)
			continue
		}

		req := promotionRequest{
			monitor:       &em.monitor,
			server:        selCtx.server,
			workingLimits: workingAccountLimits,
			planned:       selCtx.planned,
			fromStatus:    step.from,
			toStatus:      step.to,
			reason:        selCtx.promotionReason(step.fillReason, step.to, false),
			kind:          promotionFill,
			budget:        selCtx.budget,
		}
		if result := sl.attemptPromotion(req); result.success {
			res.changes = append(res.changes, *result.change)
			res.activeDelta += result.activeIncrement
			res.testingDelta += result.testingIncrement
			res.filled++
		}
	}

	// Phase 2: performance-based replacement. A row promoted in Phase 1
	// can't be promoted again as a replacer. A replacement moves one row
	// out and one in, so the counts don't change.
	budget := selCtx.limits.promotions - len(res.changes)
	replacers := withoutChanged(promotable, res.changes)
	if budget <= 0 || len(replacers) == 0 || len(targets) == 0 {
		sl.log.DebugContext(
			ctx, step.rule+": no performance replacement",
			slog.Int("budget", budget),
			slog.Int("replacers", len(replacers)),
			slog.Int("targets", len(targets)),
		)
		return res
	}

	swaps := sl.attemptPerformanceReplacement(ctx, selCtx, step, replacers, targets, workingAccountLimits, budget)
	res.changes = append(res.changes, swaps...)
	if len(swaps) > 0 {
		sl.log.InfoContext(
			ctx, step.rule+": performance replacement complete",
			slog.Uint64("serverID", uint64(selCtx.server.ID)),
			slog.Int("swaps", len(swaps)/2),
			slog.Int("total_changes", len(res.changes)),
		)
	}
	return res
}

// replaceOrder returns the rows of monitors (sorted best first) that a swap
// or excess trimming can move out, in the order to take them: the rows with
// a soft violation (candidateReplace), then the rows without a violation,
// each worst first. Rows leaving anyway (candidateOut, candidateBlock) or
// with another violation are left out.
func replaceOrder(monitors []evaluatedMonitor) []evaluatedMonitor {
	var soft, clean []evaluatedMonitor
	for i := len(monitors) - 1; i >= 0; i-- {
		em := monitors[i]
		switch {
		case em.recommendedState == candidateReplace:
			soft = append(soft, em)
		case em.recommendedState != candidateOut && em.recommendedState != candidateBlock && !violates(em):
			clean = append(clean, em)
		}
	}
	return append(soft, clean...)
}

// attemptPerformanceReplacement lets rows of replacerMonitors (sorted best
// first) replace rows of targetMonitors across step, within
// changesRemaining of the promotion budget, in the order of replaceOrder. A
// row with a soft violation is replaced by any healthy row with the samples
// for the step; a row without a violation only by a row that outperforms
// it.
func (sl *Selector) attemptPerformanceReplacement(
	ctx context.Context,
	selCtx selectionContext,
	step promotionStep,
	replacerMonitors []evaluatedMonitor,
	targetMonitors []evaluatedMonitor,
	workingAccountLimits map[int64]*accountLimit,
	changesRemaining int,
) []statusChange {
	var changes []statusChange
	replacements := 0

	sl.log.InfoContext(
		ctx, step.rule+": attempting performance replacements",
		slog.Uint64("serverID", uint64(selCtx.server.ID)),
		slog.Int("replacer_count", len(replacerMonitors)),
		slog.Int("target_count", len(targetMonitors)),
		slog.Int("budget", changesRemaining),
	)

	eligibleTargetMonitors := replaceOrder(targetMonitors)
	if len(eligibleTargetMonitors) == 0 {
		sl.log.DebugContext(ctx, "no eligible target monitors for replacement")
		return changes
	}

	eligibleReplacerMonitors := make([]evaluatedMonitor, 0)
	for _, em := range replacerMonitors {
		eligible := globallyLive(em)
		sl.log.DebugContext(
			ctx, "evaluating replacer monitor eligibility",
			slog.Uint64("monitorID", uint64(em.monitor.ID)),
			slog.String("globalStatus", string(em.monitor.GlobalStatus)),
			slog.Int("priority", em.monitor.Priority),
			slog.Int64("count", em.monitor.Count),
			slog.Bool("isEligible", eligible),
		)
		if eligible {
			eligibleReplacerMonitors = append(eligibleReplacerMonitors, em)
		}
	}

	sl.log.InfoContext(
		ctx, "replacer monitor filtering results",
		slog.Int("total_replacers", len(replacerMonitors)),
		slog.Int("eligible_replacers", len(eligibleReplacerMonitors)),
	)

	if len(eligibleReplacerMonitors) == 0 {
		sl.log.InfoContext(ctx, "no eligible replacer monitors for replacement - all filtered out")
		return changes
	}

	for _, targetMonitor := range eligibleTargetMonitors {
		soft := targetMonitor.recommendedState == candidateReplace

		// A swap is made in full or not at all
		if (replacements+1)*step.swapCost > changesRemaining {
			sl.log.DebugContext(
				ctx, "replacement budget exhausted",
				slog.Int("replacements", replacements),
				slog.Int("budget_used", replacements*step.swapCost),
			)
			break
		}

		// Try each replacer (best first) until one passes constraints. A
		// target without a violation needs one that outperforms it; a soft
		// violator one that is healthy. For a soft violator every replacer
		// may be tried, on every review until one passes, so its per-pair
		// lines log at debug.
		pairLevel := slog.LevelInfo
		if soft {
			pairLevel = slog.LevelDebug
		}
		for idx, replacerMonitor := range eligibleReplacerMonitors {
			if soft {
				if !replacerMonitor.monitor.HasMetrics || !replacerMonitor.monitor.IsHealthy {
					continue
				}
			} else if !sl.monitorOutperformsMonitor(ctx, replacerMonitor, targetMonitor) {
				// Since replacers are sorted best first, if this one doesn't outperform,
				// none of the remaining ones will either
				break
			}

			if replacerMonitor.monitor.Count < step.minCount {
				sl.log.LogAttrs(
					ctx, pairLevel, "replacer skipped: insufficient data points",
					slog.Uint64("replacerMonitorID", uint64(replacerMonitor.monitor.ID)),
					slog.Int64("count", replacerMonitor.monitor.Count),
					slog.Int64("minRequired", step.minCount),
				)
				continue
			}

			sl.log.LogAttrs(
				ctx, pairLevel, "considering performance-based swap",
				slog.Uint64("replacerMonitorID", uint64(replacerMonitor.monitor.ID)),
				slog.Int("replacer_priority", replacerMonitor.monitor.Priority),
				slog.Uint64("targetMonitorID", uint64(targetMonitor.monitor.ID)),
				slog.Int("target_priority", targetMonitor.monitor.Priority),
				slog.Bool("soft_violation", soft),
				slog.String("rule", step.rule),
			)

			// Create temporary copy of working limits to test the replacement
			tempWorkingLimits := sl.copyAccountLimits(workingAccountLimits)

			// Debug: Log original account limits for the replacer's account
			if replacerMonitor.monitor.AccountID != nil {
				if originalLimit, exists := workingAccountLimits[*replacerMonitor.monitor.AccountID]; exists {
					sl.log.DebugContext(
						ctx, "original account limits before replacement",
						slog.Uint64("replacerMonitorID", uint64(replacerMonitor.monitor.ID)),
						slog.Uint64("accountID", uint64(*replacerMonitor.monitor.AccountID)),
						slog.Int("originalActive", originalLimit.ActiveCount),
						slog.Int("originalTesting", originalLimit.TestingCount),
						slog.Int("originalTotal", originalLimit.ActiveCount+originalLimit.TestingCount),
					)
				}
			}

			// Apply the target demotion to temp limits first
			sl.updateAccountLimitsForPromotion(tempWorkingLimits, &targetMonitor.monitor, step.to, step.from)

			// Debug: Log temp account limits after simulated demotion
			if replacerMonitor.monitor.AccountID != nil {
				if tempLimit, exists := tempWorkingLimits[*replacerMonitor.monitor.AccountID]; exists {
					sl.log.DebugContext(
						ctx, "temp account limits after simulated demotion",
						slog.Uint64("replacerMonitorID", uint64(replacerMonitor.monitor.ID)),
						slog.Uint64("targetMonitorID", uint64(targetMonitor.monitor.ID)),
						slog.Uint64("accountID", uint64(*replacerMonitor.monitor.AccountID)),
						slog.Int("tempActive", tempLimit.ActiveCount),
						slog.Int("tempTesting", tempLimit.TestingCount),
						slog.Int("tempTotal", tempLimit.ActiveCount+tempLimit.TestingCount),
						slog.String("demotionTransition", fmt.Sprintf("%s->%s", step.to, step.from)),
					)
				}
			}

			// Replacing an unhealthy monitor or a soft violator is limited
			// less than replacing a healthy one with a better one
			kind := promotionPerformance
			if soft || !targetMonitor.monitor.IsHealthy {
				kind = promotionHealth
			}

			// The replacer's check sees the target leaving, in the planned
			// rows as in the account limits, so a replacer in the target's
			// diversity network isn't blocked by the row it replaces. Undone
			// below if the replacer is refused.
			selCtx.planned.setStatus(targetMonitor.monitor.ID, step.from)

			// Now test if the replacer can be promoted with the updated limits
			replacerReq := promotionRequest{
				monitor:       &replacerMonitor.monitor,
				server:        selCtx.server,
				workingLimits: tempWorkingLimits,
				planned:       selCtx.planned,
				fromStatus:    step.from,
				toStatus:      step.to,
				reason:        selCtx.promotionReason(step.swapPromoteReason, step.to, false),
				kind:          kind,
				budget:        selCtx.budget,
			}

			if promotionResult := sl.attemptPromotion(replacerReq); promotionResult.success {
				// Both moves are valid - perform the replacement
				demoteReason := step.swapDemoteReason
				if soft {
					demoteReason = "replaced: " + string(targetMonitor.currentViolation.Type)
				}
				changes = append(changes, statusChange{
					monitorID:  targetMonitor.monitor.ID,
					fromStatus: step.to,
					toStatus:   step.from,
					reason:     demoteReason,
				})
				changes = append(changes, statusChange{
					monitorID:  replacerMonitor.monitor.ID,
					fromStatus: step.from,
					toStatus:   step.to,
					reason:     step.swapPromoteReason,
				})

				// Update working limits for future iterations
				sl.updateAccountLimitsForPromotion(workingAccountLimits, &targetMonitor.monitor, step.to, step.from)
				sl.updateAccountLimitsForPromotion(workingAccountLimits, &replacerMonitor.monitor, step.from, step.to)

				// Remove used replacer from eligible list to prevent double-use
				eligibleReplacerMonitors = append(eligibleReplacerMonitors[:idx], eligibleReplacerMonitors[idx+1:]...)
				replacements++

				sl.log.InfoContext(
					ctx, "planned performance-based swap",
					slog.Uint64("replacerMonitorID", uint64(replacerMonitor.monitor.ID)),
					slog.Uint64("targetMonitorID", uint64(targetMonitor.monitor.ID)),
					slog.String("reason", demoteReason),
					slog.Int("priority_improvement", targetMonitor.monitor.Priority-replacerMonitor.monitor.Priority),
				)

				break // Move to next target monitor
			} else {
				selCtx.planned.setStatus(targetMonitor.monitor.ID, step.to)

				// A budget refusal repeats on every review until the
				// window passes, and the loop tries every pair, so it
				// logs at debug
				msg := "performance-based swap blocked by constraints"
				level := pairLevel
				if promotionResult.budgetRefused {
					msg = "performance-based swap refused by promotion budget"
					level = slog.LevelDebug
				}
				sl.log.LogAttrs(
					ctx, level, msg,
					slog.Uint64("replacerMonitorID", uint64(replacerMonitor.monitor.ID)),
					slog.Uint64("targetMonitorID", uint64(targetMonitor.monitor.ID)),
					slog.Int("replacer_priority", replacerMonitor.monitor.Priority),
					slog.Int("target_priority", targetMonitor.monitor.Priority),
					slog.Bool("soft_violation", soft),
				)
				// Continue to next replacer
			}
		}
	}

	return changes
}
