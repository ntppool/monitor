# NTP Pool Monitor Changes

## v4.4.0

### Upgrade notes
- **Deploy order**: deploy `monitor-api` from this release and the api release that lists deleted addresses in `/monitor/api/config` before agents from this release. Older agents keep working with both: the error code for a deleted address is still `not_found`, and the config JSON has the same shape.

### Server
- When an agent calls `GetConfig`, `GetServers` or `SubmitResults` for an address that was deleted, `monitor-api` returns `not_found` with the message `monitor address deleted` and a `MonitorDeleted` error detail (TLS name, address, deletion time, and whether the monitor has an address left). A request for an address that never existed still gets `no such monitor`. `monitor-api` logs the deleted case at INFO, and no longer logs `not_found` from `SubmitResults` as an error.
- Fix: when the API server failed to start (a port in use, a Vault error, an invalid poll setting), `monitor-api` kept running without serving the API, so it was never restarted. It now exits with the error.
- Fix: `monitor-api db settings` counted a monitor's old address and deleted monitors as active or testing monitors.
- Fix: `monitor-api db settings` counted every candidate at `interval_candidate` in the candidate probes per monitor and hour. A candidate created within `new_candidate_window` is probed every `interval_testing`, so after new servers or monitors the real rate was much higher.
- Fix: `monitor-api db settings` warned that `new_monitor_servers` is more than the 0 servers of an IP version that has monitors but no live servers.
- The "monitor settings loaded" log line of `monitor-api` and the selector lists every setting, durations formatted as in `db settings` (`9m`, not `9m0s`). After a change, "monitor settings changed" lists only the settings that changed, with their old and new values. Before, it listed a fixed set of keys and missed changes to `trial_every`, `candidate_pool`, `promotion_window`, `health_promotions`, the `review_*` keys, `new_candidate_window` and `new_monitor_servers`.
- Fix: `queue_live_servers` kept its last count for an IP version with no live servers left. Now that IP version has no series.
- `queue_handout_interval_seconds` has bucket edges at 14460 and 15000 seconds, just above the 4h `interval_candidate`. Before, on-time candidate handouts fell in the 4h to 6h bucket, and `histogram_quantile` put them about an hour late.
- `monitor-api` takes the age of an agent's MQTT status only from a retained status replayed on subscribe. A live status counts as current. With a broker that caps message expiry below the 24 hours agents set, agents no longer look offline all the time, only after a `monitor-api` restart or reconnect until each agent republishes its status (every 5 minutes).

### Selector
- Fix: a candidate of a monitor in the server's own account was moved to reserve and then paused in the same review, which logged a trial end. It is now only paused.
- Fix: an unhealthy active or testing monitor kept its /20 (/44) place, so a healthy monitor in the same network got a `network_diversity` violation and could be swapped out while the unhealthy one stayed.
- Fix: a monitor without recent samples counted as the best monitor of its account, so a healthy monitor of the same account got a `limit` violation and could be swapped out. The account limit now ranks an account's monitors as for promotions, so the monitor without samples or an unhealthy one gets the violation.
- Fix: a server 5 or more candidates short got no trials at all when the batch's network and account spread refused every `reserve` row. It now gets the single `trial_start` every `trial_every`, as a server fewer than 5 short does.
- Fix: a server that was never reviewed was reviewed last among the servers that are due, so with more than 10 overdue servers a new server could wait until the backlog cleared. It now comes first.
- Fix: `selector_monitor_servers` counted rows on deleted servers.
- Fix: a database error other than a deadlock in one server's review (a lock or statement timeout, a dropped connection) made the selector exit, and after a restart the same server failed first again. The review is now rolled back and retried a minute later like a deadlock, and counted in `selector_reviews_failed_total{reason="other"}`. `selector once` still reviews the other servers, then exits with an error.
- Fix: a server with more active monitors than its target kept one too many after a review that also demoted an unhealthy or silent active monitor.
- Fix: testing → active swaps could use more than the review's promotion limit, which left no promotions for candidates in that review.
- Fix: a server that started a review without testing monitors could end it with more testing monitors than its target, until the next review demoted the extra ones.
- Fix: an active or testing monitor in the server's own account or subnet that was also over its account's limit got a `limit` violation and stayed until a swap replaced it. It now gets the `account` or `network_same_subnet` violation and is paused.
- Fix: an active or testing monitor in the server's own account or subnet still took one of its account's slots while it was paused, so another monitor of the account got a `limit` violation and the account ended the review one monitor below its limit.
- Fix: on a server with more active monitors than its target, removing globally paused or deleted monitors used up the review's active demotion limit when they were removed, so the excess active monitors stayed until the next review.
- Fix: the safe threshold that keeps unhealthy active and testing monitors on a server (target - 2 active, 3 testing) was checked against the counts before globally paused or deleted monitors were removed from the server, so a review could leave a server below it, for example with 3 active monitors instead of 5.
- Fix: a free testing slot could be filled with an unhealthy candidate, which the next review demoted again, using the server's daily promotions. Candidates that are unhealthy now only fill testing slots on a server without testing monitors.

