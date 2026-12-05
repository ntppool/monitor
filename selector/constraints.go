package selector

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"time"

	"go.ntppool.org/monitor/ntpdb"
)

// Hardcoded constraint values
const (
	defaultSubnetV4              = 24 // IPv4 subnet constraint (/24)
	defaultSubnetV6              = 48 // IPv6 subnet constraint (/48)
	defaultAccountLimitPerServer = 2  // Default max monitors per server per account

	// Network diversity constraints
	diversitySubnetV4 = 20 // IPv4 network diversity constraint (/20)
	diversitySubnetV6 = 44 // IPv6 network diversity constraint (/44)

	// Constraint resolution intervals
	constraintRecheckInterval = 8 * time.Hour   // Network/account constraints might resolve
	excessRecheckInterval     = 120 * time.Hour // Excess candidates (5 days for system stability)
)

// accountFlags represents the JSON structure in accounts.flags column
type accountFlags struct {
	MonitorLimit           int  `json:"monitor_limit"`             // Total monitors for account
	MonitorsPerServerLimit int  `json:"monitors_per_server_limit"` // Max monitors per server
	MonitorEnabled         bool `json:"monitor_enabled"`
}

// accountLimit tracks monitor limits and current usage for an account
type accountLimit struct {
	AccountID    int64
	MaxPerServer int
	ActiveCount  int // Current active monitors for this account on this server
	TestingCount int // Current testing monitors for this account on this server
}

// pauseReason represents the reason why a monitor was paused
type pauseReason string

const (
	pauseConstraintViolation pauseReason = "constraint" // Network/account constraints
	pauseExcess              pauseReason = "excess"     // Too many candidates (future use)
)

// isUnchangeableConstraint determines if a constraint violation type represents
// an unchangeable constraint that should result in paused status
func isUnchangeableConstraint(violationType constraintViolationType) bool {
	return violationType == violationNetworkSameSubnet ||
		violationType == violationAccount
}

// checkNetworkConstraint verifies that monitor and server are not in the same subnet
func (sl *Selector) checkNetworkConstraint(
	monitorIP string,
	serverIP string,
) error {
	if monitorIP == "" || serverIP == "" {
		return nil // Can't check without IPs
	}

	mAddr, err := netip.ParseAddr(monitorIP)
	if err != nil {
		return fmt.Errorf("invalid monitor IP: %w", err)
	}

	sAddr, err := netip.ParseAddr(serverIP)
	if err != nil {
		return fmt.Errorf("invalid server IP: %w", err)
	}

	// Must be same address family
	if mAddr.Is4() != sAddr.Is4() {
		return nil
	}

	var prefixLen int
	if mAddr.Is4() {
		prefixLen = defaultSubnetV4
	} else {
		prefixLen = defaultSubnetV6
	}

	// Check if in same subnet
	mPrefix, err := mAddr.Prefix(prefixLen)
	if err != nil {
		return fmt.Errorf("invalid prefix length %d: %w", prefixLen, err)
	}

	if mPrefix.Contains(sAddr) {
		return fmt.Errorf("monitor and server in same /%d network", prefixLen)
	}

	return nil
}

// diversityPrefix returns the diversity network of addr: its /20 (IPv4) or
// /44 (IPv6).
func diversityPrefix(addr netip.Addr) (netip.Prefix, error) {
	bits := diversitySubnetV6
	if addr.Is4() {
		bits = diversitySubnetV4
	}
	prefix, err := addr.Prefix(bits)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid prefix length %d: %w", bits, err)
	}
	return prefix, nil
}

