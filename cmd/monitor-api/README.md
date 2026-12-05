# monitor-api

`monitor-api` is the central API for the monitoring agents. Agents
connect with Connect RPC (`monitor.v2.MonitorService`) to get their
configuration and server lists and to submit test results. It also
tracks agent status over MQTT.

## Checking the settings

`monitor-api db settings` reads `system_settings("monitors")` and prints:

- each key: the stored value, the value the selector uses, whether the
  api accepts it (for `candidate_pool`, `trial_every`, `candidate_window`
  and `new_monitor_servers`), and why a stored value isn't used
- the derived values: the samples a candidate and a testing monitor can
  get against the count they need, the trials running at once per
  server, and the candidate target per server
- the checks: errors and warnings
- the load per IP version: servers and monitors, rows per status,
  candidates per server, trials started in the last 24h against the
  number one trial per `trial_every` gives (backfill batches and new
  servers add to it), promotions in `promotion_window` against
  `health_promotions`, candidate probes per monitor and hour, and the
  servers in bootstrap mode

It exits non-zero when a check is an error: a key the api requires is
missing or under its minimum, or a promotion needs more samples than a
monitor can get. Run it after each edit of the setting. `--json` prints
the same report as JSON. The database config is read from `--config`
(`database.yaml`), as for `db mon`:

```
monitor-api db -c database.yaml settings
```

The keys, defaults and minimums are in `go.ntppool.org/common/config/monitorsettings`,
shared with the api.

## Agent polling

Each `GetServers` response can tell the agent how long to wait before it
polls again. The waits are set with `monitor-api server` flags and change
with a restart:

- `--idle-initial-delay` (default `3s`, `1ms` to `120s`): sent as
  `idle_initial_delay_ms` with an empty batch. An agent uses it as the
  first wait of an idle sequence and backs off from there (1.5 times per
  empty batch, up to 2 minutes, ±30% jitter). It keeps that first wait
  until it gets work again, so a change applies to the next sequence.
- `--partial-batch-poll-interval` (default `0`, `0` to `120s`): sent as
  `min_poll_interval_ms` with a batch smaller than the batch limit. The
  agent starts its next `GetServers` no sooner than this long after the
  start of the previous one; checking and submitting the batch count
  toward it. `0` lets the agent poll as soon as it is done.

A full batch carries neither, and the agent polls again at once. Both
flags take whole milliseconds; other values stop `monitor-api` at startup.
The batch limit is the live `batch_size` setting the query used.

Agents before this release ignore both fields. An agent with this release
uses its own 3-second first wait and polls at once after a partial batch
when `monitor-api` is older. The agent logs and ignores a value over 120
seconds, or a field sent with the wrong kind of batch.

### Checking a polling change

Compare matched 24-hour windows before and after each step:

- load: the `GetServers` request rate,
  `rate(rpc_server_call_duration_seconds_count{rpc_method="monitor.v2.MonitorService/GetServers"}[5m])`
- the response split: `get_servers_batches_total` by `ip_version` and
  `outcome`
- agent cadence: the agent's `monitor.get_servers_poll_interval`
  histogram (OTLP, unit seconds), by `ip_version` (`ipv4`, `ipv6`) and
  `previous_outcome` (`empty`, `work`, `error`). An agent records the time
  from one `GetServers` start to the next, labeled with how the earlier
  attempt ended. It records nothing for its first poll per IP version or
  for the first poll after it paused (inactive, MQTT takeover or local
  clock check). Its exported instance identity finds the monitors with
  many empty polls.
- check cadence: `queue_handout_interval_seconds` by `ip_version` and
  `status`
- completed checks per monitor and IP version:
  `sum by (monitor, ip_version) (increase(tests_completed_total{result=~"ok|offset|timeout"}[24h]))`

Before a trial, record the production `interval_all` and check the
existing batch traces for how long a partial batch takes to check and
submit. A batch that already takes the partial interval or longer gets no
added wait.

The rollout stages:

1. Collect the `get_servers_batches_total` baseline with the existing
   agents.
2. Roll out agents with this release, with
   `--partial-batch-poll-interval` at 0, and compare check cadence.
3. Set `--partial-batch-poll-interval=10s` as a separate trial. Track
   monitors with few checks on their own when agent samples are
   available.

The proposed gate for a wider rollout, for operator review before the
trial: stop and investigate any monitor and IP version that stayed active
throughout, had at least 100 completed checks in the baseline window, and
whose completed checks drop by 10% or more. Review monitors with fewer checks one by
one. If the change explains a drop, set the partial interval back to 0
or roll back the agent stage that introduced it.

## Prometheus Metrics

`monitor-api` exports metrics on its metrics port (`--metrics-port`,
default 9000), along with the process (`process_*`) and Go runtime
(`go_*`) metrics.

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
`full`. A call that returns an error isn't counted here.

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

Monitors online over MQTT, one series per monitor and IP version. Rebuilt
when a monitor's MQTT status changes. `account` is always empty here.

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

## Example Queries

```promql
# Requests per second by method and status
sum by (rpc_method, rpc_response_status_code) (rate(rpc_server_call_duration_seconds_count[5m]))

# Error ratio
sum(rate(rpc_server_call_duration_seconds_count{rpc_response_status_code!="OK"}[5m]))
  / sum(rate(rpc_server_call_duration_seconds_count[5m]))

# p95 latency by method
histogram_quantile(0.95, sum by (le, rpc_method) (rate(rpc_server_call_duration_seconds_bucket[5m])))
```
