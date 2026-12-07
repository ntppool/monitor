# Selector Package

The selector package implements the monitor selection algorithm for the NTP Pool monitoring system. It manages which monitors are assigned to which servers based on constraints, performance metrics, and availability.

## Prometheus Metrics

See the [selector metrics reference](../METRICS.md#selector).

## Promotion Sample-Count Thresholds

Rule 3 (testing → active) and Rule 5 (candidate → testing) each require a
minimum number of `log_scores` rows per (monitor, server) within a trailing
window before a promotion is allowed. The window is the `sample_window`
setting (default 24h) for testing and active rows and the `candidate_window`
setting (default 72h) for candidates. The selector passes both to the
`GetMonitorPriority` SQL query, with `max(sample_window, candidate_window)`
as the bound on the `log_scores` join; the thresholds live in
`monitorsettings`.

The thresholds are derived from the system-wide `monitors` setting so they
scale with the configured polling cadence:

```
required = min(historicalFloor, ceil(0.80 × maxSamplesInWindow))
maxSamplesInWindow = window / pollInterval
```

with an absolute floor of 8. `historicalFloor` is 32 for testing → active
and 9 for candidate → testing.

`pollInterval` differs by transition:

- **testing → active**: `interval_testing` from `system_settings("monitors")`.
- **candidate → testing**: `interval_candidate` from
  `system_settings("monitors")` (default 2h, 4h once the api sets it), the
  cadence at which `GetServers` hands out candidates. The window is
  `candidate_window`: at 4h over 72h that is 18 possible samples,
  `ceil(0.80 × 18)` is 15, so the threshold stays at the floor of 9.

  A candidate row created within `new_candidate_window` (default 24h) is
  handed out every `interval_testing` instead. That covers a new or
  restored server's candidates and a new monitor's first candidates, not
  trials of reserve rows. Such a candidate reaches 9 samples in about 4h
  instead of about 32h, while a new server is still in bootstrap mode
  (promotions not limited), so Rule 5 can replace the testing monitors
  bootstrap picked from one sample before they have the samples to become
  active.

Resulting thresholds at various `interval_testing` values, with the
default 24h `sample_window`:

| `interval_testing` | max samples / 24h | testing → active threshold |
|---|---|---|
| 15m | 96 | 32 (capped at historical floor) |
| 30m (default) | 48 | 32 (capped) |
| 45m | 32 | 26 |
| 50m | 28 | 23 |
| 60m | 24 | 20 |
| 4h | 6 | 8 (clamped to absolute floor) |

If `interval_testing` is configured such that the historical 32-sample
floor is unreachable, the monitor-api logs a warning at startup and on
each settings change. Settings are refreshed from `system_settings` every
hour (jittered) by `monitorsettings.Watcher`, with concurrent forced
refreshes coalesced via `singleflight`.

When a testing or candidate monitor is skipped for insufficient samples,
the selector emits a `Debug`-level log line with the monitor id, the
observed count, and the required threshold.

## Constraint Violations

Each review checks the constraints of every row
(`evaluateMonitors`). A violation is hard or soft
(`constraintViolationType.soft`); a new constraint picks one when it is
added.

- **Hard**: same subnet as the server (`network_same_subnet`), same account
  as the server (`account`). Rule 2 removes the row gradually and ignores
  the safe threshold; the review also pauses it. A row with a hard
  violation takes no slot of its account's limit, in the account check
  and in the counts promotions check against.
- **Soft**: account limit (`limit`), network diversity
  (`network_diversity`, one active or testing row per /20 or /44, active
  rows first, then best ranked). A healthy active or testing row with
  samples and only a soft violation gets the state `candidateReplace`.
  Rule 2 leaves it alone.

A `candidateReplace` row leaves in one of two ways:

1. A swap. Rule 3 (testing → active) and Rule 5 (candidate → testing) try
   `candidateReplace` targets before the other rows, worst first. The
   replacer must be healthy, have the samples for the step and pass the
   constraints; it doesn't have to outperform the target. The swap is a
   health promotion in the promotion budget, and the demotion has the
   reason `replaced: limit` or `replaced: network_diversity`. A row with no
   replacer stays; there is no age limit.
2. Excess trimming. Rule 1.5 (active over target) and Rule 2.5 (testing
   over the dynamic target) demote `candidateReplace` rows first.

A promotion's diversity check leaves out a `candidateReplace` row while
another active or testing row keeps its network's place, as the review's
own check leaves out rows with a violation, so the row that keeps the
place can still be promoted. Once no such row is left in the network (it
was demoted earlier in the review), the soft row counts again and nothing
is promoted beside it. A swap's replacer is checked with its target
already moved out.

An unhealthy row, a row without samples and a row of a globally pending
monitor are removed by Rule 2 whatever their violation. A soft violation
doesn't make that removal ignore the safe threshold (target - 2 for
active, 3 for testing); a hard one or missing samples does. The
threshold is checked against the rows left after Rule 1's blocks, and
neither Rule 2 nor Rule 1.5 counts those blocks against its removal
limit.

Rule 5 fills a free testing slot only with a candidate that isn't
unhealthy, since Rule 2 would remove it again. Rule 6, for a server that
starts the review without testing monitors, promotes the healthy
candidates first and then unhealthy ones.