### Agent
- When one address is deleted on the server, the agent logs it once at WARN, for example `IPv6 address 2001:db8::1 was deleted from monitor ...; IPv6 monitoring stopped; run 'ntppool-agent setup' to register it again`, and stops `GetServers`, `GetConfig` and result submissions for that address. The other address carries on. When `ntppool-agent setup` makes the address active again, the agent picks it up without a restart.
- When the whole monitor is deleted, the agent logs it at WARN, repeats the message once an hour, and stops all work: both addresses, MQTT, config reloads and token refreshes. It keeps running and starts again in the same process after a new `ntppool-agent setup`. The deletion is kept in `state.json`, so a restarted agent doesn't call the api until it is registered again.
- Only an explicit signal from the servers counts as a deletion. Other errors are handled as before. When the api rejects the API key without such a signal, the agent logs `API key not accepted; if the monitor was deleted, run 'ntppool-agent setup' to register again`.
- With `--once` or `--sanity-only`, a deleted address or monitor makes the agent log the message and exit with an error, after it has tested the addresses that are still active. A paused or pending address is skipped instead of waited for.
- When the server lists a new address for an IP version, for example after `ntppool-agent setup` replaced it, the agent switches to the new address without a restart.
- `ntppool-agent api ok` reports a deleted address or monitor, and checks `GetConfig` for each active or testing address.
- The agent drops its certificate when `ntppool-agent setup` stores a new API key, and requests a new one when the certificate is for another monitor name. A monitor registered again under a new name no longer keeps using the old certificate.
- The message for an IP version that isn't active names its status, for example `IPv6 status is paused, waiting for activation`.
- New metric `monitor.status`.
- Fix: an IP version that had no address when the agent started was never monitored, even after it got one, until the agent restarted. It now waits for an address and starts when it is active.
- Fix: when the first config from `monitor-api` for an IP version had no base checks, the agent asked again only after an hour and monitored nothing until then. It now asks again after 10 seconds, waiting longer after each try, up to 20 minutes.
- Fix: `--once` checked 9 servers when `monitor-api` handed out more than 10. It now checks 10.
- Fix: stopping the agent before it had connected to the MQTT broker logged `monitor error` and exited with an error.
- Fix: with `--debug`, the OTLP log level from `monitor-api` (`info` unless the monitor has its own level) replaced the debug level once the agent got its config. `--debug` now keeps OTLP logs at debug. The server's level is still cached for the next start without `--debug`.

## v4.3.2

### Server
- Candidates on a server or monitor added in the last `new_candidate_window` (default 24h) are probed every `interval_testing` instead of `interval_candidate`. They have enough samples to be promoted within hours instead of about 32h.
- `GetServers` responses tell the agent how long to wait before it polls again, set with `--idle-initial-delay` and `--partial-batch-poll-interval`. Keep the partial interval at 0 for now; `cmd/monitor-api/README.md` has the details.
- New metric `get_servers_batches_total`.

### Selector
- A server 5 or more candidates short of its target gets a batch of new candidates in one review, instead of one per `trial_every`. Most are nearby monitors, a third are random.
- A monitor whose trial just ended isn't picked for a new trial right away.
- A healthy monitor with only an account limit or network diversity violation stays until another monitor can replace it. Before, it was demoted at once, also when nothing could take its place. When two monitors share a /20 (/44 for IPv6), only the worse one has the violation.
- Fix: a Postgres deadlock in one server's review made the selector exit. The review is now retried a minute later and counted in `selector_reviews_failed_total`.
- Fix: two candidates in the same /20 (/44) could both be promoted in one review and then both demoted in the next.
- Fix: a server with no active monitors could cycle between promoting and demoting the same monitors.
- Fix: one rule could undo a change another rule made in the same review, which could leave a server without active monitors or short of testing monitors.
- Fix: a candidate couldn't replace a testing monitor in its own /20 (/44).
- Fix: which of several equally ranked monitors got promoted could change from one review to the next. The lower monitor id now wins.
- Fix: when trial rule 2 couldn't move all under-sampled candidates in one review, it moved the best ranked first. It now moves the worst first.