// checkNetworkDiversityConstraint verifies that we don't have multiple monitors
// in the same /44 (IPv6) or /20 (IPv4) network for active and testing states.
// others are the server's rows with the status each has at this point of the
// review.
func (sl *Selector) checkNetworkDiversityConstraint(
	monitorID int64,
	monitorIP string,
	others []monitorCandidate,
	targetState ntpdb.ServerScoresStatus,
) error {
	if monitorIP == "" {
		return nil // Can't check without IP
	}

	candidateAddr, err := netip.ParseAddr(monitorIP)
	if err != nil {
		return fmt.Errorf("invalid monitor IP: %w", err)
	}

	// Get candidate's diversity network
	candidatePrefix, err := diversityPrefix(candidateAddr)
	if err != nil {
		return err
	}

	// Check against the other rows of the server
	for _, existing := range others {
		// Skip self
		if existing.ID == monitorID {
			continue
		}

		// Skip if no IP
		if existing.IP == "" {
			continue
		}

		// Only check active and testing monitors
		existingStatus := existing.ServerStatus
		if existingStatus != ntpdb.ServerScoresStatusActive &&
			existingStatus != ntpdb.ServerScoresStatusTesting {
			continue
		}

		// Parse existing monitor IP
		existingAddr, err := netip.ParseAddr(existing.IP)
		if err != nil {
			continue // Skip invalid IPs
		}

		// Must be same address family
		if candidateAddr.Is4() != existingAddr.Is4() {
			continue
		}

		// Check if in same diversity network
		if candidatePrefix.Contains(existingAddr) {
			// Special handling: if we're trying to promote to testing and there's already
			// an active monitor in this network, or if we're trying to promote to active
			// and there's already a testing or active monitor, it's a violation
			if (targetState == ntpdb.ServerScoresStatusTesting && existingStatus == ntpdb.ServerScoresStatusActive) ||
				(targetState == ntpdb.ServerScoresStatusActive && (existingStatus == ntpdb.ServerScoresStatusActive || existingStatus == ntpdb.ServerScoresStatusTesting)) ||
				(targetState == ntpdb.ServerScoresStatusTesting && existingStatus == ntpdb.ServerScoresStatusTesting) {
				return fmt.Errorf("monitor would conflict with existing %s monitor in same /%d network (%s)",
					existingStatus, candidatePrefix.Bits(), candidatePrefix.String())
			}
		}
	}

	return nil
}

// checkAccountConstraints verifies account-based constraints
func (sl *Selector) checkAccountConstraints(
	monitor *monitorCandidate,
	server *serverInfo,
	accountLimits map[int64]*accountLimit,
	targetState ntpdb.ServerScoresStatus, // What state are we trying to move to?
) error {
	// Check same account constraint
	if monitor.AccountID != nil && server.AccountID != nil {
		if *monitor.AccountID == *server.AccountID {
			return fmt.Errorf("monitor from same account as server")
		}
	}

	// Check account limits (per server, per state)
	if monitor.AccountID != nil {
		limit, exists := accountLimits[*monitor.AccountID]
		if !exists {
			// No specific limit loaded, this shouldn't happen
			// as loadAccountLimits should have populated all accounts
			return fmt.Errorf("account limit not loaded for account %d", *monitor.AccountID)
		}

		// State-based limits:
		// - active = X
		// - testing = X+1
		// - active+testing = X+1
		// - no limit on candidates

		maxActive := limit.MaxPerServer
		maxTesting := limit.MaxPerServer + 1
		maxTotal := limit.MaxPerServer + 1

		// Get current counts (excluding this monitor if already assigned)
		activeCount := limit.ActiveCount
		testingCount := limit.TestingCount

		// Don't count self
		switch monitor.ServerStatus {
		case ntpdb.ServerScoresStatusActive:
			activeCount--
		case ntpdb.ServerScoresStatusTesting:
			testingCount--
		}
		// Note: We don't track/limit candidate counts

		// Check limits based on target state
		switch targetState {
		case ntpdb.ServerScoresStatusActive:
			if activeCount >= maxActive {
				return fmt.Errorf("account %d at active limit (%d/%d)",
					limit.AccountID, activeCount, maxActive)
			}
			// Also check total limit (allow swaps at limit boundary, block only when over limit)
			if activeCount+testingCount > maxTotal {
				return fmt.Errorf("account %d at total limit (%d/%d)",
					limit.AccountID, activeCount+testingCount, maxTotal)
			}

		case ntpdb.ServerScoresStatusTesting:
			if testingCount >= maxTesting {
				return fmt.Errorf("account %d at testing limit (%d/%d)",
					limit.AccountID, testingCount, maxTesting)
			}
			// Also check total limit (allow swaps at limit boundary, block only when over limit)
			if activeCount+testingCount > maxTotal {
				return fmt.Errorf("account %d at total limit (%d/%d)",
					limit.AccountID, activeCount+testingCount, maxTotal)
			}

		case ntpdb.ServerScoresStatusCandidate:
			// No limits on candidate status - candidates are unconstrained by design
			// This allows monitors to be selected as candidates without worrying about limits,
			// and constraints are only checked when promoting to testing/active
			return nil

		default:
			// For other states (new), no limit checks needed
			return nil
		}
	}

	return nil
}

