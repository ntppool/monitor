package selector

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"go.ntppool.org/monitor/ntpdb"
)

func withIP(ip string) trialOpt {
	return func(em *evaluatedMonitor) { em.monitor.IP = ip }
}

func withAccount(id int64) trialOpt {
	return func(em *evaluatedMonitor) { em.monitor.AccountID = &id }
}

// ownAccount gives the row an account of its own, with the row's id.
func ownAccount() trialOpt {
	return func(em *evaluatedMonitor) {
		id := em.monitor.ID
		em.monitor.AccountID = &id
	}
}

// netIP returns an IPv4 address in a /20 that only monitor id has: 10.0.0.0
// plus id /20s.
func netIP(id int64) string {
	a := uint32(10)<<24 | uint32(id)<<12
	return netip.AddrFrom4([4]byte{byte(a >> 24), byte(a >> 16), byte(a >> 8), byte(a)}).String()
}

// backfillRows builds n rows in status, ids from first. Each has an IP in a
// /20 of its own (netIP) and no account; the options can override that.
func backfillRows(first, n int64, status ntpdb.ServerScoresStatus, opts ...trialOpt) []evaluatedMonitor {
	rows := make([]evaluatedMonitor, 0, n)
	for id := first; id < first+n; id++ {
		rows = append(rows, trialRow(id, status, append([]trialOpt{withIP(netIP(id))}, opts...)...))
	}
	return rows
}

// keepOrder is a pick that leaves the list order alone in the shuffle.
func keepOrder(n int) int { return n - 1 }

