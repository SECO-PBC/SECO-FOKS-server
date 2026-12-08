# Server observability (OpenTelemetry)

The FOKS server processes can export OpenTelemetry **metrics** and **traces** over OTLP/gRPC. In SECO staging they go to a Datadog Agent sidecar (setup: `scripts/deploy/README.md`, "Telemetry (Datadog)"). The code is vendor-neutral: anything that accepts OTLP works, including an OTel Collector, Grafana Alloy or Jaeger.

Telemetry is **off by default**. When it's off the server installs no-op providers, does not wrap RPC handlers, and attaches no pgx tracer, so the cost is a few nil-free calls.

**Not covered: the SECO daemon.** The daemon (`SECO-FOKS/apps/daemon`) is not instrumented. Its RPCs to this server are measured server-side like any client's, and can't be told apart from phone traffic. Nothing inside it is measured: poll lag, AI backend latency, its own queueing. Daemon telemetry is deferred. It has its own constraints: it runs in a TEE with plaintext access, and dstack can't run an agent sidecar.

## Privacy rule

SECO promises end-to-end encryption, and the team has ruled out client-style telemetry (2026-06-19). Server telemetry therefore carries **only aggregate, non-identifying attributes**:

| Allowed | Never allowed |
|---|---|
| server type (`service.name`), RPC method name, proto status code name, DB type, SQL operation keyword, static transaction names (`shared.TxName`), phase/op/outcome/result enums, counts | UIDs, usernames, FQNs, team / channel / device IDs, user host names, remote IPs, message metadata, SQL parameters, raw error strings |

How the code enforces this:
- **RPC spans** record the proto status code name, never `err.Error()`.
- **pgx spans** record the SQLSTATE, never the Postgres message (messages can echo values). They are named `pg.<OP>`. SQL text is recorded only when `db_statement: true`; all server SQL is parameterized (`$n`), and parameters are never recorded.
- **Container logs: staging-only exception.** Since 2026-11-11, staging ships the foks-server and Postgres container logs to Datadog **raw**. These logs do not follow the table above. zap logs contain UIDs, team IDs and client IPs, and Postgres error `DETAIL` lines can echo row values. This was accepted for staging only. Before the sidecar runs anywhere else, either turn log collection off or add masking rules (see "Logs" below).
- **The `allowedTelemetryKeys` test** in `server/shared/telemetry_test.go` is the allowlist. Every exported attribute key must be in it, and a planted user ID must not appear in any attribute, span name, status or event. Adding a key is a privacy decision.

## Logs

In staging, the Datadog Agent tails container logs from disk. It collects only the containers that have a `com.datadoghq.ad.logs` label in `scripts/deploy/datadog/docker-compose.datadog.yml`:

| Containers | `source` | `service` |
|---|---|---|
| each foks-server container | `go` | `foks-<server type>`, the same as the OTel `service.name` (e.g. `foks-realtime`), so logs, APM and `foks.*` metrics line up |
| `postgresql` | `postgresql` | `postgresql`. A `multi_line` rule joins `DETAIL`/`STATEMENT`/`HINT` lines to their event |

Nothing else is collected, including the agent's own logs and any new container without a label. Volume is about 430k events (~170 MB) a day, measured 2026-11-11. About 98% of it is one `foks-user` info line, `userLoader::uidMerkleKeys`, written on every team-chain load. A Datadog index exclusion filter on `service:foks-user "userLoader::uidMerkleKeys"` keeps those lines out of the index (which is what's billed per event) while still ingesting them, at a cost of cents.

- **Searching:** for example, `env:staging service:foks-realtime status:warn`. zap writes JSON, so Datadog maps `level` to the status, `msg` to the message, and the other fields to attributes (`@remoteAddr`, `@caller`, ...).
- **Timestamps:** zap's `ts` is epoch seconds, which Datadog doesn't remap by default, so events carry the time the agent read them (normally under a second later). If that matters, add a date remapper on `ts` in a Datadog log pipeline.
- **Trace correlation:** structured logs (`Infow`/`Warnw`/`Errorw`/`Debugw`/`WarnwWithContext` on `MetaContext`) written under a sampled span carry `dd.trace_id` and `dd.span_id`. These are the lower 64 bits of the OTel IDs as decimals, which is the format Datadog documents. Datadog uses them to link the log line and the trace both ways: the trace's **Logs** tab, and the log's **Trace** panel. Logs **without** these fields:
  - logs written before an RPC span exists, such as `servConnection` TLS handshake failures;
  - background loops;
  - the unstructured `Error`/`Infof`/`Errorf` calls;
  - logs written directly through `lib/core`, such as `reply error`;
  - logs under an unsampled trace, because a link to it would be dead.

  The IDs are random and identify no one (`addTraceLogFields` in `server/shared/telemetry.go`).