// checkConstraints performs all constraint validation
func (sl *Selector) checkConstraints(
	monitor *monitorCandidate,
	server *serverInfo,
	accountLimits map[int64]*accountLimit,
	targetState ntpdb.ServerScoresStatus,
	others []monitorCandidate,
) *constraintViolation {
	// Check network constraint
	if err := sl.checkNetworkConstraint(monitor.IP, server.IP); err != nil {
		violation := &constraintViolation{
			Type:    violationNetworkSameSubnet,
			Details: err.Error(),
		}
		// If we have a stored violation of the same type, preserve the timestamp
		if monitor.ConstraintViolationType != nil &&
			*monitor.ConstraintViolationType == string(violationNetworkSameSubnet) &&
			monitor.ConstraintViolationSince != nil {
			violation.Since = *monitor.ConstraintViolationSince
		} else {
			violation.Since = time.Now()
		}

		return violation
	}

	// Check account constraints
	if err := sl.checkAccountConstraints(monitor, server, accountLimits, targetState); err != nil {
		// Determine specific violation type
		violationType := violationAccount // Same account
		if monitor.AccountID != nil {
			if _, exists := accountLimits[*monitor.AccountID]; exists {
				// If we have limit info and still failed, it's a limit violation
				violationType = violationLimit
			}
		}

		violation := &constraintViolation{
			Type:    violationType,
			Details: err.Error(),
		}
		// If we have a stored violation of the same type, preserve the timestamp
		if monitor.ConstraintViolationType != nil &&
			*monitor.ConstraintViolationType == string(violationType) &&
			monitor.ConstraintViolationSince != nil {
			violation.Since = *monitor.ConstraintViolationSince
		} else {
			violation.Since = time.Now()
		}

		return violation
	}

	// Check network diversity constraints
	if err := sl.checkNetworkDiversityConstraint(monitor.ID, monitor.IP, others, targetState); err != nil {
		violation := &constraintViolation{
			Type:    violationNetworkDiversity,
			Details: err.Error(),
		}
		// If we have a stored violation of the same type, preserve the timestamp
		if monitor.ConstraintViolationType != nil &&
			*monitor.ConstraintViolationType == string(violationNetworkDiversity) &&
			monitor.ConstraintViolationSince != nil {
			violation.Since = *monitor.ConstraintViolationSince
		} else {
			violation.Since = time.Now()
		}

		return violation
	}

	return &constraintViolation{
		Type: violationNone,
	}
}

// buildAccountLimitsFromMonitors builds account limits from the monitor priority results
func (sl *Selector) buildAccountLimitsFromMonitors(monitors []ntpdb.GetMonitorPriorityRow) map[int64]*accountLimit {
	limits := make(map[int64]*accountLimit)

	for _, monitor := range monitors {
		// Skip monitors without accounts
		if !monitor.AccountID.Valid {
			continue
		}

		accountID := monitor.AccountID.Int64

		// Initialize account limit if not seen before
		if _, exists := limits[accountID]; !exists {
			// Parse account flags to get limit
			var flags accountFlags
			if monitor.AccountFlags != nil {
				if err := json.Unmarshal(*monitor.AccountFlags, &flags); err != nil {
					sl.log.Warn("failed to parse account flags", "accountID", accountID, "error", err)
					flags.MonitorsPerServerLimit = defaultAccountLimitPerServer
				}
			}

			limit := flags.MonitorsPerServerLimit
			if limit <= 0 {
				limit = defaultAccountLimitPerServer
			}

			limits[accountID] = &accountLimit{
				AccountID:    accountID,
				MaxPerServer: limit,
				ActiveCount:  0,
				TestingCount: 0,
			}
		}

		// Count active/testing monitors
		switch monitor.Status {
		case ntpdb.ServerScoresStatusActive:
			limits[accountID].ActiveCount++
		case ntpdb.ServerScoresStatusTesting:
			limits[accountID].TestingCount++
		}
	}

	return limits
}