func TestPickBatch(t *testing.T) {
	const (
		res    = ntpdb.ServerScoresStatusReserve
		active = ntpdb.ServerScoresStatusActive
		cand   = ntpdb.ServerScoresStatusCandidate
	)
	rnd, country, continent, other := pickRandom, pickCountry, pickContinent, pickOther

	tests := []struct {
		name     string
		n        int
		eligible []evaluatedMonitor
		// existing are the server's rows that count against the caps
		existing  []evaluatedMonitor
		limits    map[int64]*accountLimit
		nearness  map[int64]int32
		wantIDs   []int64
		wantKinds []pickKind
		// skipped counts of rows refused by the network and account caps
		wantSkippedNetwork, wantSkippedAccount int
	}{
		{
			name:      "random first, then the rest",
			n:         6,
			eligible:  backfillRows(1, 10, res),
			wantIDs:   []int64{1, 2, 3, 4, 5, 6},
			wantKinds: []pickKind{rnd, rnd, other, other, other, other},
		},
		{
			name:      "nearby order: country before continent",
			n:         3,
			eligible:  backfillRows(1, 5, res),
			nearness:  map[int64]int32{1: 0, 2: 1, 3: 2, 4: 2, 5: 1},
			wantIDs:   []int64{1, 3, 4},
			wantKinds: []pickKind{rnd, country, country},
		},
		{
			name:      "nearby order continues with the continent rows",
			n:         5,
			eligible:  backfillRows(1, 5, res),
			nearness:  map[int64]int32{1: 0, 2: 1, 3: 2, 4: 2, 5: 1},
			wantIDs:   []int64{1, 2, 3, 4, 5},
			wantKinds: []pickKind{rnd, rnd, country, country, continent},
		},
		{
			name:      "nearby order ends with the rows of no nearness",
			n:         5,
			eligible:  backfillRows(1, 6, res),
			nearness:  map[int64]int32{1: 0, 2: 0, 3: 1, 4: 2, 5: 0, 6: 0},
			wantIDs:   []int64{1, 2, 4, 3, 5},
			wantKinds: []pickKind{rnd, rnd, country, continent, other},
		},
		{
			name:      "all nearness 0",
			n:         4,
			eligible:  backfillRows(1, 6, res),
			nearness:  map[int64]int32{},
			wantIDs:   []int64{1, 2, 3, 4},
			wantKinds: []pickKind{rnd, rnd, other, other},
		},
		{
			name:               "network cap: IPv4 /20",
			n:                  3,
			eligible:           slices.Concat(backfillRows(1, 1, res, withIP("192.0.2.1")), backfillRows(2, 1, res, withIP("192.0.2.200"))),
			wantIDs:            []int64{1},
			wantKinds:          []pickKind{rnd},
			wantSkippedNetwork: 1,
		},
		{
			name:               "network cap: IPv6 /44",
			n:                  3,
			eligible:           slices.Concat(backfillRows(1, 1, res, withIP("2001:db8::1")), backfillRows(2, 1, res, withIP("2001:db8:f::1"))),
			wantIDs:            []int64{1},
			wantKinds:          []pickKind{rnd},
			wantSkippedNetwork: 1,
		},
		{
			name:               "network cap: a different /44 is fine",
			n:                  3,
			eligible:           slices.Concat(backfillRows(1, 1, res, withIP("2001:db8::1")), backfillRows(2, 1, res, withIP("2001:db9::1"))),
			wantIDs:            []int64{1, 2},
			wantKinds:          []pickKind{rnd, other},
			wantSkippedNetwork: 0,
		},
		{
			name:               "network cap counts existing candidates",
			n:                  3,
			eligible:           slices.Concat(backfillRows(1, 1, res, withIP("198.51.100.200")), backfillRows(2, 1, res, withIP("203.0.113.1"))),
			existing:           backfillRows(100, 1, cand, withIP("198.51.100.5")),
			wantIDs:            []int64{2},
			wantKinds:          []pickKind{rnd},
			wantSkippedNetwork: 1,
		},
		{
			name:               "account cap",
			n:                  5,
			eligible:           backfillRows(1, 5, res, withAccount(7)),
			existing:           backfillRows(100, 1, active, withAccount(7)),
			limits:             map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 2}},
			wantIDs:            []int64{1, 2},
			wantKinds:          []pickKind{rnd, rnd},
			wantSkippedAccount: 3,
		},
		{
			name:               "account without a limit entry uses the default",
			n:                  5,
			eligible:           backfillRows(1, 5, res, withAccount(7)),
			wantIDs:            []int64{1, 2, 3},
			wantKinds:          []pickKind{rnd, rnd, other},
			wantSkippedAccount: 2,
		},
		{
			name:      "monitor without an account is never refused by the account cap",
			n:         5,
			eligible:  backfillRows(1, 5, res),
			existing:  backfillRows(100, 6, active),
			wantIDs:   []int64{1, 2, 3, 4, 5},
			wantKinds: []pickKind{rnd, rnd, other, other, other},
		},
		{
			name: "supply short: take what there is",
			n:    10,
			// 5-7 are in the /20 of 1
			eligible:           slices.Concat(backfillRows(1, 4, res), backfillRows(5, 3, res, withIP(netIP(1)))),
			wantIDs:            []int64{1, 2, 3, 4},
			wantKinds:          []pickKind{rnd, rnd, rnd, rnd},
			wantSkippedNetwork: 3,
		},
		{
			name: "no eligible rows",
			n:    10,
		},
		{
			name:     "a batch of 0 picks nothing",
			n:        0,
			eligible: backfillRows(1, 3, res),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := newSpreadCaps(tt.existing, tt.limits)
			res := pickBatch(tt.n, tt.eligible, caps, tt.nearness, keepOrder)

			var gotIDs []int64
			var gotKinds []pickKind
			for _, p := range res.picks {
				gotIDs = append(gotIDs, p.em.monitor.ID)
				gotKinds = append(gotKinds, p.kind)
			}
			if !slices.Equal(gotIDs, tt.wantIDs) {
				t.Errorf("picked %v, want %v", gotIDs, tt.wantIDs)
			}
			if !slices.Equal(gotKinds, tt.wantKinds) {
				t.Errorf("kinds %v, want %v", gotKinds, tt.wantKinds)
			}
			if res.skippedNetwork != tt.wantSkippedNetwork {
				t.Errorf("skippedNetwork = %d, want %d", res.skippedNetwork, tt.wantSkippedNetwork)
			}
			if res.skippedAccount != tt.wantSkippedAccount {
				t.Errorf("skippedAccount = %d, want %d", res.skippedAccount, tt.wantSkippedAccount)
			}
		})
	}
}

