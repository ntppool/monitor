// Package selector implements the monitor selection algorithm for the NTP Pool.
//
// The selector is responsible for determining which monitors should actively
// monitor each NTP server in the pool. It enforces constraints to ensure
// monitoring diversity across networks and accounts while maintaining service
// quality.
//
// # Selection Algorithm
//
// The selector uses a state machine to manage monitor assignments:
//   - New: Initial state for unassigned monitors
//   - Testing: Evaluation period for new assignments
//   - Active: Actively monitoring the server
//   - Inactive: No longer monitoring the server
//
// # Constraints
//
// Two primary constraints ensure monitoring diversity:
//   - Network: Maximum 4 monitors per /24 IPv4 (or /48 IPv6) subnet
//   - Account: Maximum 2 monitors per account
//
// # Constraint Violations
//
// A row that breaks a hard constraint (same subnet as the server, same
// account as the server) is removed without waiting for a replacement. A
// healthy active or testing row with samples that only breaks a soft
// constraint (account limit, network diversity) stays until a swap in Rule
// 3 or Rule 5 replaces it, or excess trimming (Rules 1.5 and 2.5) takes it.
// An unhealthy row is removed gradually either way.
//
// # Usage
//
// Create a selector and run the selection process:
//
//	sel, err := selector.NewSelector(ctx, db, logger)
//	if err != nil {
//	    return err
//	}
//	err = sel.Run()
package selector