// checkAccountConstraintsIterative performs iterative per-category account constraint checking
// This determines which specific monitors exceed the account limits by sorting them by priority
// and only flagging the worst-performing monitors that exceed the per-category limits.
func (sl *Selector) checkAccountConstraintsIterative(
	monitors []ntpdb.GetMonitorPriorityRow,
	server *serverInfo,
) map[int64]*constraintViolation {
	violations := make(map[int64]*constraintViolation)

	// Group monitors by account and category
	type monitorInfo struct {
		row      ntpdb.GetMonitorPriorityRow
		priority int32
	}

	accountGroups := make(map[int64]map[ntpdb.ServerScoresStatus][]monitorInfo)

	for _, monitor := range monitors {
		// Skip monitors without accounts
		if !monitor.AccountID.Valid {
			continue
		}

		accountID := monitor.AccountID.Int64
		status := monitor.Status

		// Only check active and testing monitors (candidates are exempt)
		if status != ntpdb.ServerScoresStatusActive && status != ntpdb.ServerScoresStatusTesting {
			continue
		}

		// Initialize account group if needed
		if accountGroups[accountID] == nil {
			accountGroups[accountID] = make(map[ntpdb.ServerScoresStatus][]monitorInfo)
		}

		// Add monitor to appropriate category
		accountGroups[accountID][status] = append(accountGroups[accountID][status], monitorInfo{
			row:      monitor,
			priority: monitor.MonitorPriority,
		})
	}

	// Check each account's limits per category
	for accountID, statusGroups := range accountGroups {
		// Get account limit from any monitor in this account
		accountLimit := defaultAccountLimitPerServer

		// Find a monitor from this account to get the flags
		for _, statusList := range statusGroups {
			if len(statusList) > 0 {
				monitor := statusList[0].row
				if monitor.AccountID.Valid && monitor.AccountID.Int64 == accountID && monitor.AccountFlags != nil {
					var flags accountFlags
					if err := json.Unmarshal(*monitor.AccountFlags, &flags); err == nil && flags.MonitorsPerServerLimit > 0 {
						accountLimit = flags.MonitorsPerServerLimit
					}
				}
				break
			}
		}

		// Check each category separately
		for status, monitorList := range statusGroups {
			var categoryLimit int
			switch status {
			case ntpdb.ServerScoresStatusActive:
				categoryLimit = accountLimit // Max X active monitors
			case ntpdb.ServerScoresStatusTesting:
				categoryLimit = accountLimit + 1 // Max X+1 testing monitors
			default:
				continue // Skip other statuses
			}

			// If we're over the limit, flag the worst performers
			if len(monitorList) > categoryLimit {
				// Sort by priority (worst priority = highest number = worst performance)
				// We want to flag the worst performers first
				for i := 0; i < len(monitorList)-1; i++ {
					for j := i + 1; j < len(monitorList); j++ {
						if monitorList[i].priority < monitorList[j].priority {
							monitorList[i], monitorList[j] = monitorList[j], monitorList[i]
						}
					}
				}

				// Flag the excess monitors (worst performers)
				excess := len(monitorList) - categoryLimit
				for i := 0; i < excess; i++ {
					monitorID := monitorList[i].row.ID

					violation := &constraintViolation{
						Type:    violationLimit,
						Details: fmt.Sprintf("account %d exceeds %s limit (%d/%d)", accountID, status, len(monitorList), categoryLimit),
					}

					// Preserve existing violation timestamp if it exists
					if monitorList[i].row.ConstraintViolationType.Valid &&
						monitorList[i].row.ConstraintViolationType.String == string(violationLimit) &&
						monitorList[i].row.ConstraintViolationSince.Valid {
						violation.Since = monitorList[i].row.ConstraintViolationSince.Time
					} else {
						violation.Since = time.Now()
					}

					violations[monitorID] = violation
				}
			}
		}
	}

	return violations
}

