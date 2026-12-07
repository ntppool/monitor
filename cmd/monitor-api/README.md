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
  `health_promotions`, candidate probes per monitor and hour (a candidate
  created within `new_candidate_window` at `interval_testing`, others at
  `interval_candidate`), and the servers in bootstrap mode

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
- agent cadence: compare the `monitor.get_servers_poll_interval` histogram
  by `instance`, `ip_version`, and `previous_outcome` in the `ntpmonitor`
  tenant. See the [agent metrics reference](../../METRICS.md#ntppool-agent).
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

See the [monitor-api metrics reference](../../METRICS.md#monitor-api).