### Agent
- When there is no work, the agent waits longer between `GetServers` calls, from 3 seconds up to about 2 minutes, and stays at that pace until it gets work. Each wait varies by ±30%, so the longest is 156 seconds. After the agent waits for its IP version to be active, for its MQTT session or for the local clock check, the sequence starts over. It also follows the wait times from `monitor-api`.
- The `ip_version` attribute on `monitor.servers_checked_total`, `monitor.ntp_queries_sent_total` and the `monitor.CheckHost` span is now `v4` or `v6`, like the other agent metrics (was `ipv4`/`ipv6`). Queries see both until every agent is upgraded.
- New metrics `monitor.get_servers_poll_interval` and `monitor.local_check_paused`.
- Fix: the agent could crash on a config change after an inactive IP version lost its address.
- Fix: the agent could take work while another client held its MQTT session. It now checks that its IP version is active, its MQTT session and the local clock before every `GetServers` call.

### Build
- `make release-snapshot` builds all archives and packages into `dist/` without publishing.

## v4.3.1

### Selector
- A monitor that `monitor-api` hasn't heard from in 7 days (`monitors.last_seen`), or ever, gets no new trials. Its other rows don't change: a candidate of such a monitor leaves through `trial_end` when its trial ends, like any candidate without samples.
- Fix: the selector skips `server_scores` rows where the monitor's IP version differs from the server's. `GetServers` never gave these rows work, but the selector counted them in a server's testing and candidate totals. It could also start a trial with one, and that trial blocked a slot for `candidate_window`. The `selector_monitor_servers` gauge and `monitor-api db settings` skip them too. Api migration 060 deletes the existing rows.

## v4.3.0

### Upgrade notes
- **Minimum agent version v4.0.5**: `monitor-api` refuses API calls from agents older than v4.0.5, with an error the agent logs telling the operator to upgrade. Those agents stop testing until they are upgraded. Agents before v4.0.5 republish their MQTT status only once an hour, so `monitor-api` would list them as offline most of the time.
- **Agent metrics endpoints removed**: `monitor-api` no longer serves `/monitors/metrics` and `/monitors/metrics/discovery`. They let Prometheus scrape agents through MQTT, but agents since v4.0.0 send their metrics over OTLP and answered the scrape with an empty body. Remove any Prometheus job that uses them. The agent still answers the `metrics` MQTT request with an empty reply, so rolling `monitor-api` back to an older version keeps working.
- **Deploy order**: api migration 056, then `monitor-api` and the selector from this release (`monitor-api` first or together), then api migration 057, then the api placement release.
  - 056 adds the `reserve` status to `server_scores_status`; the selector must know it before it writes any.
  - `monitor-api` first: `monitor-api` v4.2.4 hands out every row with a `queue_ts` older than 120 minutes whatever its status, so it would give `reserve` rows work every 2h once the selector writes them. This release's `monitor-api` hands out only `candidate`, `testing` and `active` rows. With it deployed first, `paused` rows just stay paused until the new selector, the only one that reviews rows without samples, unpauses them.
  - 057 sets `interval_candidate` to 4h and needs the selector's `candidate_window`; the api placement release starts placing rows.
  - Rollback: a selector from before this release doesn't skip `reserve` rows, and no earlier release skips unknown statuses, so don't roll the selector back while `reserve` rows exist. Roll back api migration 057 (`interval_candidate` back to 2h) first: a selector without `candidate_window` needs 8 samples over 24h and a 4h interval gives only 6, so no candidate would be promoted to testing.
- **Needs api migration 051**: Run the api migration that adds `log_scores.status` before deploying `monitor-api` and `monitor-scorer`. Without the column `monitor-api` fails every result submit and the scorer fails to read scores.