// checkNonAccountConstraints checks a row against the server: same subnet
// and same account. Account limits (checkAccountConstraintsIterative) and
// network diversity (checkNetworkDiversityIterative) depend on the other
// rows and are checked for all rows at once.
func (sl *Selector) checkNonAccountConstraints(
	monitor *monitorCandidate,
	server *serverInfo,
) *constraintViolation {
	// Check network constraint (same subnet)
	if err := sl.checkNetworkConstraint(monitor.IP, server.IP); err != nil {
		violation := &constraintViolation{
			Type:    violationNetworkSameSubnet,
			Details: err.Error(),
		}
		// If we have a stored violation of the same type, preserve the timestamp
		if monitor.ConstraintViolationType != nil &&
			*monitor.ConstraintViolationType == string(violationNetworkSameSubnet) &&
			monitor.ConstraintViolationSince != nil {
			violation.Since = *monitor.ConstraintViolationSince
		} else {
			violation.Since = time.Now()
		}

		return violation
	}

	// Check same account constraint (not account limits)
	if monitor.AccountID != nil && server.AccountID != nil {
		if *monitor.AccountID == *server.AccountID {
			violation := &constraintViolation{
				Type:    violationAccount,
				Details: "monitor from same account as server",
			}
			// If we have a stored violation of the same type, preserve the timestamp
			if monitor.ConstraintViolationType != nil &&
				*monitor.ConstraintViolationType == string(violationAccount) &&
				monitor.ConstraintViolationSince != nil {
				violation.Since = *monitor.ConstraintViolationSince
			} else {
				violation.Since = time.Now()
			}

			return violation
		}
	}

	return &constraintViolation{
		Type: violationNone,
	}
}

// canPromoteToActive checks if a monitor can be promoted to active status
func (sl *Selector) canPromoteToActive(
	monitor *monitorCandidate,
	server *serverInfo,
	accountLimits map[int64]*accountLimit,
	others []monitorCandidate,
) bool {
	// Must be globally active to be promoted to server-active
	if monitor.GlobalStatus != ntpdb.MonitorsStatusActive {
		return false
	}

	// Check if healthy (if we have metrics)
	if monitor.HasMetrics && !monitor.IsHealthy {
		return false
	}

	// Check constraints against active state specifically
	violation := sl.checkConstraints(monitor, server, accountLimits, ntpdb.ServerScoresStatusActive, others)
	return violation.Type == violationNone
}

// canPromoteToTesting checks if a monitor can be promoted to testing status
func (sl *Selector) canPromoteToTesting(
	monitor *monitorCandidate,
	server *serverInfo,
	accountLimits map[int64]*accountLimit,
	others []monitorCandidate,
) bool {
	// Must be globally active or testing
	if monitor.GlobalStatus != ntpdb.MonitorsStatusActive &&
		monitor.GlobalStatus != ntpdb.MonitorsStatusTesting {
		return false
	}

	// Check constraints against testing state specifically
	violation := sl.checkConstraints(monitor, server, accountLimits, ntpdb.ServerScoresStatusTesting, others)
	return violation.Type == violationNone
}

// updateAccountLimitsForPromotion updates account limits after a monitor promotion
func (sl *Selector) updateAccountLimitsForPromotion(
	accountLimits map[int64]*accountLimit,
	monitor *monitorCandidate,
	fromState, toState ntpdb.ServerScoresStatus,
) {
	if monitor.AccountID == nil {
		return
	}

	limit, exists := accountLimits[*monitor.AccountID]
	if !exists {
		return
	}

	// Remove from old state count
	switch fromState {
	case ntpdb.ServerScoresStatusActive:
		if limit.ActiveCount > 0 {
			limit.ActiveCount--
		}
	case ntpdb.ServerScoresStatusTesting:
		if limit.TestingCount > 0 {
			limit.TestingCount--
		}
	}

	// Add to new state count
	switch toState {
	case ntpdb.ServerScoresStatusActive:
		limit.ActiveCount++
	case ntpdb.ServerScoresStatusTesting:
		limit.TestingCount++
	}
}