- **For prod:** shipping raw logs breaks the privacy rule. Either set `DD_LOGS_ENABLED: "false"` or add `log_processing_rules` of type `mask_sequences` to every label to mask IPs and IDs. Masking is a regex on the raw line, so it can't be exhaustive. Prefer dropping `info` lines and auditing what's left.

## Configuration

This is the `telemetry` block in the server jsonnet config. It is present but disabled in `conf/srv/*.jsonnet`; turn it on per host in `local.pre.libsonnet`'s `final()`.

| Key | Default | |
|---|---|---|
| `enabled` | `false` | |
| `otlp_endpoint` | `datadog-agent:4317` | OTLP/gRPC `host:port` |
| `secure` | `false` | TLS to the endpoint; the sidecar is on the private compose network |
| `env` | — | becomes `deployment.environment.name` (Datadog `env`). Must match the agent's `DD_ENV`; a warning is logged if empty |
| `trace_sample_ratio` | `1.0` | fraction of root spans kept |
| `trace_sample_methods` | `{}` | per-RPC overrides of `trace_sample_ratio`, keyed `"<Protocol>.<method>"` |
| `metric_interval_ms` | `10000` | export period |
| `db_statement` | `false` | record parameterized SQL text on DB spans |

The resource sets `service.name = foks-<server type>`, e.g. `foks-realtime` or `foks-user`. Counters and histograms use **delta** temporality. Histograms are **base-2 exponential**, which Datadog turns into distributions, so p50, p95 and p99 are accurate without picking bucket boundaries.

## Metrics