### Server
- `GetServers` hands out only rows with status `candidate`, `testing` or `active`; `paused` rows get no work. Candidates are due after `interval_candidate` (setting, default 2h, was a fixed 120 minutes); active and testing rows of a down server stay at 120 minutes.
- New `sample_window` setting (default 24h) in `system_settings("monitors")`: how far back the selector counts samples. It and `interval_candidate` set the selector's sample-count thresholds. A value below the minimum (1h for `sample_window`, 10m for `interval_candidate`) falls back to the default.
- New metrics `queue_handouts_total`, `queue_handout_interval_seconds`, `queue_live_servers` and `queue_interval_seconds`. The interval histogram leaves out active and testing rows of down servers, which run on the fixed 120 minutes.
- Fix: `monitor-api` sends `info` when the merged config has no `otlp_log_level`. Clearing a debug override now returns the agent to `info` when there's no system-level setting.
- Fix: `monitor-api` treats an agent as offline when its last "online" MQTT status is more than 15 minutes old. Before, an agent whose "offline" status was missed stayed listed until `monitor-api` restarted, so `/monitors/online`, metrics discovery and ad hoc NTP checks kept using it, and the Prometheus scrape through `/monitors/metrics` got a 502 after 8 seconds about 1,400 times a day for each such agent.
- `monitors_connected` is computed from the client list at scrape time, so it drops when an agent goes stale. The metric name and labels are unchanged.
- Fix: After a restart or broker reconnect, `monitor-api` uses the age of each agent's retained status to decide if the agent is online. It takes the age from the MQTT message expiry the broker has left, so the agent's clock doesn't matter. Before, a stopped agent's last "online" status, kept by the broker for up to a day, listed it as online for another 15 minutes after each restart.
- Fix: `monitor-api` exits with an error when the MQTT setup fails (for example the CA pool can't be loaded), instead of crashing with a nil pointer
- `log_scores` records the status the monitor's row for the server had when the monitor submitted the result. That is usually `candidate`, `testing` or `active`, but can be `reserve` or `paused` when the selector moved the row after `GetServers` handed it out. The scorer's own rows leave it empty.
- New `monitor-api db settings [--json]`: shows each key of `system_settings("monitors")` with the stored value, the value the selector uses and whether the api accepts it, the derived sample counts and trial numbers, and the load per IP version (rows per status, candidates per server, trial starts, promotions against `health_promotions`, candidate probes per monitor). It exits non-zero when a key the api requires is missing or under its minimum, or when a promotion needs more samples than a monitor can get. Run it after each edit of the setting.
- `monitor-api` and the selector log the same checks when they load the setting and when the problems change: errors at ERROR, other problems (such as a value replaced with the default) at WARN, message "monitor settings problem".
- The setting's keys, defaults and minimums moved to `go.ntppool.org/common/config/monitorsettings`, which the api uses too, so the api refuses the values the selector would replace with a default.
- Fix: the startup log's `min_count_for_testing` is computed over `candidate_window`, as the selector does, not `sample_window`.

### Selector
- New server status `reserve`: a monitor that is not a candidate, testing or active on a server. `GetServers` hands out no work for it. Rule 7 unpauses a resolved row to `reserve` (was `candidate`).
- Candidate trials. A server keeps `candidate_pool` (30) candidates and starts a trial every `trial_every` (12h) by making one random `reserve` row a candidate. The trial rule runs last in a review and uses only `status_since`, the status log and sample counts:
  1. a blocked candidate (global status, or a conflict a promotion to testing would hit that moving can resolve: network diversity, account limit) goes to `reserve`, reason `reserve: blocked`
  2. a candidate past its trial (`candidate_window`) with too few samples goes to `reserve`, reason `trial_end`
  3. candidates past their trial beyond the pool go to `reserve`, last ranked first, reason `trial_end`
  4. if no trial started within `trial_every`, one `reserve` row becomes a candidate, reason `trial_start`

  Rules 1-3 move at most 20 candidates per review.
- Candidates are counted over `candidate_window` (default 72h, minimum 1h) instead of `sample_window`; the candidate to testing threshold uses it. New settings in `system_settings("monitors")`: `candidate_pool` (default 30), `trial_every` (default 12h, minimum 1h) and `candidate_window` (default 72h, minimum 1h).
- `selector_server_monitors` leaves out `reserve` rows (they get no work; `selector_monitor_servers` counts them per monitor) and has more buckets between 20 and 200. The pause logic skips `reserve` rows.
- The selector reviews every `server_scores` row of a server, also rows without samples in the `sample_window`. An active or testing row that stopped reporting is demoted by the usual rules; the bootstrap rule only promotes candidates that have samples. A server whose active rows have no samples doesn't count as "looks bad".
- Promotions are limited per server and per boundary (candidate to testing, testing to active) over `promotion_window` (default 24h), counted from `server_scores_status_log`. The first matching row decides; demotions are never limited:

  | promotion | allowed when the count is |
  |---|---|
  | any, server looks bad (more than half of the active rows with samples are unhealthy) | 0 |
  | any, bootstrap mode (4 or fewer active rows) | not limited |
  | performance replacement (both healthy) | 0 |
  | health replacement (replaced monitor unhealthy) or fill | below `health_promotions` (default 3) |

- New settings `promotion_window` (default 24h, minimum 1h) and `health_promotions` (default 3) in `system_settings("monitors")`.
- Servers are reviewed every 2h (`review_every`), 4h after a change (`review_after_change`) and every 1h in bootstrap mode (`review_bootstrap`). It was 20 minutes, and 60 after a change. A value below 1m falls back to the default.
- Servers with `deletion_on` in the past aren't reviewed.
- New metric `selector_promotions_limited_total{to_status, kind}`: reviews where the limit refused a promotion.

### Agent
- Fix: The agent reports itself offline when it stops. Before, a normal stop sent no "offline" status, so `monitor-api` listed the agent as online until the status went stale (15 minutes) and again after each `monitor-api` restart for up to a day.
- Fix: The agent no longer logs "Failed to disconnect MQTT: context canceled" on every stop
- The "offline" MQTT status has no `UpdatedMQ` field. It used to carry the time the agent connected, since the broker publishes it later as the will.
- The MQTT status has a `MessageExpiry` field with the message expiry the agent set, so `monitor-api` can tell how long the broker held the status. For older agents `monitor-api` uses 86400 seconds, the value they all set.

### Build
- `github.com/eclipse/paho.golang` v0.24.0
- `go.ntppool.org/common` v0.11.1, which accepts dev builds and version strings with build details in `CheckVersion`

## v4.2.4

### Server
- **Internal HTTP API**: The `monitor-api` HTTP API on port 8095 (`/monitors/online`, `/monitors/metrics`, `/check/ntp/:ip`) moved to Echo v5 and the shared `ekko` setup. It exports `mqserver_requests_total`, `mqserver_request_duration_seconds` and request and response size metrics, gzips responses for clients that accept it, and turns a handler panic into a 500 with an access log line. The response header with the trace ID is now `TraceID` (was `Traceparent`).
- Fix: On shutdown, `monitor-api` lets requests to the internal HTTP API finish for up to 5 seconds instead of dropping them

### Build
- CI builds, tests and publishes with the shared woodpecker-std steps
- `go.ntppool.org/common` v0.11.0 and other dependency updates

## v4.2.3

### Server
- **Leap indicator scoring**: A response announcing a leap second (LI=1 or LI=2) scores -4 and caps the monitor's score at 5, so the server leaves the pool once most active monitors have tested it. No leap second is scheduled; some GPS-disciplined servers announce one by mistake every 256 weeks, and clients may insert it at the end of the month. A response flagged unsynchronized (LI=3) scores -1 instead of its usual positive step. Both record a `warning` in `log_scores.attributes`. Setting `allow_leap_announcements` in `system_settings("monitors")` turns off the LI=1/LI=2 penalty; `monitor-api` picks up the change within about 70 minutes.

## v4.2.2

### Upgrade notes
- **Legacy Twirp API removed**: `monitor-api` no longer serves the Twirp API at `/api/v1`. Only agents older than v4.0.0 used it. The Twirp-only `rpc_requests_total`, `rpc_responses_total` and `rpc_durations_seconds` metrics are gone too; use `rpc_server_call_duration_seconds` instead (below).

### Server
- **Connect request metrics**: `monitor-api` exports `rpc_server_call_duration_seconds{rpc_method, rpc_response_status_code}` for every Connect call, with the Connect status code (`OK`, `INVALID_ARGUMENT`, ...). Its `_count` series replaces the old request and response counters.
- **Database pool metrics**: `monitor-api`, `monitor-scorer` and the selector export `pgxpool_*` metrics for their PostgreSQL connection pools
- Internal server errors are sent to agents as "internal error" and logged on the server, instead of passing the error text through. Malformed or out-of-order batch IDs in `SubmitResults` return `invalid_argument`.
- Fix: `scorer_status.modified_on` is updated when the scorer saves its position

### Build
- Move to connect-go v2; the wire protocol is unchanged
- `go.ntppool.org/common` v0.10.6

## v4.2.1

### Upgrade notes
- **Selector metrics changed**: No selector metric has a `server_id` label anymore; it made the selector export over 120k series. `selector_status_changes_total` and `selector_constraint_violations_total` keep their monitor labels. `selector_monitor_pool_size` is replaced by the `selector_server_monitors{status}` histogram. `selector_globally_active_monitors` and `selector_constraint_blocked_monitors` are removed. Dashboards and alerts using these need updating.

### Server
- **Per-monitor server counts**: New `selector_monitor_servers{monitor_id_token, monitor_tls_name, status}` gauge with the number of servers for each monitor and status, refreshed every minute
- **Runtime metrics**: `monitor-api`, `monitor-scorer` and the selector export the standard `process_*` and `go_*` metrics
- Fix: A stratum 0 response with a zero reference ID no longer makes the whole `SubmitResults` batch fail on PostgreSQL. NUL bytes in the error text are stripped before it's stored.
- Fix: Constraint violations are counted once per monitor per server review; before, they were counted several times, including for promotions that were only being considered

### Client
- Fix: The i386 agent runs on CPUs without SSE2 (Pentium III and older) instead of crashing with SIGILL
- The version at startup and the "clock might not be ok, monitoring paused" message are logged at a higher level, so they still show when Info messages are filtered out (thanks Joachim Kroß)

### Packaging
- builds.ntppool.dev has index pages listing the recent agent builds, and `CHANGELOG.md` shows in the browser instead of downloading

### Build
- Go 1.27.2, Alpine 3.24.2, `go.ntppool.org/common` v0.10.5 and other dependency updates

## v4.2.0

### Upgrade notes
- **PostgreSQL replaces MySQL**: `monitor-api`, `monitor-scorer` and the selector talk to PostgreSQL; MySQL is no longer supported. Database settings come from `DATABASE_URI` or a `database.yaml` with a `postgres:` section, see the README. The agent doesn't care which database the server uses, so this agent release works with both server versions.
- **`log_scores.rtt` can be NULL**: Timeouts and implausible round trip times are stored as NULL instead of 0. Anything reading `rtt` has to treat NULL as "no measurement".

### Server
- **Bad timestamps count against the server**: A response with a zero or negative round trip time means the server reported spending longer on the request than the whole exchange took. It is now scored as an error ("implausible rtt": step -4, no offset) and the rtt is dropped; before, it was scored on its offset. The API server logs a warning with the server and the rtt.
- **Monitor ranking ignores timeouts**: Timeouts no longer count as a 0 ms round trip in the average used to rank monitors for a server, so monitors that see timeouts rank slightly lower than before.
- Fix: The selector no longer takes a second demotion slot for a paused or deleted monitor when trimming the testing pool, which could leave a healthy excess testing monitor in place
- Fix: `monitorsettings` keeps the last good settings when a refresh fails to parse, instead of going back to the defaults
- Fix: `monitor-scorer` returns the error when its setup fails instead of returning nil
- Fix: Data race on the MQTT client list in the metrics endpoint

### Client
- Fix: A sample with a zero or negative round trip time is reported as an error ("implausible rtt") instead of as a fast, healthy response. The other samples for the same server are preferred, and a server whose samples are all bad is reported as an error. On the local clock check, a reference server that fails this way counts as a failure.
- Fix: A traceroute that fails to start no longer stalls the rest of the batch, and its partial output is logged
- Fix: An empty configuration response from the API is reported as an error instead of causing a nil pointer dereference
- Fix: An ad-hoc NTP check from the web interface no longer changes the sample count of the agent's regular checks

### Build
- Update Go dependencies, including `go.ntppool.org/common` v0.10.3, and the Docker base image to Alpine 3.24.1

## v4.1.6

### Server
- **Selector sample-count thresholds**: The minimum sample counts for testing → active and candidate → testing promotions are derived from `interval_testing`. With `interval_testing` above about 45 minutes the fixed threshold couldn't be reached, which silently blocked every testing → active promotion. The default `interval_testing` is now 30 minutes (was 45).
- **Scorer catch-up**: While the scorer is behind, it skips redundant per-entry computation
- **Scorer metrics and tracing**: New `scorer_last_score_timestamp_seconds` and `scorer_last_batch_timestamp_seconds` gauges show how far behind the scorer is and whether monitors are submitting results; scorer SQL queries are traced with OpenTelemetry; the scorer metrics are documented in `scorer/README.md`
- Fix: The scorer no longer crashes and replays the same entry forever when a server has no recent monitor data, for example a server where every probe times out. Those entries are skipped and counted in `scorer_score_errors_skipped_total`.
- Fix: `SubmitResults` is back to one transaction per status; the single transaction added in v4.1.5 caused transaction deadlocks
- Fix: The scorer no longer holds row locks on `servers` for a whole batch, which made monitors' result submissions queue behind it. Servers are updated after the batch commits.
- Fix: Successful scorer batches no longer record an error span from a rollback after the commit

### Packaging
- **Postinstall systemd detection**: Skip `systemctl` calls when systemd isn't PID 1. The v4.1.2 check used `systemctl --version`, which succeeds in any container with `systemctl` installed; now check for `/run/systemd/system` instead.

### Build
- Update Go dependencies

## v4.1.5

### Server
- **SubmitResults transaction batching**: Wrap the per-status loop in one transaction; cuts per-RPC `Begin`/`Commit` overhead from N to 1
- **MQTT response router deadlock**: Fix a hang in `mqserver` that wedged all subsequent `CheckNTP`/`Metrics` requests when a receiver gave up on a late response

### Client
- **Higher RPC timeouts**: 30s response-header / 60s overall (was 10s/30s) so `SubmitResults` rides out database contention
- **trace_id on batch errors**: Batch error logs now carry the matching `trace_id` and failed batches surface as errored spans

## v4.1.4

### Client
- **Journald improvements**: Pick up upstream `go.ntppool.org/common` v0.10.2 with better systemd journal support

### Tests
- Stop client/config tests from depending on the live devel API; route HTTP through an in-process fake and add a tripwire test that fails if any test reaches an external network

## v4.1.3

### Client
- **Systemd journal integration**
  When stderr is connected to journald, log records are delivered via the native journal protocol with per-record `PRIORITY=`, so `journalctl -p` and `LogLevelMax=` in the unit file filter by severity. `DEBUG_INVOCATION` (from `RestartMode=debug`) automatically raises stderr verbosity to debug on a failed-restart attempt.
- **MQTT session takeover backoff**
  When the broker reports a session takeover (reasonCode `0x8E`), the agent escalates the reconnect backoff (2m → 5m → 10m → 15m) instead of reconnecting on the 10s default, and pauses NTP checks and result submission while another client holds the session. The backoff resets after 30 minutes of stable connection. The disconnect reasonCode is now always logged.

## v4.1.2

### Client
- **Configurable log levels**: New `--log-level` flag and `MONITOR_LOG_LEVEL` env var for stderr; OTLP log level is server-controlled via gRPC config and cached to state.json; `--debug` overrides both to DEBUG
- **OTEL service name**: Set explicit `OTEL_SERVICE_NAME=ntppool-agent` so logs appear in Loki with the correct service name

### Packaging
- **Systemd detection**: Postinstall script exits gracefully on non-systemd systems and in containers where systemctl exists but systemd isn't PID 1

### API
- New internal CA

### Build
- Build with Go 1.26 and refresh dependencies
- Migrate CI from Drone to Woodpecker

## v4.1.1

### Packaging
- **Replace legacy units on upgrade**: Postinstall disables all `ntppool-monitor@*` systemd units and clears failed unit records; goreleaser `conflicts` directive ensures clean package replacement

### Build
- Upgrade goreleaser

## v4.1.0

### Server
- **Access logs**: Include real client IP (via Fastly + RFC1918 XFF) and monitor name from the auth context
- **Middleware ordering**: Run authentication before logging so the certificate name is available when logs are generated (fixes `monitor=unknown` and `certificateKey didn't return a string` errors)

### Scorer
- **Score deduplication**: Reject out-of-order timestamps, fix zero-score edge cases in percentage comparison, and extract magic numbers to named constants
- **Skip unresolvable old log_scores**: Prevents the scorer from falling more than 3 hours behind when older entries can't be scored
- **SQL update metrics**: New `scorer_sql_updates_total` counter broken down by operation type to identify frequent update patterns

### API
- **Fewer stratum updates**: Minimize stratum update queries that were unnecessarily busy on the database

### Packaging
- **Replace legacy package**: Add `replaces` directive so deb/rpm/apk packages automatically uninstall the old `ntppool-monitor` package on upgrade

### Build
- Build with Go 1.25
- Allow manual build triggers; disable MySQL/MariaDB cert verification in test config

## v4.0.5

### MQTT & Ad Hoc Requests
- **Handler registration fix**: Restored MQTT ad hoc NTP query functionality broken in router migration
- **MQTT connection fix**: Fix immediate disconnnections in the client
- **Version filtering**: Ad hoc requests now only sent to clients on version 4.0.4+ or exactly 3.8.6

## v4.0.3

### Monitor Selection
- **Performance-based replacement**: Testing monitors can replace worse-performing active monitors
- **Safety thresholds**: Prevent removing all monitors when performance is universally poor
- **Auto-pause for constraint violations**: Monitors with unchangeable constraints (subnet/account) are paused instead of repeatedly failing
- **Data point requirements**: Minimum 9 measurements for testing promotion, 60 for active promotion
- **Account limit fixes**: Allow monitor swaps at account boundaries
- **Priority 0 fix**: Optimal performance monitors can now be promoted correctly

### Scoring & Reliability
- **Deadlock retry**: Exponential backoff for database deadlocks with telemetry
- **Paused server scores**: Added support for paused status in scoring

### Developer Tools
- **Simulation mode**: `selector simulate` command for safe algorithm testing
- **Server targeting**: `--server-id` parameter for processing specific servers

### Build
- **32-bit support**: Added 386 architecture builds with softfloat

## v4.0.2

### Packaging Improvements
- **RPM dependency alternatives**: Enabled dependency alternatives for RPM packages to improve installation compatibility
- **APK dependency cleanup**: Removed unnecessary APK package dependencies for Alpine Linux builds

### Debugging Features
- **NTP query debugging**: Added `MONITOR_DEBUG_NTP_QUERIES` environment variable for detailed NTP query logging

## v4.0.1

### Bug Fixes
- **Mutex crash fix**: Updated common package dependency to resolve critical mutex-related crashes
- **Authentication fixes**: Improved dual mTLS/JWT authentication support with proper `RequestClientCert` handling

### API Changes
- **Legacy API blocking**: Twirp API now blocked for monitors who upgraded to v4.0.0 and newer

## v4.0.0

## Breaking Changes

### Monitor Registration (REQUIRED ACTION)
- **v3.x monitors must re-register** using the new `ntppool-agent setup` process
- Old registration methods no longer supported
- New API key system replaces Vault-based authentication

## Monitor Agent Changes

### New Registration System
- New `setup` command for monitor provisioning
- Simplified dual-stack operation: single API key manages both IPv4 and IPv6 monitoring
- Improved configuration management with persistent state directory
- Enhanced error handling and retry logic for API operations
- Much improved setup flow for new monitors on the website

### Reliability Improvements
- Enhanced authentication and API communication
- Reduced registration delays between IPv4/IPv6 protocols
- Better handling of network connectivity issues
- Improved logging and diagnostic capabilities

### Platform Support
- Added RISC-V 64-bit architecture support
- Updated to Go 1.24 with latest dependencies

## Scoring Algorithm Changes

### Monitor Selection
- **Dynamic testing pool sizing**: Testing pool now adjusts based on active monitor availability
- **Performance-based replacement**: Monitors are selected based on performance metrics
- **Network diversity constraints**: Improved geographic and network distribution
- **Per-status change limits**: Prevents mass monitor changes that could affect server scores

### Scoring Improvements
- **Multi-segment offset scoring**: Updated scoring algorithm with stricter optimal performance thresholds (25ms vs previous 75ms) and two-segment linear degradation ranges
- **Stratum validation**: Raised threshold to 10
- **Response selection**: Prefers valid NTP responses over timeout errors
- **Bootstrap logic**: Emergency override system helps new servers get initial monitoring coverage
- **Scheduler optimization**: Uses queue timestamps for more efficient server scheduling

### Status Management
- Improved constraint checking for monitor promotions
- Better handling of monitors with no historical scores

## Technical Changes

### API & Communication
- New Connect RPC API replacing legacy Twirp
- Enhanced authentication with JWT tokens and bearer authorization
- **OpenTelemetry (OTLP) from the agent**: Metrics and logs are sent via OTLP for the first time in v4.0.0. Traces were already sent since v3.7.0. The agent's metrics moved from Prometheus to OpenTelemetry.
- Updated command-line interface using Kong for better flag parsing

### Configuration
- Uses systemd StateDirectory for persistent configuration storage
- Hot-reloading configuration changes without service restart
- Improved environment detection and API endpoint resolution

---

**Migration Note**: Operators running v3.x monitors should plan for re-registration as the old authentication system is no longer supported in v4.0.0.
