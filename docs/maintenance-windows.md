# Maintenance windows

[← Back to the README](../README.md)

## Maintenance windows

For planned maintenance where you already know alerts will fire and don't
want to be paged (or don't want to waste LLM calls on expected noise), add
`maintenance_windows` to `config.yaml`:

```yaml
maintenance_windows:
  - name: "weekly-db-backup"
    schedule: "SAT 02:00-04:00"    # periodic: DOW HH:MM-HH:MM (see below)
    matchers:
      job: "postgres-backup"       # label name -> glob pattern
    action: "suppress"             # "suppress" or "mute"
    timezone: "Asia/Taipei"        # optional; see "Timezones" below

  - name: "one-off-migration"
    start: "2026-09-01T22:00:00Z"  # one-time: ISO8601, use this OR schedule
    end:   "2026-09-02T02:00:00Z"
    matchers:
      host: "db-primary"
    action: "mute"
```

Two actions, checked right after fingerprint dedup, before any Loki/LLM work
for a matching alert:

- **`suppress`** — skip entirely: no Loki query, no LLM call, no RAG
  capture, no Telegram push. Cheapest option; you get no record the alert
  fired at all.
- **`mute`** — still analyze and RAG-capture as usual, just skip the
  Telegram push. Use this when you still want the incident on record (e.g.
  synced to Gitea/GitHub for later reference) but don't want to be
  interrupted for something already expected.

`schedule` supports three periodic forms — `"SAT 02:00-04:00"` (every
Saturday), `"DAILY 04:00-04:30"` (every day), `"1st-SUN 03:00-06:00"` (only
the first Sunday of the month, or any `Nth-DOW` combination) — and a window
that crosses midnight (e.g. `"SAT 23:00-02:00"`) correctly stays scoped to
just the specified week for `Nth-DOW` schedules, not every occurrence of
that weekday. Exactly one of `schedule` or `start`+`end` must be set, never
both — `Validate()` rejects the config at startup otherwise. `matchers` must
be non-empty (refuses to accidentally match every alert) and each value
supports `*`/`?` wildcards as a normal string glob — including across `/`
(e.g. `"/api/*"` matches `/api/v1/checkout`), unlike Go's `filepath.Match`
which treats `/` as a path separator boundary.

### Timezones

By default, `schedule` times are evaluated in the process's local timezone
(`TZ` env var) — if the container's `TZ` isn't what you expect, a "every
Saturday 2am" window won't fire at 2am in the timezone you had in mind. Set
the optional per-window `timezone` field (an IANA zone name, e.g.
`"Asia/Taipei"`) to pin that window's schedule to a specific zone regardless
of what the process itself runs in — useful when the gateway runs in one
zone (say, a cloud region's UTC container) but the infrastructure the
window is really about "means" a different one. `timezone` only affects
`schedule`-based windows; a one-time `start`/`end` window is already an
absolute instant (RFC3339 carries its own offset) and ignores it. An
invalid zone name is rejected at config load / API validation time, same as
any other malformed window field.

### Hot-reloading windows: `GET`/`PUT /maintenance-windows`

Changing `maintenance_windows` normally means editing `config.yaml` and
restarting. `GET`/`PUT /maintenance-windows` let you inspect and replace the
whole window set at runtime — handy for a one-off "quiet this for the next
two hours" without a redeploy.

Gated by the same `webhook_auth` Basic Auth as `POST
/webhook/alertmanager`, when configured (unset means unauthenticated, same
as the webhook) — this endpoint can suppress or mute alert delivery, so
treat it as at least as sensitive.

```bash
# See what's currently in effect
curl -s http://localhost:8090/maintenance-windows | jq
# {"maintenance_windows":[{"name":"weekly-db-backup","schedule":"SAT 02:00-04:00", ...}]}

# Replace the whole set (not a merge — this is the complete new list)
curl -s -X PUT http://localhost:8090/maintenance-windows \
  -H "Content-Type: application/json" \
  -d '[
    {"name": "tonight-only", "start": "2026-09-06T22:00:00+08:00", "end": "2026-09-07T02:00:00+08:00",
     "matchers": {"host": "192.0.2.6"}, "action": "suppress"}
  ]'
# {"status":"ok","count":1}
```

The JSON body is an array of the same object shape as one
`maintenance_windows:` YAML entry (field names match: `name`, `schedule`,
`start`, `end`, `matchers`, `action`, `timezone`). `PUT` is all-or-nothing:
the whole array is validated and parsed before anything about the live
window set is touched, so an invalid submission (bad action, empty
matchers, unparseable schedule/timezone, ...) returns `400` with the
`config.Validate`-equivalent error message and leaves whatever was
previously in effect completely unchanged — never a partial replace.
Changes made this way don't touch `config.yaml` on disk; a process restart
reverts to whatever the file says, so a change you want to survive a
restart still needs to be written back to the file separately.