The review's diversity check leaves out the rows that are leaving anyway
(`leavesAnyway`): rows of a monitor that isn't globally active or
testing, rows with another violation, rows without samples and unhealthy
rows. Such a row keeps no network place, so a healthy row beside it has
no violation, also while Rule 2 holds the unhealthy row at the safe
threshold. A promotion's check still counts it, so nothing is promoted
into its network while it is active or testing.

## Reserve Tier and Candidate Trials

A server keeps `candidate_pool` candidates (default 30) plus the ones on
trial. Every other monitor has the status `reserve`: `GetServers` hands
out no work for it, and no rule counts it except Rule 7 and the trial
rule. A candidate is on trial for `candidate_window` (default 72h) from its
`status_since`.

Rule 7 unpauses a row whose constraint has resolved to `reserve`. The trial
rule runs last in a review, after Rule 6, so a candidate promoted earlier is
neither moved nor counted in the pool. It uses only `status_since`, the
status log and the sample counts, never health:

1. A candidate that is blocked (global status not active or testing, or a
   violation the selector can resolve) goes to `reserve`, reason
   `reserve: blocked`. Violations are the ones a promotion to testing would
   hit (network diversity, account limit), checked as `canPromoteToTesting`
   does, for candidate and reserve rows alike. A candidate with an unchangeable violation (same
   account, same subnet) is left to the pause logic.
2. A candidate past its trial with fewer samples than the
   `candidate → testing` threshold goes to `reserve`, reason `trial_end`,
   last ranked first: when the cap stops it, the better ranked rows wait
   for a later review and get the probes the moved rows leave over.
3. Candidates past their trial beyond `candidate_pool` go to `reserve`, last
   ranked first, reason `trial_end`.
4. A server that is `backfillMinShort` (5) or more candidates short of its
   target gets a batch of reserve rows as candidates. The target is the pool
   plus the trials running at once (`candidate_pool` +
   `candidate_window / trial_every`, 36 by default); the candidates counted
   are those left after rules 1-3, without the rows left to the pause logic.
   The batch is up to `short` rows, from the same eligible rows as the
   single pick below (`eligibleForTrial`), and it isn't held back by
   `trial_every`. A third of it, rounded up, is random from anywhere
   (reason `backfill: random`); the rest is nearby (reason
   `backfill: nearby`): monitors in a country zone the server is in, then
   on a continent the server has a country zone on, then any row, random
   within each group. A monitor's country is the first two letters of its
   `location` (`gb` as `uk`) and `GetReserveNearness` loads it per review.
   Every pick must keep to two caps, counted against the server's active,
   testing and candidate rows after this review and the picks so far: one
   row per /20 (IPv4) or /44 (IPv6), and per account at most its
   `monitors_per_server_limit` + 1 rows (2 + 1 by default; monitors
   without an account are uncapped). With fewer eligible rows than the
   batch wants it takes what there is. The batch is a change group of its
   own: it isn't counted in the cap of rules 1-3 or in the promotion
   budget. It logs one `trial rule: backfill` line with the counts by kind
   and the rows the caps refused.

   Otherwise, when no trial started within `trial_every` (default 12h), one
   random `reserve` row without a violation, of a globally active or testing
   monitor that `monitor-api` heard from in the last 7 days
   (`monitors.last_seen`; never counts as silent), becomes a candidate,
   reason `trial_start`. This single pick also runs when the server is
   short enough for a batch but the caps refuse every eligible row; it
   isn't held to the caps, so a server whose `reserve` rows all share a
   network or account with its rows still gets a trial every
   `trial_every`.

   Neither a batch nor the single pick takes the row of a monitor whose
   candidate row on the server moved to `reserve` within `trial_every`
   (`GetTrialEndedSince`), so a monitor whose trial just ended, or that
   rule 1 just moved, isn't picked again at once.

   A trial start, for the `trial_every` wait, is a status log row `insert`
   as candidate or `update` from `reserve` to candidate, so a batch counts
   as one; a testing row demoted to candidate isn't one, and neither is
   the row a scorer inserts for itself.

Rules 1-3 move at most 20 candidates per review (`maxReserveMovesPerReview`).
The selector doesn't see rows where the monitor's IP version differs from
the server's (`GetServers` never hands them out), so they are neither
counted nor moved.
A server with many candidates past their trial is brought down to the pool
over several reviews. Rows with a status this version doesn't know are
skipped.

## Review Cadence

A server is reviewed 2h after a review without changes (`review_every`),
4h after one that changed a status (`review_after_change`) and 1h while it
is in bootstrap mode (`review_bootstrap`). A bootstrap server that looks
bad (more than half of its active monitors with samples are unhealthy) uses
the normal times, since more reviews won't help. The values are in
`system_settings("monitors")`; a value below 1m falls back to the default.
Deleted servers aren't reviewed.

Each server is reviewed in its own transaction. A review that fails is
rolled back, logged at ERROR and the server is reviewed again 1m later
(`reviewRetryDelay`); `last_review` is left alone, and the other servers
are still reviewed. `selector_reviews_failed_total` counts the failures by
reason: `deadlock`, `serialization` or `other`. Once every due server was
tried, a run with failed reviews returns them as an error: `selector
server` carries on (each failure is already logged), and `selector once`
exits with the error. A stopped selector (cancelled context) or a
failure to schedule the retry ends the run at once with the error.