| Metric | Type | Attributes | Where |
|---|---|---|---|
| `foks.rpc.server.duration` | histogram, ms | `rpc.method`, `outcome` | every RPC (`shared.InstrumentProtocol`, applied by the `ProtocolRegistrar` that `serveConnection` passes to `RegisterProtocols`) |
| `foks.rpc.server.errors` | counter | `rpc.method`, `error.code` | |
| `foks.rpc.server.active` | up-down | `rpc.method` | in-flight handlers |
| `foks.rpc.server.connections` | up-down | — | open client connections |
| `foks.db.query.duration` | histogram, ms | `db.type`, `db.operation.name`, `outcome` | every pgx query (`pgTracer`) |
| `foks.db.query.errors` | counter | `db.type`, `db.operation.name`, `db.response.status_code` | |
| `foks.db.pool.acquire.duration` | histogram, ms | `db.type` | wait to acquire a pooled connection |
| `foks.db.pool.{acquired,idle,total,max}` | gauge | `db.type` (+ `db.kv_shard`) | `pgxpool.Stat()` |
| `foks.db.pool.empty_acquires`, `foks.db.pool.acquire_wait` | counter | `db.type` | acquires that had to wait, and for how long |
| `foks.db.tx.duration` | histogram, ms | `db.tx.name`, `outcome` | `RetryTx`/`RetryTx2`, from the first BEGIN to the final COMMIT, including retries but **not** the success hook |
| `foks.db.tx.post_commit.duration` | histogram, ms | `db.tx.name` | the `RetryTx2` success hook, run after COMMIT (for sends, the wake) |
| `foks.db.tx.retries` | counter | `db.tx.name` | retries after a COMMIT that never reached the server (connection-level; rare). Deadlocks and serialization failures are **not** retried |
| `foks.rt.phase.duration` | histogram, ms | `phase` (+ `op` on `wake`) | realtime: `lock`, `prune`, `insert`, `fanout`, `wake`, `reconcile` |
| `foks.rt.fanout.members` | histogram | `op` | members woken per wake. `op`: `send`, `read_mark`, `receipts`, `mute`, `acl`, `channel`, `reconcile` |
| `foks.rt.poll.duration` | histogram, ms | `outcome` | `rtPollInbox`: `bumped_immediate`, `bumped`, `timeout`, `cancelled`, `error` |
| `foks.rt.reconcile` | counter | `result` | late-join fan-in: `memory`, `cursor` or `full` (slow path) |
| `foks.rt.pollers.parked` | gauge | — | parked long-polls (realtime only) |
| `foks.rt.push_outbox.backlog` | gauge | `status` | `queued`/`sending` rows, sampled every 30s (realtime only) |
| `foks.rt.push_outbox.oldest_age` | gauge, s | — | age of the oldest `queued`/`sending` row; 0 when there are none (use `backlog` to tell an empty queue from a just-queued row). Alert on it exceeding a few minutes. A gap in either gauge means the probe skipped that sample (realtime pool saturated) or failed (logged at Warn once) |
| `foks.merkle.node_cache.requests` | counter | `merkle.cache.kind`, `result` | merkle tree reads by hash (`Reader.SelectNode` / `SelectLeaf`, fork-only `merkle_read_cache.go`): `kind` is `node` or `leaf`; `result` is `hit`, `miss` (this read ran one `SELECT` on `foks_merkle_tree`) or `coalesced` (waited for another read's `SELECT` of the same hash) |
| `foks.merkle.node_cache.entries` | gauge | `merkle.cache.kind` | nodes and leaves held in that cache; reported only once something has read a node or leaf by hash (on staging, merkle_query) |
| `seco.client.latency` | histogram, ms | `client.metric`, `client.platform`, `client.app_version`, `client.source` (channel opens) | opt-in client-measured latency from `reportClientAnalytics` (fork-only; `docs/client-analytics.md`). Platform `unknown` means a client newer than the server; `client.app_version` is `major.minor.patch` for up to 32 versions/hour, then `other`; `client.source` is `memory`/`warm`/`cold`/`offline` |
| `seco.client.latency.dropped` | counter | `client.drop_reason` | client samples dropped: `invalid` (no metric), `unknown_metric` (client newer than server), `out_of_range` (over 10 min) |
| Go runtime (`go.*`) | various | — | `contrib/instrumentation/runtime` |

`rtPollInbox` is a long poll (up to 55s), so its `foks.rpc.server.duration` measures wait time, not work. Filter it out of RPC latency views, and use `foks.rt.poll.duration` by `outcome` instead.

## Trace sampling

Each host's sampling lives in its own config, so it is set per environment. Staging keeps 10% of traces (`trace_sample_ratio : 0.1`) and every `RealTime.rtSend` (`trace_sample_methods : { "RealTime.rtSend" : 1.0 }`). Keeping everything ingested ~1.1 TB of spans a month at ~73 RPC/s, mostly background `kvCacheCheck`/`kvGet`/team loads, against 150 GB included per APM host.

Sampling is decided once per trace, at the root RPC span, and every child span follows that decision. `trace_sample_methods` overrides the default for individual RPCs. Unsampled traces cost almost nothing: their child and query spans are never created. Metrics are recorded for every call either way.

**At high traffic, sample down.** With ~1000 parked long-polls and 10 sends/s, each send wakes ~1000 `rtPollInbox` calls, and each woken client then syncs. That's ~20k traces/s and roughly 80k spans/s, which fills the span queue (dropped spans are not logged), costs real server CPU, and is expensive to ingest. For prod or a heavy benchmark, something like:

```jsonnet
telemetry +: {
    enabled : true, env : "prod",
    trace_sample_ratio : 0.01,
    trace_sample_methods : { "RealTime.rtSend" : 1.0, "RealTime.rtPollInbox" : 0 },
}
```

Override names are checked only for shape (`Protocol.method`) and range. A misspelled method name matches nothing and silently falls back to the default, so confirm in the APM service list that the override took effect. When sampled, Datadog's APM hit counts and latency pages undercount; use the `foks.rpc.server.*` metrics for rates and percentiles.

## Traces

- **One root span per RPC**, named `<Protocol>.<method>`. The snowpack wire format carries no trace context, so spans are not linked across services (for example `user` → `merkle_query`). Each service's traces stand alone.
- **Child spans:** `rt.<phase>`, `pg.<OP>` per query, and for each `RetryTx`:
  ```
  db.tx  <name>                      first BEGIN → final COMMIT
    db.tx.attempt  #0  result=retry   each try, with its queries
    db.tx.attempt  #1  result=committed
  db.tx.post_commit  <name>          success hook, a sibling of db.tx
  ```
  An attempt's `result` is `committed`, `retry`, `error`, or `exhausted` (a retryable failure on the last of 5 tries). Attempt spans cover only BEGIN through COMMIT; the backoff between attempts counts toward `db.tx` but not toward any attempt. `foks.db.tx.retries` counts retries actually performed (at most 4).
  `TxName` values become the `db.tx.name` label, so they must be fixed strings.
- **Expected answers are not span errors.** `KV_NOENT_ERROR` (kvGet: no such key) and `KV_STALE_CACHE_ERROR` (kvCacheCheck: cache is stale) answer the request rather than report a failure. Their spans carry `error.code` but no error status (`expectedRPCErrors` in `server/shared/rpc_instrument.go`). Before this they were ~50k error spans an hour, which Datadog's default `status:error` retention filter indexed in full. The `foks.rpc.server.*` metrics still count them as `outcome:error`, so filter by `error.code` when you want real failures.
- **Query spans only exist under a sampled parent.** Background loops record query metrics but produce no orphan spans.
- **`pg.acquire`** is a wait for a pooled connection (`db.type`) of at least 1 ms, or one that failed (`db.response.status_code`), under a sampled parent. A handler stalled on a full pool, or dialing a new connection, shows as this span, not as a gap between queries. Quick acquires of an idle connection, nearly all of them, get no span. `foks.db.pool.acquire.duration` records every acquire either way.
- **Step spans** (`Telemetry.Step`, `MetaContext.Step`) time the stages of a handler between its queries. Their names are `StepName` constants. A failed step carries `error.code` but no error status: the RPC span has that, and every error span is indexed. The same goes for a failed `pg.acquire`.
  ```
  TeamLoader.loadTeamChain                  (also inside User.sync, with sync.queued_ms)
    team_loader.init                        pg.acquire if the users pool made it wait
    team_loader.check_perms … load_key_boxes  one span per step, each with its queries
    team_loader.load_removal_key            only when requested; so is …
    team_loader.load_remote_view_tokens
    team_loader.load_hepks
    team_loader.load_merkle                 after the users connection is released
      merkle.mlookup  merkle.keys=N         the round trip to merkle_query
  TeamLoader.loadTeamMembershipChain
    team.check_token
    merkle.mlookup                          (user and generic chains too)
  ```
  The argument check, and loads the caller didn't ask for, run without a span.
  On `merkle_query`, `MerkleQuery.mLookup` (with `merkle.keys`) contains `merkle.lookup_paths` (`pg.acquire` if it waited, then one `pg.SELECT` per tree node) and `merkle.compress`.
  The services' traces are not linked, so compare them in aggregate. `merkle.mlookup` (on `foks-user`, and on `foks-reg`, which serves team loads too) minus `MerkleQuery.mLookup` on `foks-merkle_query` is the time queued on the caller's one shared backend connection, in transit, and encoding and decoding. Getting that connection (a dial and handshake on first use or after a disconnect) is outside the span.
- **`User.sync`** carries `sync.calls`, `sync.reply_bytes` (encoded answers kept) and `sync.too_big` (calls answered `TooBigError`). Each batched call that reaches its method's span carries `sync.queued_ms`: how long after the batch began it started. For the first 8 calls that is near zero (goroutine start-up); later calls wait for a slot to free up, in order. A call that started late can then be told from one that ran slowly. Entries the batch never started (it was cancelled, or its reply budget was spent) get no span; nor does a call of unknown type, which starts but fails before reaching one.
- **Span volume.** A sampled team load has about 11 step spans on top of its queries, so a sampled `User.sync` of 40 teams carries several hundred. Where `User.sync` is sampled above the default (staging has it at 1.0 since 2026-11-30), check APM ingest after deploying, and lower its rate once the investigation is done.

## Diagnosing the realtime send path

For one `RealTime.rtSend`, read the following together:

1. **`foks.rt.phase.duration` by `phase`.** `lock` is time waiting on the channel row's `FOR UPDATE`, so all sends to one channel run one at a time. `fanout` is the set-based `user_inbox`/`user_channels`/`push_outbox` writes. `wake` is post-commit hub wakes, which take one global lock per member.
   **Filter `wake` on `op:send`.** Every read mark, mute, ACL change and late-join reconcile also wakes pollers (usually 1–2 members). They far outnumber sends, so an unfiltered `wake` p95 describes them, not sends.
2. **`foks.rt.fanout.members{op:send}`** to see how fan-out cost scales with channel size. The other `op` values show wake load from non-send traffic, which contends for the same hub lock.
3. **`foks.db.pool.acquire.duration` and `foks.db.pool.empty_acquires`** for pool starvation.
4. **Deadlocks and failed sends:** `foks.db.query.errors{db.response.status_code:40P01}` and `foks.db.tx.duration{db.tx.name:realtime.SendMessage, outcome:error}`. `RetryTx2` deliberately doesn't retry deadlocks or other server errors; it retries only a COMMIT that never reached the server, so `foks.db.tx.retries` should stay near zero. Contention between sends shows up as `lock` time instead.
5. **`foks.db.tx.post_commit.duration{db.tx.name:realtime.SendMessage}`** for the wake cost outside the transaction.
6. **Datadog DBM → Query Metrics** for the `INSERT INTO user_inbox ... SELECT` fan-out statement: lock waits, rows and I/O. *DBM is temporarily off on staging to save cost (since 2026-11-17). Turn it back on for benchmark runs; see `scripts/deploy/datadog/docker-compose.datadog.yml`.*

## Dashboard

`docs/ops/datadog-dashboard.json` is a "FOKS server overview" dashboard. It has template variables for `env` (default `staging`) and `service`, and five sections:

- **Overview:** RPC rate and errors, messages sent, send latency, parked long-polls, oldest outbox push, and rate and connections per service.
- **RPCs:** busiest and slowest methods, worst-case latency, errors by method and code, and in-flight calls.
- **Realtime:** send phases, wake cost and members woken by `op`, poll outcomes, reconcile tiers, and the push outbox backlog.
- **Database:** slowest transactions, query latency, pool usage and waits, query errors by SQLSTATE, Postgres connection usage, and, from Database Monitoring, Postgres statements by total time (that widget is titled "TEMP DISABLED (cost)" while DBM is off).
- **Host and containers:** CPU and memory per container, host CPU and memory, Go heap per service, and ingested APM spans (the main cost driver).

`docs/ops/datadog-send-latency-dashboard.json` ("FOKS message send latency") focuses on one question: how long the server makes a user wait to send a message. It has three sections:

- **Sender:** p50/p95/p99 of `rtSend`, from the APM trace metric `trace.snowpack.server.request`, which covers every span and has percentiles, in seconds, so the dashboard multiplies by 1000. Also the slowest send, the send count and failures, and a list of the slowest send traces, each linking to its full trace.
- **Where the send time goes:** send phases, the send transaction, channel lock wait, recipients per send, fan-out cost per recipient, realtime pool waits, and realtime statements by time per call.
- **Recipients:** the server's share of delivery, which is the wake after commit plus the recipient's `rtGetChangedThreads` and `rtGetThreadRecents`. There's a pessimistic p95 estimate of the server time to deliver, the slowest fetch traces, listening pollers, and the push outbox for offline recipients. The trace lists show indexed spans, which Datadog keeps as a sample that favours slow and failed requests. Span search is case-sensitive, so they match `RealTime.rtSend` and not the lowercased `realtime.rtsend` that metric tags use.

It covers server time only, with no network, client or end-to-end time. Staging sends a few messages an hour, so use windows of a day or more.

**To import either dashboard:** in Datadog, open **Dashboards → New Dashboard**, then the gear menu → **Import dashboard JSON**, and paste the file. Importing into an existing dashboard replaces its widgets.

**Editing it:** the file is the source of truth. If you change the dashboard in the UI, export it (gear menu → **Export dashboard JSON**) and commit the result here. Keep the queries in step with the metric table above when metrics change. Two things trip up queries:

- **Counting calls.** Duration metrics are distributions, so the call rate is `count:foks.rpc.server.duration{…}.as_rate()`. `sum:` gives the summed milliseconds, not the number of calls.
- **Percentiles.** Latency widgets show avg and max, because percentile aggregations are off by default. To use p95/p99, enable percentiles in **Metrics → Summary** on `foks.rpc.server.duration`, `foks.db.tx.duration` and `foks.rt.phase.duration` (this adds custom-metric cost), then switch those widgets to `p95:`.