// A third of the batch, rounded up, is random.
func TestPickBatchRandomShare(t *testing.T) {
	tests := []struct {
		n          int
		wantRandom int
	}{
		{1, 1},
		{2, 1},
		{3, 1},
		{5, 2},
		{6, 2},
		{33, 11},
		{36, 12},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.n), func(t *testing.T) {
			res := pickBatch(tt.n, backfillRows(1, 50, ntpdb.ServerScoresStatusReserve), newSpreadCaps(nil, nil), nil, keepOrder)

			random := 0
			seen := map[int64]bool{}
			for _, p := range res.picks {
				if p.kind == pickRandom {
					random++
				}
				if seen[p.em.monitor.ID] {
					t.Errorf("row %d picked twice", p.em.monitor.ID)
				}
				seen[p.em.monitor.ID] = true
			}
			if len(res.picks) != tt.n {
				t.Errorf("%d picks, want %d", len(res.picks), tt.n)
			}
			if random != tt.wantRandom {
				t.Errorf("%d random picks, want %d", random, tt.wantRandom)
			}
		})
	}
}

// The shuffle asks pick for the range of the rows still to place, and the
// batch takes rows in the shuffled order.
func TestPickBatchShuffles(t *testing.T) {
	var asked []int
	pick := func(n int) int {
		asked = append(asked, n)
		return 0 // each step swaps the last row with the first
	}
	eligible := backfillRows(1, 4, ntpdb.ServerScoresStatusReserve)

	res := pickBatch(2, eligible, newSpreadCaps(nil, nil), nil, pick)

	if !slices.Equal(asked, []int{4, 3, 2}) {
		t.Errorf("pick asked with %v, want [4 3 2]", asked)
	}
	var got []int64
	for _, p := range res.picks {
		got = append(got, p.em.monitor.ID)
	}
	// [1 2 3 4] -> swap(3,0) [4 2 3 1] -> swap(2,0) [3 2 4 1] -> swap(1,0) [2 3 4 1]
	if !slices.Equal(got, []int64{2, 3}) {
		t.Errorf("picked %v, want [2 3]", got)
	}
	if eligible[0].monitor.ID != 1 {
		t.Error("the caller's slice was reordered")
	}
}

