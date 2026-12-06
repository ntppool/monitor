# NTP Pool Monitor metrics

- [ntppool-agent](#ntppool-agent) for polling and local clock checks
- [monitor-api](#monitor-api) for RPC calls, tests, and queue handouts
- [monitor-scorer](#monitor-scorer) for throughput, lag, and retries
- [Selector](#selector) for assignments, promotions, and reviews
- [Website API metrics](https://gitea.develooper.com/ntppool/api/src/branch/main/METRICS.md) for website API instrumentation and the monitor metrics summary

## ntppool-agent

The agent exports metrics over OTLP every 15 seconds. The default endpoint is
`https://api-buzz.mon.ntppool.dev:4318`, with the monitor's client certificate.
`OTEL_EXPORTER_OTLP_ENDPOINT` can override the endpoint.

The mon-buzz collector forwards the `monitor` and `rpc.client` metric families
to the Mimir tenant `ntpmonitor`. It derives the Prometheus `instance` label
from the verified client certificate's common name (the monitor's TLS name)
and adds `deployment_environment_name` for environment filtering.
Use the **Mimir (ntpmonitor)** data source in Grafana.
[Collector configuration](https://gitea.develooper.com/ntppool/flux-ntp/src/branch/main/ntpedge/hkga/mon-buzz/otel-mon-buzz.yaml)

| OTLP instrument | Type | Unit | Instrument labels | Meaning |
| --- | --- | --- | --- | --- |
| `monitor.local_check_paused` | Gauge | 0 or 1 | `ip_version` (`v4`, `v6`) | Whether the local clock check is blocking polling for this family. |
| `monitor.status` | Gauge | 1 | `ip_version` (`v4`, `v6`), `status` (`pending`, `testing`, `active`, `paused`, `deleted`) | Current status of each IP family that has an address, reported as 1. Both families report `deleted` after the whole monitor was deleted. Sent over OTLP with the client certificate, so after a whole-monitor deletion it stops when the certificate expires (5-day TTL). |
| `monitor.local_check_up` | Gauge | 0 or 1 | `host`, `ip_version` (`v4`, `v6`) | Latest local NTP check for each tested reference host (1 passed, 0 failed). |
| `monitor.local_check_time` | Gauge | Unix seconds | `host`, `ip_version` (`v4`, `v6`) | Time of the latest check for each tested reference host. |
| `monitor.get_servers_poll_interval` | Histogram | Seconds | `ip_version` (`v4`, `v6`), `previous_outcome` (`empty`, `work`, `error`) | Time between consecutive `GetServers` starts, labeled by the earlier attempt's outcome. The first poll at startup or after a pause has no interval sample. |
| `monitor.servers_checked_total` | Counter | Server checks | `ip_version` (`v4`, `v6`) | Calls to check an NTP server, including the local check's reference hosts. |
| `monitor.ntp_queries_sent_total` | Counter | NTP queries | `ip_version` (`v4`, `v6`) | Individual NTP query attempts, including failures. A server check can send several queries. |
| `monitor.rpc_requests_total` | Counter | RPC attempts | `type` (`config`, `getServers`, `submitResults`), `status_code` (`success`, `error`) | Agent calls to those three procedures. |
| `monitor.ssl_earliest_cert_expiry` | Gauge | Unix seconds | | Expiration time of the agent's current leaf certificate. |
| `rpc.client.call.duration` | Histogram | Seconds | `rpc.method`, `rpc.system.name`, `rpc.response.status_code`, `server.address` and `server.port` when available, `error.type` on errors | Connect client call duration from `otelconnect`. |

### Local clock check pauses

| Latest sample | Meaning |
| --- | --- |
| `1` | The local clock check blocks server polling for this address family. |
| `0` | The local clock check passed and allows polling for this address family. |
| Missing or older than 90 seconds | Unknown to the website and timeline. This can happen before the first check, while the family is inactive, during MQTT takeover backoff, after shutdown, on older agents, or if telemetry stops arriving. |

Only continuous monitoring runs report the pause gauge. Runs with
`--once` or `--sanity-only` emit no pause samples.

The agent reports the polling decision separately from the per-host check
results. The website API's `GetMonitorMetricsSummary` looks up recent reports
for the monitor detail page, which shows **Paused by local clock check** next
to the affected address. Grafana's **NTP Pool Monitor - Technical
Infrastructure** dashboard plots a timeline per monitor and family and leaves
gaps where reports expire.
[Website API metrics](https://gitea.develooper.com/ntppool/api/src/branch/main/METRICS.md) ·
[Dashboard source](https://gitea.develooper.com/ntppool/flux/src/branch/main/infrastructure/grafana/base/dashboards/json/monitor-infrastructure.json)

List families reporting a pause in production. Drop `== 1` to see both
reported states. The name matcher accepts dotted OTLP and underscore-normalized
names. `last_over_time` takes the latest sample from each series.

```promql
max by (instance, ip_version) (
  last_over_time({__name__=~"monitor[._]local_check_paused",
    deployment_environment_name="prod", instance!=""}[90s])
) == 1
```

Check which reference hosts last failed for a given monitor. Replace
`MONITOR_TLS_NAME` with the monitor's certificate name. Use
`monitor.local_check_time` for the actual check time, since each export
can repeat the last observed result.

```promql
last_over_time({__name__=~"monitor[._]local_check_up",
  instance="MONITOR_TLS_NAME", ip_version="v4"}[5m]) == 0
```

Compare the p95 time between polls by family and previous outcome for a
monitor. The histogram matcher accepts bucket names with or without the
seconds suffix.

```promql
histogram_quantile(0.95, sum by (le, ip_version, previous_outcome) (
  rate({__name__=~"monitor[._]get_servers_poll_interval(_seconds)?_bucket",
    instance="MONITOR_TLS_NAME"}[1h])
))
```

See the [monitor API metrics](#monitor-api) for server-side request and
test rates when investigating a drop in polling.

## monitor-api

`monitor-api` serves `/metrics` on its metrics port (`--metrics-port`,
default 9000), along with the process (`process_*`) and Go runtime
(`go_*`) metrics. The website API reads `tests_completed_total` through
Trickster's `/mimir-ntp/` route, which includes the `ntpedge` tenant.
See the [website API metrics reference](https://gitea.develooper.com/ntppool/api/src/branch/main/METRICS.md).

### RPC Calls

#### `rpc_server_call_duration_seconds`
**Type**: Histogram
**Labels**: `rpc_method`, `rpc_response_status_code`, `rpc_system_name`, `error_type`

Duration of each Connect RPC call. Recorded by the `otelconnect`
interceptor and exported through the Prometheus registry
(`server/metrics/otel.go`). The `_count` series is the request count.

- `rpc_method`: the procedure, e.g. `monitor.v2.MonitorService/GetServers`
- `rpc_response_status_code`: `OK`, or the Connect error code in upper
  case, e.g. `INVALID_ARGUMENT`, `UNAUTHENTICATED`, `INTERNAL`
- `rpc_system_name`: `connectrpc`, or `grpc` for gRPC and gRPC-Web clients
- `error_type`: the same code as `rpc_response_status_code`; only on errors

**Buckets**: 5ms to 10s

#### `get_servers_batches_total`
**Type**: Counter
**Labels**: `ip_version`, `outcome`

Successful `GetServers` responses. `ip_version` is `v4` or `v6`;
`outcome` is `empty`, `partial` (fewer servers than the batch limit) or
`full`. Use the RPC histogram's count for all requests, including errors.

### Work Queue

`ip_version` is `v4` or `v6`, and `status` is the assignment status
(`active`, `testing`, or `candidate`).

| Metric | Type | Unit | Labels | Meaning |
| --- | --- | --- | --- | --- |
| `queue_handouts_total` | Counter | Handouts | `ip_version`, `status` | Server assignments handed out by `GetServers`. One response can include several handouts. |
| `queue_handout_interval_seconds` | Histogram | Seconds | `ip_version`, `status` | Time since the prior handout of the same server to the same monitor. Samples cover repeat handouts outside the 120-minute down-server cadence for active and testing rows. |
| `queue_live_servers` | Gauge | Servers | `ip_version` | Servers whose deletion time is unset or in the future. Refreshed every five minutes. |
| `queue_interval_seconds` | Gauge | Seconds | `status` | Configured interval for each assignment status. Refreshed every five minutes. New candidate rows can use the testing interval during their initial probe window. |

### NTP Tests

#### `tests_requested_total`
**Type**: Counter
**Labels**: `monitor`, `ip_version`, `account`, `account_id`

Servers handed to monitors to test, counted in `GetServers`.

#### `tests_completed_total`
**Type**: Counter
**Labels**: `monitor`, `ip_version`, `result`, `version`, `account`, `account_id`

Test results received in `SubmitResults`.

- `monitor`: the monitor's TLS name
- `ip_version`: `v4` or `v6`
- `result`: `ok`, `offset`, `timeout`, `signature_validation`, `batch_out_of_order`
- `version`: the `SubmitResults` data version
- `account`: the account's ID token; `account_id`: the numeric account ID
  (`0` without an account)

### MQTT

#### `monitors_connected`
**Type**: Gauge
**Labels**: `client`, `version`, `ip_version`, `account`, `account_id`, `depenv`

Number of online MQTT clients per label set, calculated at scrape time.
`client` is the monitor hostname. An online client goes stale 15 minutes
after its last online status. `account` is empty here, and `account_id` is
`0` without an account.

### Database Pool

The `pgxpool_*` metrics come from `pgdb.NewPoolCollector` in
`go.ntppool.org/common`:

| Metric | Type | Labels |
|---|---|---|
| `pgxpool_connections` | Gauge | `state` (`acquired`, `constructing`, `idle`) |
| `pgxpool_max_connections` | Gauge | |
| `pgxpool_acquires_total` | Counter | |
| `pgxpool_acquire_seconds_total` | Counter | |
| `pgxpool_empty_acquires_total` | Counter | |
| `pgxpool_empty_acquire_wait_seconds_total` | Counter | |
| `pgxpool_canceled_acquires_total` | Counter | |
| `pgxpool_new_connections_total` | Counter | |
| `pgxpool_destroyed_connections_total` | Counter | `reason` (`max_idle`, `max_lifetime`) |

### Build

#### `monitorapi_build_info`
**Type**: Gauge
**Labels**: `version`, `git`, `gittime`, `buildtime`

Always 1.

### Monitor API queries

```promql
# Requests per second by method and status
sum by (rpc_method, rpc_response_status_code) (rate(rpc_server_call_duration_seconds_count[5m]))

# Error ratio
sum(rate(rpc_server_call_duration_seconds_count{rpc_response_status_code!="OK"}[5m]))
  / sum(rate(rpc_server_call_duration_seconds_count[5m]))

# p95 latency by method
histogram_quantile(0.95, sum by (le, rpc_method) (rate(rpc_server_call_duration_seconds_bucket[5m])))

# Successful GetServers responses per second by family and batch outcome
sum by (ip_version, outcome) (rate(get_servers_batches_total[5m]))

# p95 repeat handout interval by family and assignment status
histogram_quantile(0.95,
  sum by (le, ip_version, status) (rate(queue_handout_interval_seconds_bucket[1h])))
```

Compare repeat handout intervals with `queue_interval_seconds` to check
whether monitors are getting checks at the expected cadence.

## monitor-scorer

`monitor-scorer` serves `/metrics` on its metrics port (`--metrics-port`,
default 9000). It serves `scorer_build_info` (a gauge set to 1 with
`version`, `git`, `gittime`, and `buildtime`), Go and process metrics, and
the same [database pool metrics](#database-pool)
as `monitor-api`. The scorer's own instruments are in [runner.go](scorer/runner.go).

### Throughput

#### `scorer_runs`
**Type**: Counter
**Labels**: none

Number of times `Run()` has been invoked (one increment per scheduler tick, not per scorer).

#### `scorer_processed_count`
**Type**: Counter
**Labels**: `scorer`

`log_scores` rows covered by successful batches, including skipped
iterations, by scorer name (`every`, `recentmedian`).

#### `scorer_iterations_skipped_total`
**Type**: Counter
**Labels**: `scorer`

Per-`log_score` iterations whose compute (`GetServerScore`, `Scorer.Score`, `UpdateServerScore`) was skipped because the score hasn't materially changed since the last compute for that server. Only emitted by the main scorer (`recentmedian`) and only when lagging behind real time:

- never fires when lag < 5 min (steady state is identical to pre-change behavior)
- fires within a 5 min freshness window when lag is 5 min–1 hr
- fires within an 18 min freshness window when lag > 1 hr

A score drift >5% from the last computed score always triggers compute regardless of tier, so significant degradations are never masked. Skipped iterations still advance `scorer_status.log_score_id` (they are part of the same batch), so the bookmark moves forward as expected.

#### `scorer_batch_size`
**Type**: Histogram
**Labels**: `scorer`
**Buckets**: 10 → 200, linear (step 10)

Number of records processed per successful batch.

#### `scorer_batch_duration_seconds`
**Type**: Histogram
**Labels**: `scorer`
**Buckets**: 10 ms to 5.12 s, exponential (factor 2)

Wall-clock time to process a single batch (the `process()` function), including the transaction commit and post-commit `UpdateServer` drain.

### Freshness

#### `scorer_last_score_timestamp_seconds`
**Type**: Gauge
**Labels**: `scorer`

Unix timestamp in seconds from the last input row in the most recent
successful non-empty batch. Subtract it from `time()` to see how far
the input data is behind wall clock time.

Grafana lag expression:
```promql
time() - scorer_last_score_timestamp_seconds
```

#### `scorer_last_batch_timestamp_seconds`
**Type**: Gauge
**Labels**: `scorer`

Unix wall-clock time in seconds when the scorer last completed a non-empty
batch. If the timestamp stops advancing, compare incoming test rates,
scorer errors, and scrape health to distinguish idle input, failed
processing, and a stopped scorer.

Alert expression:
```promql
time() - scorer_last_batch_timestamp_seconds > 300
```

Both timestamp gauges appear after the first successful non-empty batch
for each scorer. Check scrape health and missing series alongside a
timestamp-based alert.

### Errors and Retries

#### `scorer_score_errors_skipped_total`
**Type**: Counter
**Labels**: `scorer`, `reason`

Rows skipped after a score calculation error. `no_recent_scores` means
the scorer had no recent samples to use. `stale_entry` covers other score
errors on input rows more than three hours old. Both let the batch
continue.

#### `scorer_errors`
**Type**: Counter
**Labels**: none

Cumulative count of errors in `Run()` and post-commit `UpdateServer` failures. Includes deadlock exhaustion after the retry budget is spent.

#### `scorer_deadlocks_total`
**Type**: Counter
**Labels**: none

Errors classified as deadlocks during batch processing or post-commit
`UpdateServer`, including PostgreSQL SQLSTATE 40P01. A deadlock at
commit counts twice, once in the batch and again in the retry handler.
The runner counts the final error again when it gives up retrying.

#### `scorer_retries_total`
**Type**: Counter
**Labels**: `scorer`, `reason`

Batch attempts that hit an error classified as a deadlock, labeled
`reason="deadlock"`. The counter includes the failed attempt that ends
a retry sequence. Exponential backoff starts at 5 seconds, caps the
base interval at 60 seconds, and gives up after a 10-minute retry budget.

### SQL Operations

#### `scorer_sql_updates_total`
**Type**: Counter
**Labels**: `operation`

Per-operation count of individual SQL writes. Operation values:

- `insert_log_score` — new score row written (only when score changed or refresh interval elapsed)
- `update_server_score` — `server_scores.score_raw`/`score_ts` updated
- `update_server_score_status` — `server_scores.status` forced to `active` (scorer monitors are always active when producing scores)
- `insert_server_score` — first-time `server_scores` row for a (server, scorer) pair
- `update_server` — post-commit `servers.score_ts`/`score_raw` update, one per server per batch (recentmedian only)
- `update_server_deduped` — count of redundant per-server updates skipped within a batch (recentmedian only)
- `update_scorer_status` — bookmark advance for the scorer's `last_id`

### Scorer queries

**Processing rate per scorer:**
```promql
rate(scorer_processed_count[5m])
```

**Lag of processed data behind real time:**
```promql
time() - scorer_last_score_timestamp_seconds
```

**Minutes since the last completed non-empty batch:**
```promql
(time() - scorer_last_batch_timestamp_seconds) / 60
```

**Deadlock rate:**
```promql
rate(scorer_deadlocks_total[5m])
```

**p95 batch duration:**
```promql
histogram_quantile(0.95, rate(scorer_batch_duration_seconds_bucket[5m]))
```

**Skipped score errors by reason over the last hour:**

```promql
sum by (scorer, reason) (increase(scorer_score_errors_skipped_total[1h]))
```

Use the `scorer.process_batch` OpenTelemetry span to investigate an
individual slow batch.

## Selector

The selector serves `/metrics` on its metrics port (`--metrics-port`,
default 9000), along with process (`process_*`), Go runtime (`go_*`), and
[database pool metrics](#database-pool).
`selector_build_info` is a gauge set to 1 with `version`, `git`,
`gittime`, and `buildtime` labels.

Metrics are labeled per monitor where useful and never per server. A
`server_id` label used to make the selector export well over 100k
series; per-server detail is in the `server_scores` table and the
"applied status change" log lines.

### Status Changes

#### `selector_status_changes_total`
**Type**: Counter
**Labels**: `monitor_id_token`, `monitor_tls_name`, `from_status`, `to_status`, `reason`

Successful status update statements, including those in reviews that
later roll back. Use `selector_monitor_servers` to see assignments
currently stored in the database.

**Status values**: `candidate`, `testing`, `active`, `paused`, `reserve`

**Common reasons** (see [process.go](selector/process.go) and [trials.go](selector/trials.go)):
- `candidate to testing`, `promotion to active`
- `replacement promotion`, `replaced by better candidate`
- `active-testing swap (promote)`, `active-testing swap (demote)`
- `gradual removal (health or constraints)`, `blocked by constraints or global status`
- `excess active demotion`, `excess testing monitors`
- `bootstrap: promoting healthy candidate`, and the `emergency promotion` variants for promotions on a server with no active monitors (these pass the same constraint checks)
- `constraint resolution: unpausing resolved constraint` for `paused` to `reserve`
- `trial_start` for `reserve` to `candidate`, and `trial_end` or `reserve: blocked` for moves back to `reserve`

#### `selector_promotions_limited_total`
**Type**: Counter
**Labels**: `to_status`, `kind`

Server reviews where the daily promotion budget refused a promotion, at
most once per review for each `to_status` and `kind` (`fill`, `health`,
`performance`). Rate it to see replacements skipped by the limit.

### Constraint Violations

#### `selector_constraint_violations_total`
**Type**: Counter
**Labels**: `monitor_id_token`, `monitor_tls_name`, `constraint_type`

Incremented once per server review for each evaluated monitor that is in
constraint violation.

**Constraint types**:
- `network_same_subnet` - Monitor and server in same /24 (IPv4) or /48 (IPv6) subnet
- `account` - Monitor and server belong to the same account
- `limit` - Account has exceeded per-server monitor limit
- `network_diversity` - Multiple active or testing monitors in same /20 (IPv4) or /44 (IPv6) network. Only the rows after the first are in violation: active rows rank before testing rows, and within a status the better ranked row stays.

### Per-Monitor Assignments

#### `selector_monitor_servers`
**Type**: Gauge
**Labels**: `monitor_id_token`, `monitor_tls_name`, `status`

Number of servers each monitor is assigned to, by `server_scores`
status, including `reserve`. Refreshed from the database every minute,
so removed monitors drop out.

### Per-Server Pool Sizes

#### `selector_server_monitors`
**Type**: Histogram
**Labels**: `status`

Number of evaluated monitors per server in each status (`active`,
`testing`, `candidate`, `paused`) at the start of a review. A status with
no monitors contributes a zero observation. Use `selector_monitor_servers`
for `reserve` assignments.

### Processing

#### `selector_process_duration_seconds`
**Type**: Histogram

Seconds spent processing one server, measured before the review
transaction commits.

#### `selector_monitors_evaluated_total`, `selector_changes_applied_total`, `selector_changes_failed_total`
**Type**: Counter

Monitors evaluated, successful status updates in reviews that reach the
end of processing, and failed status updates. The counters are recorded
inside the transaction. A failed update ends the review and rolls back
its database changes.

#### `selector_reviews_failed_total`
**Type**: Counter
**Labels**: `reason` (`deadlock`, `serialization`)

Server reviews rolled back after a Postgres deadlock or serialization
failure. The server is reviewed again a minute later (see [review cadence](selector/README.md#review-cadence)).

### Monitor Identification

- **`monitor_id_token`**: Unique per monitor; distinguishes the IPv4 and IPv6 monitors of a host
- **`monitor_tls_name`**: Human-readable name, shared by a host's IPv4 and IPv6 monitors

An empty identifier appears as `unknown` in its label.

### Selector queries

```promql
# Servers per monitor and status
sum by (monitor_tls_name, status) (selector_monitor_servers)

# All monitor/server assignments by status
sum by (status) (selector_monitor_servers)

# Share of reviewed servers with no active monitor
sum(rate(selector_server_monitors_bucket{status="active", le="0"}[1h]))
  / sum(rate(selector_server_monitors_count{status="active"}[1h]))

# Average active monitors per reviewed server
sum(rate(selector_server_monitors_sum{status="active"}[1h]))
  / sum(rate(selector_server_monitors_count{status="active"}[1h]))

# Successful status update statements per monitor, including later rollbacks
sum by (monitor_tls_name, from_status, to_status) (increase(selector_status_changes_total[1h]))

# Constraint violations by type
sum by (constraint_type) (rate(selector_constraint_violations_total[5m]))

# Reviews limited by the daily promotion budget
sum by (to_status, kind) (increase(selector_promotions_limited_total[1h]))

# Processing time
histogram_quantile(0.95, rate(selector_process_duration_seconds_bucket[5m]))
```