// shouldCheckConstraintResolution determines if we should check constraint resolution
// for a paused monitor based on the pause reason and timing intervals
func (sl *Selector) shouldCheckConstraintResolution(monitor monitorCandidate, pauseReasonValue pauseReason) bool {
	if monitor.ServerStatus != ntpdb.ServerScoresStatusPaused {
		return false
	}

	if monitor.LastConstraintCheck == nil {
		return true // Never checked before, safe to evaluate
	}

	timeSinceLastCheck := time.Since(*monitor.LastConstraintCheck)

	switch pauseReasonValue {
	case pauseConstraintViolation:
		return timeSinceLastCheck > constraintRecheckInterval // 8 hours
	case pauseExcess:
		return timeSinceLastCheck > excessRecheckInterval // 120 hours
	}

	return false
}

// checkConstraintResolution verifies if previously violated constraints are now resolved
func (sl *Selector) checkConstraintResolution(
	monitor monitorCandidate,
	server *serverInfo,
	accountLimits map[int64]*accountLimit,
) bool {
	// Only check if monitor is currently paused due to unchangeable constraint
	if monitor.ServerStatus != ntpdb.ServerScoresStatusPaused {
		return false
	}

	if monitor.ConstraintViolationType == nil {
		return true // No recorded violation, can unpause
	}

	violationType := constraintViolationType(*monitor.ConstraintViolationType)
	if !isUnchangeableConstraint(violationType) {
		return true // Not an unchangeable constraint, can unpause
	}

	// Re-check specific constraint types
	switch violationType {
	case violationNetworkSameSubnet:
		return sl.checkNetworkConstraint(monitor.IP, server.IP) == nil
	case violationAccount:
		return !(monitor.AccountID != nil && server.AccountID != nil &&
			*monitor.AccountID == *server.AccountID)
	}

	return false
}

// checkNetworkDiversityIterative finds the active and testing rows that share
// a diversity network (/20 or /44) with a row ranked before them. Active rows
// rank before testing rows, so a testing row doesn't push out an active one;
// within a status the rows keep their order, best first as GetMonitorPriority
// returns them. The first row in a network keeps its place and only the
// others are flagged, so a pair loses one row, not both, as with
// checkAccountConstraintsIterative.
func (sl *Selector) checkNetworkDiversityIterative(monitors []monitorCandidate) map[int64]*constraintViolation {
	violations := make(map[int64]*constraintViolation)
	kept := make(map[netip.Prefix]*monitorCandidate)

	for _, status := range []ntpdb.ServerScoresStatus{ntpdb.ServerScoresStatusActive, ntpdb.ServerScoresStatusTesting} {
		for i := range monitors {
			monitor := &monitors[i]
			if monitor.ServerStatus != status || monitor.IP == "" {
				continue
			}
			addr, err := netip.ParseAddr(monitor.IP)
			if err != nil {
				continue // Skip invalid IPs
			}
			prefix, err := diversityPrefix(addr)
			if err != nil {
				continue
			}

			first, taken := kept[prefix]
			if !taken {
				kept[prefix] = monitor
				continue
			}

			violation := &constraintViolation{
				Type: violationNetworkDiversity,
				Details: fmt.Sprintf("monitor conflicts with %s monitor %d in same /%d network (%s)",
					first.ServerStatus, first.ID, prefix.Bits(), prefix.String()),
			}
			// Preserve the timestamp of a stored violation of the same type
			if monitor.ConstraintViolationType != nil &&
				*monitor.ConstraintViolationType == string(violationNetworkDiversity) &&
				monitor.ConstraintViolationSince != nil {
				violation.Since = *monitor.ConstraintViolationSince
			} else {
				violation.Since = time.Now()
			}
			violations[monitor.ID] = violation
		}
	}

	return violations
}