func TestSpreadCaps(t *testing.T) {
	const (
		active = ntpdb.ServerScoresStatusActive
		res    = ntpdb.ServerScoresStatusReserve
	)
	tests := []struct {
		name     string
		existing []evaluatedMonitor
		limits   map[int64]*accountLimit
		// added rows are added after the caps are built
		added []evaluatedMonitor
		probe evaluatedMonitor

		wantNetwork, wantAccount bool
	}{
		{
			name:  "nothing counted",
			probe: trialRow(1, res, withIP("192.0.2.1"), withAccount(7)),
		},
		{
			name:        "same /20 as an existing row",
			existing:    []evaluatedMonitor{trialRow(100, active, withIP("192.0.2.1"))},
			probe:       trialRow(1, res, withIP("192.0.15.255")),
			wantNetwork: true,
		},
		{
			name:     "next /20",
			existing: []evaluatedMonitor{trialRow(100, active, withIP("192.0.2.1"))},
			probe:    trialRow(1, res, withIP("192.0.16.1")),
		},
		{
			name:        "same /44",
			existing:    []evaluatedMonitor{trialRow(100, active, withIP("2001:db8::1"))},
			probe:       trialRow(1, res, withIP("2001:db8:f::1")),
			wantNetwork: true,
		},
		{
			name:     "an IPv6 row doesn't count against an IPv4 /20",
			existing: []evaluatedMonitor{trialRow(100, active, withIP("2001:db8::1"))},
			probe:    trialRow(1, res, withIP("192.0.2.1")),
		},
		{
			name: "account at the limit + 1",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("10.1.0.1"), withAccount(7)),
				trialRow(101, active, withIP("10.2.0.1"), withAccount(7)),
				trialRow(102, active, withIP("10.3.0.1"), withAccount(7)),
			},
			limits:      map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 2}},
			probe:       trialRow(1, res, withIP("10.9.0.1"), withAccount(7)),
			wantAccount: true,
		},
		{
			name: "account below the limit + 1",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("10.1.0.1"), withAccount(7)),
				trialRow(101, active, withIP("10.2.0.1"), withAccount(7)),
			},
			limits: map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 2}},
			probe:  trialRow(1, res, withIP("10.9.0.1"), withAccount(7)),
		},
		{
			name: "a higher limit allows more",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("10.1.0.1"), withAccount(7)),
				trialRow(101, active, withIP("10.2.0.1"), withAccount(7)),
				trialRow(102, active, withIP("10.3.0.1"), withAccount(7)),
			},
			limits: map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 5}},
			probe:  trialRow(1, res, withIP("10.9.0.1"), withAccount(7)),
		},
		{
			name: "an account missing from the limits uses the default",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("10.1.0.1"), withAccount(7)),
				trialRow(101, active, withIP("10.2.0.1"), withAccount(7)),
				trialRow(102, active, withIP("10.3.0.1"), withAccount(7)),
			},
			probe:       trialRow(1, res, withIP("10.9.0.1"), withAccount(7)),
			wantAccount: true,
		},
		{
			name: "another account is not counted",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("10.1.0.1"), withAccount(8)),
				trialRow(101, active, withIP("10.2.0.1"), withAccount(8)),
				trialRow(102, active, withIP("10.3.0.1"), withAccount(8)),
			},
			probe: trialRow(1, res, withIP("10.9.0.1"), withAccount(7)),
		},
		{
			name: "no account is never refused by the account cap",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("10.1.0.1")),
				trialRow(101, active, withIP("10.2.0.1")),
				trialRow(102, active, withIP("10.3.0.1")),
			},
			probe: trialRow(1, res, withIP("10.9.0.1")),
		},
		{
			name:        "both caps refuse",
			existing:    []evaluatedMonitor{trialRow(100, active, withIP("10.9.0.1"), withAccount(7))},
			limits:      map[int64]*accountLimit{7: {AccountID: 7, MaxPerServer: 0}},
			probe:       trialRow(1, res, withIP("10.9.0.2"), withAccount(7)),
			wantNetwork: true,
			wantAccount: true,
		},
		{
			name:        "added rows count",
			added:       []evaluatedMonitor{trialRow(50, res, withIP("192.0.2.1"))},
			probe:       trialRow(1, res, withIP("192.0.2.2")),
			wantNetwork: true,
		},
		{
			name: "an empty IP has no network",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("")),
			},
			probe: trialRow(1, res, withIP("")),
		},
		{
			name: "an IP that doesn't parse has no network",
			existing: []evaluatedMonitor{
				trialRow(100, active, withIP("not-an-ip")),
			},
			probe: trialRow(1, res, withIP("not-an-ip")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := newSpreadCaps(tt.existing, tt.limits)
			for _, em := range tt.added {
				caps.add(em)
			}
			network, account := caps.check(tt.probe)
			if network != tt.wantNetwork || account != tt.wantAccount {
				t.Errorf("check = (network %v, account %v), want (%v, %v)",
					network, account, tt.wantNetwork, tt.wantAccount)
			}
		})
	}
}
