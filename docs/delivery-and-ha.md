# Async delivery, graceful shutdown and HA

[← Back to the README](../README.md)

## Async webhook mode and graceful shutdown

`webhook_async: true` makes `POST /webhook/alertmanager` answer
`202 Accepted` (with `{"status":"accepted","accepted":N}`) right after
filtering/dedup and run the analyses in background goroutines. Recommended
whenever a real Alertmanager is the caller: its webhook timeout is far
shorter than a minutes-long cloud escalation, so in the default
synchronous mode every slow analysis makes Alertmanager time out and
redeliver (absorbed by dedup, but noisy and pointless). The default stays
synchronous because the full-results response body is handy for curl-based
testing.

On SIGTERM/SIGINT the server stops accepting requests and waits up to
`shutdown_grace_sec` (default 300s) for in-flight analyses — including
async background ones — to finish before exiting, so a redeploy doesn't
kill a half-done escalation, RAG capture, or issue filing. Pair it with
`stop_grace_period` on the compose service (see
`deploy/docker-compose.snippet.yml`), or Docker's default 10s SIGKILL
lands first and the drain never happens. If a `gcp-cloud-assist` or
`aws-devops-agent` target (in `cloud`, `cloud_fallbacks` or
`escalation_targets`) can wait longer for its investigation than
`shutdown_grace_sec`, the startup banner prints a warning naming it.

### Surviving a restart that runs past the grace period: `webhook_outbox`

In async mode Alertmanager already has its 202, so an analysis still
running when `shutdown_grace_sec` runs out used to be lost: nothing resends
it until `repeat_interval`. `webhook_outbox: true` closes that gap. Each
accepted alert is written to the RAG database (table `analysis_outbox`)
before the 202 goes out and deleted when its analysis finishes; at the next
start, whatever is left was cut short and is analyzed again, in the
background, after the listener is up.

```yaml
webhook_async: true
webhook_outbox: true   # needs webhook_async and rag.enabled
```

- The table is in `pkg/rag/schema.sql`. An existing database gets it by
  re-running that file (every statement is `IF NOT EXISTS`). Without the
  table the service still starts, logs how to add it, and runs with the
  outbox off; `doctor` reports it as a WARN.
- A re-run claims the alert's fingerprint, so Alertmanager redelivering the
  same alert at the same time is deduped, not analyzed twice.
- Given up on, and removed, at start: entries older than 6 hours (the alert
  has most likely resolved or been redelivered since), entries already
  re-run 3 times, and entries that can't be read.
- At most once is not promised: if the process stops after the
  notification went out but before the entry was deleted, the re-run sends
  it again.
- Writes are best effort. If the database is unreachable the alert is
  still analyzed, just without restart protection.
- `victoria_gateway_outbox_total{event}` counts `replayed`,
  `dropped_stale`, `dropped_attempts`, `dropped_corrupt` and
  `write_failed`; the metrics dashboard has a panel for it.

## Running more than one replica: `ha`

By default some of the gateway's state lives only in process memory, so
it has to run as exactly one process. `ha.enabled: true` moves that state
into the RAG Postgres database and elects one leader for the work only
one process may do, so two or more replicas can sit behind one Service
(or one load balancer) and a pod can be replaced without a gap.

```yaml
rag:
  enabled: true
  postgres_dsn: postgres://...   # ha uses the same database
ha:
  enabled: true
  # lease_sec: 15     # leader lease; failover takes at most about lease_sec + lease_sec/3
  # refresh_sec: 5    # how soon a PUT /maintenance-windows on one replica applies on the others
```

- Needs `rag.enabled` (validation refuses `ha` without it). The tables are
  in `pkg/rag/schema.sql`: an existing database gets them by re-running
  that file, which is safe (every statement is `IF NOT EXISTS`). Unlike
  `webhook_outbox`, a missing table stops startup with a message naming
  it: running several replicas with per-process state is exactly what
  `ha` is there to prevent.
- Without the `ha` block nothing changes: the state stays in memory and
  the gateway makes no extra database calls.

What each piece of state does with `ha` on:

