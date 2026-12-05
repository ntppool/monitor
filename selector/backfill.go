package selector

import (
	"net/netip"
	"slices"
)

// backfillMinShort is how many candidates a server must be short of its
// target before the trial rule picks a batch of reserve rows.
const backfillMinShort = 5

// Reasons for the status changes of a backfill batch.
const (
	reasonBackfillRandom = "backfill: random"
	reasonBackfillNearby = "backfill: nearby"
)

// pickKind says how a row of a batch was picked.
type pickKind int

const (
	// pickRandom is the random share, from anywhere.
	pickRandom pickKind = iota
	// pickCountry is a monitor in a country the server is in.
	pickCountry
	// pickContinent is a monitor on a continent the server is on.
	pickContinent
	// pickOther is any other row, once the nearer groups ran out.
	pickOther
)

// reason is the status change reason for a pick of the kind.
func (k pickKind) reason() string {
	if k == pickRandom {
		return reasonBackfillRandom
	}
	return reasonBackfillNearby
}

// backfillPick is a reserve row picked for a batch.
type backfillPick struct {
	em   evaluatedMonitor
	kind pickKind
}

// backfillResult is what pickBatch picked, and how many rows the caps
// refused (each row once).
type backfillResult struct {
	picks                          []backfillPick
	skippedNetwork, skippedAccount int
}

// spreadCaps counts a server's rows per diversity network and per account,
// to keep a batch from placing monitors where trial rule 1 would move them
// back.
type spreadCaps struct {
	networks map[netip.Prefix]bool
	accounts map[int64]int
	limits   map[int64]*accountLimit
}

// newSpreadCaps counts rows, which are the server's rows that are active,
// testing or candidate after this review. An account missing from limits
// has defaultAccountLimitPerServer.
func newSpreadCaps(rows []evaluatedMonitor, limits map[int64]*accountLimit) *spreadCaps {
	c := &spreadCaps{
		networks: make(map[netip.Prefix]bool),
		accounts: make(map[int64]int),
		limits:   limits,
	}
	for _, em := range rows {
		c.add(em)
	}
	return c
}

// networkKey is the diversity network of the row's IP (diversityPrefix). A
// row without a usable IP has none, as in checkNetworkDiversityConstraint.
func networkKey(em evaluatedMonitor) (netip.Prefix, bool) {
	addr, err := netip.ParseAddr(em.monitor.IP)
	if err != nil {
		return netip.Prefix{}, false
	}
	prefix, err := diversityPrefix(addr)
	if err != nil {
		return netip.Prefix{}, false
	}
	return prefix, true
}

// accountCap is the most rows of an account on a server: its per-server
// limit + 1, the most a promotion to testing ever allows.
func (c *spreadCaps) accountCap(accountID int64) int {
	limit := defaultAccountLimitPerServer
	if l, ok := c.limits[accountID]; ok {
		limit = l.MaxPerServer
	}
	return limit + 1
}

// check reports which caps refuse the row; a row neither refuses can be
// picked.
func (c *spreadCaps) check(em evaluatedMonitor) (network, account bool) {
	if key, has := networkKey(em); has && c.networks[key] {
		network = true
	}
	if id := em.monitor.AccountID; id != nil && c.accounts[*id] >= c.accountCap(*id) {
		account = true
	}
	return network, account
}

// add counts the row.
func (c *spreadCaps) add(em evaluatedMonitor) {
	if key, has := networkKey(em); has {
		c.networks[key] = true
	}
	if id := em.monitor.AccountID; id != nil {
		c.accounts[*id]++
	}
}

// pickBatch picks up to n of the eligible rows, each passing caps, which it
// updates with the picks. ceil(n/3) are random, from all of them; the rest
// are by nearness (2 country, 1 continent, 0 any, a row missing from
// nearness is 0), random within each group. The random share goes first,
// so a short supply cuts the nearby part. pick returns a random number in
// [0, n); the caller's slice is left as it is.
func pickBatch(n int, eligible []evaluatedMonitor, caps *spreadCaps, nearness map[int64]int32, pick func(int) int) backfillResult {
	var res backfillResult
	if n <= 0 {
		return res
	}

	rows := slices.Clone(eligible)
	for i := len(rows) - 1; i >= 1; i-- {
		j := pick(i + 1)
		rows[i], rows[j] = rows[j], rows[i]
	}

	// take picks the row if the caps let it, and counts it as skipped if
	// not. The caps only grow, so a row refused once stays refused.
	take := func(em evaluatedMonitor, kind pickKind) {
		network, account := caps.check(em)
		switch {
		case network:
			res.skippedNetwork++
		case account:
			res.skippedAccount++
		default:
			caps.add(em)
			res.picks = append(res.picks, backfillPick{em: em, kind: kind})
		}
	}

	// The random share walks the shuffled rows; the nearness passes go over
	// the rows after it.
	random := (n + 2) / 3
	i := 0
	for ; i < len(rows) && len(res.picks) < random; i++ {
		take(rows[i], pickRandom)
	}
	rest := rows[i:]

	groups := []struct {
		nearness int32
		kind     pickKind
	}{
		{2, pickCountry},
		{1, pickContinent},
		{0, pickOther},
	}
	for _, g := range groups {
		for _, em := range rest {
			if len(res.picks) >= n {
				return res
			}
			if nearness[em.monitor.ID] != g.nearness {
				continue
			}
			take(em, g.kind)
		}
	}
	return res
}