| State | Without `ha` | With `ha` | Why |
|---|---|---|---|
| 10-minute duplicate-delivery filter (fingerprints) | memory | Postgres `ha_dedup` | Alertmanager's retry, or a second Alertmanager, can land on another replica. One `INSERT ... ON CONFLICT ... WHERE` decides who handles it, so the same alert is analyzed, escalated and notified once. A resolved alert clears it for all replicas. |
| `escalation.max_per_hour` | memory | Postgres `ha_rate_window` | One budget for all replicas, not one each. Check and increment are one statement. |
| Telegram buttons (nonces, single use, expiry, payload) | memory | Postgres `ha_buttons` | A button is sent by whichever replica analyzed the alert, but presses are read by the leader. The claim is one `UPDATE ... WHERE NOT used RETURNING`, so a double press is refused on any replica (verdict buttons are released again, so they can be changed). The escalation chain is rebuilt from the alert's labels on the replica handling the press. Buttons now survive a restart, until their TTL. |
| Slack buttons (same) | memory | Postgres `ha_buttons`, `scope` `slack` | Slack sends a press to whichever replica the load balancer picks, not the one that sent the message; the same single-use claim applies. |
| Telegram `getUpdates` long polling | every process | leader only | Two pollers on one bot get `409 Conflict` and steal each other's updates. A press delivered again after a leader change is refused by the nonce, except for the verdict buttons, which stay usable: there it applies the same verdict once more and can overwrite a change made in between. |
| Maintenance windows changed by `PUT /maintenance-windows` | memory | Postgres `ha_maintenance_windows`, re-read every `refresh_sec` | A PUT on one replica applies on all of them; `GET` reads the current set. If the database write fails the PUT answers 503 and changes nothing anywhere. A PUT survives a rolling restart as long as `config.yaml`'s `maintenance_windows` didn't change; a changed `config.yaml` wins, as it always has. |
| Unfinished async analyses (`webhook_outbox`) | re-run by the next start | re-run by the leader once their owner stops heartbeating | "Rows left at start" can't tell a crashed process from a live replica mid-analysis. Each row records its owner (`analysis_outbox.owner`); replicas heartbeat in `ha_replicas`, and the leader takes over (`FOR UPDATE SKIP LOCKED`) rows whose owner has been silent for `lease_sec`. |
| Cleanup of expired dedup claims, buttons, old replica rows | n/a | leader only, every minute | Housekeeping, so one replica is enough. |
| Local-model circuit breakers and health state | memory | memory, per replica | Each replica sees the backend for itself; the worst case is one trial call per replica after a cooldown. |
| `summarizer.max_concurrent` slots | memory | memory, per replica | It limits this process's calls. With N replicas the backend can get N × `max_concurrent`; divide it accordingly. |
| `/metrics` counters | memory | memory, per replica | Prometheus scrapes each pod and sums. |
| Graceful-shutdown drain (`inFlight`) | memory | memory, per replica | It is about this process's own goroutines. |
| Pending / confirmed incidents, audit log, tracker webhooks | Postgres | Postgres | Already shared; nothing to change. |
| `victoria-gateway sync` | cron | cron | A separate command, not a loop inside the server; run it from one place. |

Leader election is a lease row (`ha_leader`), not a Postgres advisory
lock. An advisory lock lives as long as the session that took it, and
Postgres only notices the session is gone when its TCP connection visibly
closes; after a network partition or a frozen node that can take as long
as the server's keepalive settings (hours by default), with nobody able to
take over. A lease is data with an expiry on the database's clock: the
leader renews it every `lease_sec/3`; when it stops, any replica takes it
once it has expired. The leader gives up on its own after failing to renew
for `lease_sec - lease_sec/3`, so it has stopped polling before anyone else
can start. A killed database session alone isn't a lost lease: the next
renewal reconnects. On SIGTERM the leader stops polling and expires the
lease at once, so the next leader takes over within a tick, while the
replica's heartbeat keeps going until its in-flight analyses have drained.

When the database can't be reached, alerts are not dropped: the dedup
filter and `max_per_hour` fall back to the replica's own in-memory state
(so duplicates across replicas, and up to replicas × `max_per_hour`
escalations, are possible until it's back), and
`victoria_gateway_ha_state_fallback_total{op}` counts every fallback.
`victoria_gateway_ha_leader` (1 on the leader) and
`victoria_gateway_ha_leader_changes_total` show the election; `doctor`
checks the tables and prints who holds the lease and which replicas are
heartbeating. See `deploy/k8s/README.md` for the Kubernetes settings.
