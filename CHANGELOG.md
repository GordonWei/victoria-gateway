# Changelog

[← Back to the README](README.md)

## Unreleased

- Release binaries and the container image are now built with Go 1.27.5
  (was 1.26.12); CI uses golangci-lint v2.16.0. `go.mod` still requires
  Go 1.26.

## v1.27.0

Released 2026-12-31.
Rollback: retag the previous image (`v1.26.5`) as latest; it ignores the new
table. **Check before upgrading:** an unknown or misspelt key in
`config.yaml` is now a startup error.


- **Log lines sent to the model**: error lines no longer take every place.
  A quarter of the limit is held for other lines, so a flood of one error
  can't push out the warning that explains it. When `loki.limit` is above
  the 80-line prompt cap, the 80 are now chosen the same way instead of
  taking the end of the list.
- Local quickstart: runs the published image instead of building one
  (`docker-compose.build.yml` builds from source), splits the demo into two
  services, and documents what the small model gets wrong when one log holds
  two unrelated faults. Disk figure corrected to about 15 GB.
- The `doctor`/startup warning about an unauthenticated alert webhook no
  longer says the escalation calls are necessarily paid.
- **Verdicts**: mark an analysis right or wrong on `/pending/{id}` or
  `/incidents/{id}`; `GET /quality` shows accuracy and missed escalations,
  and `/metrics` gains `victoria_gateway_judgments`. See
  [Was it right?](docs/incidents-ui.md#was-it-right-verdicts-and-quality).
  Upgrading: re-run `pkg/rag/schema.sql` (adds `incident_judgments`); without
  it everything else works as before.
- **Verdict buttons** on Telegram and Slack notifications (with
  `telegram_actions` / `slack_actions` on): mark the analysis right or
  wrong without opening the web page, and change it by pressing the other
  one. Shown only when the analysis was captured and `incident_judgments`
  exists. See [Verdict buttons](docs/notifications.md#verdict-buttons).
- **Security**: a failed Telegram or webhook delivery no longer logs the
  request URL, which carries the bot token or the webhook secret. If your logs
  are shipped or shared, rotate those credentials.
- **Security**: with `ha` on, a stored "escalate now" button now honours
  `allowed_sources`.
- **Security**: unknown `config.yaml` keys are rejected instead of ignored, so
  a misspelt `webui_auth` or `webhook_auth` can no longer leave an endpoint
  open.
- **Fix**: a log excerpt cut inside a multi-byte character no longer loses the
  incident.
- **Fix**: `doctor` warns when `incident_judgments` is missing.

## v1.26.5

Released 2026-12-31.
Rollback: retag the previous image (`v1.26.4`) as latest. No behaviour or
config change.

- Dependencies: MCP Go SDK v1.9.1, pgx v5.14.1, AWS SDK for Go v1.51.2
  (CloudWatch Logs v1.96.1), `golang.org/x/oauth2` v0.38.0.
- Image: Alpine 3.25, base images pinned by digest.
- CI: GitHub Actions pinned by commit SHA with least-privilege permissions,
  CodeQL, OpenSSF Scorecard and Dependabot added.

## v1.26.4

Released 2026-12-31.
Rollback: retag the previous image (`v1.26.3`) as latest. No behaviour or
config change.

- Security: built with Go 1.26.12 and `golang.org/x/net` v0.64.0, which fix
  six advisories that `govulncheck` reported as reachable in v1.26.3
  (GO-2026-6859, 7037, 7039, 7049, 7051, 7052).
- Added [`SECURITY.md`](SECURITY.md): how to report a vulnerability
  privately, which versions are supported, and which defaults to change
  before exposing the gateway.

## v1.26.3

Released 2026-12-22.
Rollback: retag the previous image (`v1.26.2`) as latest. Text only; tool
names, parameters and behaviour are unchanged from v1.26.2.

- MCP tool and parameter descriptions now say what the code actually does,
  so an agent can pick the right tool without trial calls: when to use
  each of `search_incidents`, `get_incident` and `list_pending` instead of
  the other two, where an `id` comes from and what an unknown one returns,
  that `alert_name`/`host` are case-insensitive substrings combined with
  AND, the defaults and caps for `top_k`/`limit` (no pagination), and that
  the server is read-only by design: incidents are confirmed in the web UI
  (`/pending`), with `note`, or by closing the linked tracker issue.

## v1.26.2

Released 2026-12-22.
Rollback: retag the previous image (`v1.26.1`) as latest. Nothing changes
unless you pass the new flag.

- `victoria-gateway mcp --no-store` (or `VICTORIA_GATEWAY_MCP_NO_STORE=1`)
  serves the read-only MCP tools on stdio with no config and no database,
  so registries and inspectors can read the tool schema. Every tool call
  is refused with a message that says why. stdio only; without the flag a
  missing config or store still fails at startup, as before.

## v1.26.1

Released 2026-12-22.
Rollback: retag the previous image (`v1.26.0`) as latest. Behaviour and
config are unchanged from v1.26.0.

- The A2A agent (`victoria-gateway a2a`) is no longer marked
  experimental. Docs, the agent card description and the startup line
  drop the label; behaviour and config are unchanged.
- Release tags now publish a multi-arch image (amd64, arm64) to
  `ghcr.io/gordonwei/victoria-gateway`. The image carries the
  `io.modelcontextprotocol.server.name` label, and `server.json` describes
  the read-only MCP server for the official MCP Registry.

## v1.26.0

Released 2026-12-21.

- **Experimental:** `victoria-gateway a2a`, an A2A agent with two skills,
  `triage_alert` and `search_incidents` (with RAG). Off by default,
  bearer-token callers with per-skill access, namespace/host allowlists
  (empty refuses everything), masked error-line excerpt (off by default,
  at most 2,000 characters), cloud escalation only when allowed and only
  when the local model asks, per-caller rate limit, audit to Postgres or
  stdout, A2A 1.0 and 0.3 method names on one URL. See
  [docs/a2a.md](docs/a2a.md). The interface may change.
- New alert source id `a2a` for `allowed_sources`, present when
  `a2a.enabled`.
- The webhook's log lookup moved into a shared function the A2A path
  also uses; webhook behavior is unchanged.

Rollback: retag the previous image (`v1.25.1`) as latest. With `a2a`
left out of the config (the default), v1.26.0 behaves like v1.25.1.

## v1.25.1

Released 2026-12-17.

- New `judge.always_escalate_alerts`: alertnames that escalate no matter
  what probability the judge returns. Left out, it defaults to
  `SSLCertExpiringSoon`, the one alert Nemotron 3.5 Decision clearly
  missed in our comparison (0.19 against Jev's 0.90). `[]` turns it off.
  The judge still runs and its probability is kept in the reason, so the
  miss stays visible.
- The judge call's deadline now follows `judge.timeout_sec`. It was a
  fixed 8 seconds, which cut off a slower self-hosted judge set to 30:
  a long summary on Nemotron takes about 9 seconds, timed out, and
  quietly fell back to "no extra escalation".

Rollback: retag the previous image (`v1.25.0`) as latest. To keep v1.25.1
but drop the new list, set `always_escalate_alerts: []`.

## v1.25.0

Released 2026-12-17.

- The judge no longer has to be TypeSafe's hosted Jev. `judge.endpoint`
  points it at any server that speaks System One (`POST /v1/systemone`),
  such as NVIDIA Nemotron 3.5 Decision under llama.cpp, vLLM or SGLang.
  New `judge.model` and `judge.timeout_sec` go with it.
- With `judge.api_key` empty, no `Authorization` header is sent, so a
  self-hosted judge needs no key and the summary stays on your network.
- `cmd/judge-eval` takes `--endpoint`, `--model` and `--timeout`, so you
  can run both judges over the same past incidents.
- A different model means a different probability scale. Nemotron gave
  us lower numbers than Jev; we re-calibrated to 0.20. Don't reuse Jev's
  threshold, run `judge-eval` first. See **Jev / TypeSafe AI escalation
  judge**.

Rollback: retag the previous image (`v1.24.0`) as latest. Without
`judge.endpoint` set, v1.25.0 behaves exactly like v1.24.0.

## v1.24.0

Released 2026-12-08.

- `vg_lookback` alert annotation: one rule can widen (or narrow) the log
  window before `startsAt` without changing `loki.lookback_sec` for
  everything. Meant for rules that count over a range and wait a `for:`
  period, which fire long after the first bad line.
- Error lines first: VG fetches up to 5 × `limit` lines in the window and
  keeps the error-looking ones ahead of newer info lines, so a busy pod's
  errors reach the model. Applies to every log backend; the `logs.query`
  span has a new `logs.error_lines` attribute.
- Behaviour change: when a window holds more than `limit` lines, the
  model now sees error lines plus the newest others instead of just the
  newest `limit`. See **Log window and error lines first**.

## v1.23.0

Released 2026-12-07. Everything here is off until you configure it;
existing configs behave as before. Re-run `pkg/rag/schema.sql` only
before turning `ha` on.

- `allowed_sources` on a cloud or escalation target: only alerts from the
  listed sources (`alertmanager`, `grafana`, `generic:<name>`, and the new
  cloud sources below) may escalate to it; others go to the next target in
  the chain or stay local. See **Which alert sources may use a target**.
- `escalation.skip_if_recently_confirmed`: an alert whose alertname and
  host a person confirmed within the last N hours stays on the local
  model, and the notification says why. The escalate button still works.
  Needs `rag`. See **Not re-escalating something already confirmed**.
- Slack: a `type: slack` notification channel (bot token,
  `chat.postMessage`) and `slack_actions`, the same Confirm / Escalate /
  Silence buttons Telegram has, with Slack's request signature checked,
  an allow-list of user IDs, and single-use buttons. See **Action buttons
  on Slack notifications**.
- New alert sources: AWS CloudWatch via SNS (signature verified, topic
  allow-list required), Google Cloud Monitoring, Azure Monitor (common
  alert schema), PagerDuty Events API v2 and Webhooks v3 (HMAC verified).
  See **Cloud and SaaS alert sources**.
- `ha: {enabled: true}`: two or more replicas share the RAG Postgres. The
  duplicate filter, `escalation.max_per_hour`, Telegram and Slack buttons
  and runtime maintenance-window changes are shared, and a leader lease
  picks the one replica that polls Telegram and re-runs a dead replica's
  unfinished analyses. New metrics `victoria_gateway_ha_*`; `doctor` shows
  the leader and live replicas. See **Running more than one replica**.
- `log_format: json` and `tracing` (OpenTelemetry over OTLP/HTTP, one
  trace per alert, no prompt or log text on spans). `doctor` checks the
  collector. See **JSON logs and OpenTelemetry tracing**.

Tested with two real replicas on one Postgres, a real Jaeger, and fake
model, Slack and cloud-source endpoints built from each vendor's
documented payloads; not yet against real Slack, AWS, GCP, Azure or
PagerDuty accounts.

## v1.22.0

Released 2026-12-07. Three new `log_source` types, so Loki is no longer
the only way to run without a cloud log service. Existing configs are
unchanged.

- `docker`: reads container logs straight from the Docker Engine API (the
  socket, or better a read-only socket proxy), for a single box or a
  Compose setup with no log store.
- `elasticsearch`: searches Elasticsearch or OpenSearch, ECS field names
  by default and configurable for other shippers; API key or basic auth.
- `none`: no log search at all; the analysis uses the alert and
  `metrics_source`.
- `doctor` probes both new backends on every run.
- When there are no logs, the prompt now says no logs are available
  (rather than that none were found), since with `none` nothing was
  searched.

See **Log source**.

## v1.21.0

Released 2026-12-07. Off unless you turn it on (an existing database
needs `pkg/rag/schema.sql` re-run before `webhook_outbox`):

- `webhook_outbox`: async analyses a restart cuts short are run again at
  the next start instead of being lost. See **Surviving a restart that runs
  past the grace period**.
- `metrics_source.prometheus.compare_offset`: shows each series next to
  the same window a week (or any offset) earlier, so a recurring peak
  reads as one. See **Attaching the metric to the analysis**.
- `cmd/rag-eval`: measures RAG retrieval (recall@K, leave-one-out over
  Confirmed records) and refuses to report a number when stored vectors
  come from another embedding model. See **Measuring retrieval**.

## v1.20.0

Released 2026-12-06. Both changes are off or unchanged unless you use them:

- `webui_trusted_proxy`: when the web pages sit behind a sign-in proxy
  (oauth2-proxy and the like), the identity it passes on
  (`X-Forwarded-Email`, then `X-Forwarded-User`) becomes the audit actor,
  but only for requests that come from the configured `cidrs`. The same
  header from anywhere else is ignored. `doctor` then reports the web UI
  as guarded by the proxy instead of warning that `webui_auth` is not set.
  See **SSO in front of the web UI with oauth2-proxy**.
- Host alerts that carry a `container` label (Docker hosts) now search
  that container's logs (`{host="...",container="..."}` on Loki) instead of
  the whole host. If that finds nothing, for instance because the alert
  and the log stream name the container differently, the host-wide search
  runs as before. The alert is still shown and grouped under the host, and
  CloudWatch and Cloud Logging searches are unchanged.

## v1.19.0

Released 2026-12-06. One config value added; nothing changes unless you set it.

- `summary_language: "zh-CN"`: Simplified Chinese, with a prompt written in
  mainland technical terms rather than converted from zh-TW.
- `summary_language` now also sets the language of the fixed text around
  the summary: notifications (Telegram, webhook `.Text`), Telegram buttons
  and their replies, the tracker issue body, the RAG block in the prompt,
  and the `/pending`, `/incidents` and `/audit` pages. In `en` mode these
  were still Chinese before.
- zh-TW (the default) is unchanged byte for byte; a golden test rendered
  from v1.18.0 pins it.
- `doctor` lists the language, and the startup banner prints it when set.
- Docs: **SSO in front of the web UI with oauth2-proxy**, a way to put the
  pages behind Keycloak or another OIDC provider without code changes.

## v1.18.0

Released 2026-12-06. Three additions, all off or unchanged by default:

- `summarizer.max_concurrent` (and `queue_timeout_sec`) caps how many
  alerts call the local model at once; the rest wait their turn instead
  of all timing out together and tripping the breaker. Default 0 keeps
  the old unlimited behavior. See **Limiting concurrent calls to the
  local model**.
- `metrics_source.prometheus` attaches the values behind a Prometheus
  alert (its own expression, re-run around the alert) or Grafana's
  evaluated values to the prompt. Unset keeps the logs-only prompt. See
  **Attaching the metric to the analysis**.
- `deploy/service-alert-rules.yaml` and `deploy/service-alert-rules.loki.yaml`:
  starter alert rules for the hosts, containers, Kubernetes workloads
  and HTTP services you monitor, labeled the way the gateway searches
  logs. See **Starter alert rules for the services you monitor**.

New metrics: `victoria_gateway_local_llm_queued`,
`victoria_gateway_local_llm_queue_timeout_total`,
`victoria_gateway_metrics_context_total`; new self-monitoring rule
`VictoriaGatewayLocalLLMQueueTimeouts`; two dashboard panels.

## v1.17.3

Released 2026-12-06. Chat webhook body templates gain two functions:
`slack` escapes `&`, `<` and `>` for Slack's mrkdwn, and `truncate N`
cuts text to at most N bytes on a UTF-8 boundary and marks the cut, so
a long analysis no longer breaks a Teams or Slack message size limit.
The Slack and Teams examples now use them. Existing templates are
unaffected.

## v1.17.2

Released 2026-12-02. Newer Claude models (for example `claude-haiku-5-5`)
reject the `temperature` parameter with a 400. The `anthropic` and
`bedrock` cloud providers now retry such a request once without
`temperature` and remember that for the model, so switching to a newer
model needs no config change. Other 400 errors are not retried.

## v1.17.1

Released 2026-11-11. Cloud-only error and log messages no longer repeat
"no local summarizer"; behavior is unchanged.

## v1.17.0

Released 2026-11-11. A behavior change for `always_cloud`, and one new mode.

- `escalation.always_cloud` alerts go to the cloud first. The local model
  used to run before every escalation, so these alerts waited for an
  answer that was going to be replaced anyway. Now it only runs when the
  cloud can't be called (`max_per_hour` used up) or fails, and its answer
  is final. Other alerts are unchanged: local first, escalate if asked.
- Cloud-only: leave out `summarizer` and every alert goes to the cloud
  model. A failed or rate-limited call becomes the alert's error, since
  there's no local answer to fall back to; `doctor` and the startup
  banner warn about that. See "Cloud-only" under "Triage".

## v1.16.0

Released 2026-11-10. One config option; nothing changes unless you set it.

- `summary_language` (`zh-TW` default, or `en`) picks the language of the
  AI summary, for the local summarizer and cloud escalations alike. It
  swaps the whole prompt, not just one line; leaving it unset keeps the
  existing zh-TW prompt byte for byte. Unsupported values fail config
  validation. See "Summary language".

## v1.15.0

Released 2026-11-01. New alert inputs and one batch-confirm fix; the
Alertmanager path is unchanged.

- Two more alert endpoints, both off unless configured (an unconfigured
  gateway answers them with `404`). Each converts its payload into the
  same alerts `/webhook/alertmanager` produces, so dedup, log lookup,
  routing, RAG and notifications behave identically:
  - `POST /webhook/grafana` takes the Grafana Alerting webhook contact
    point payload. Labels, annotations, status, start time and fingerprint
    carry over; Grafana's extra fields (query values, dashboard, panel,
    silence and image URLs) become `grafana_*` annotations.
  - `POST /webhook/generic/{name}` takes any JSON body, mapped field by
    field in `alert_sources.generic` (dot paths, `status_map`, start time
    formats, static labels). A body that doesn't match the mapping gets
    `400` with the reason instead of reaching log lookup with an empty
    host. Fingerprints are prefixed with the source name
    (`generic:<name>:<id>`), so two senders that both number events from 1
    never dedup each other.
- Both new endpoints use the same `webhook_auth` as `/webhook/alertmanager`.
  See [Alert sources other than Alertmanager](docs/alert-intake.md#alert-sources-other-than-alertmanager).
- Batch-confirming pending incidents on `/pending` now closes the linked
  tracker issues for every row it actually confirmed, the same way the
  single-record confirm already did. Rows another confirm handled first are
  left alone, so their issues are not closed with the wrong resolution.

## v1.14.1

Released 2026-10-22. A security rebuild with no behavior changes:

- Release binaries and the container image are built with Go 1.26.10,
  whose `crypto/x509` rejects certificate chains through the eight
  compromised eMudhra intermediates (CVE-2026-111943). Go 1.25 is out of
  support and does not get this fix; `go.mod` keeps `go 1.25.0` and adds
  `toolchain go1.26.10`, so source builds switch to the fixed toolchain
  by default.
- `golang.org/x/text` v0.41.0 (GO-2026-5970, GO-2026-6629, both
  reachable through the Postgres connection used by RAG) and
  `golang.org/x/sys` v0.44.0 (GO-2026-5024, Windows only, not called).
  `govulncheck ./...` reports no vulnerabilities.
- The runtime image moves from Alpine 3.20, which is past end of life,
  to 3.23.

## v1.14.0

Released 2026-10-05. Everything below keeps existing behavior
unless you opt in:

- `victoria-gateway doctor` and `victoria-gateway version` subcommands.
- `victoria_gateway_build_info{version,commit}` and `VERSION`/`COMMIT`
  Docker build args (**Build version**).
- Optional `metrics_listen_addr` and `metrics_auth` (**Securing `/metrics`**).
- Startup warnings for risky default-open combinations (**Startup warnings**).
- The prompt fences alert and log text as data, not instructions
  (changes the prompt text sent to models; see **Triage**).
- `rag.mask_log_excerpt` also catches credentials with no `key=` in
  front (**What data this stores, and where it goes**).
- A leak check for tracked files in CI and as an optional pre-commit
  hook (`CONTRIBUTING.md`).
- Telegram action buttons (acknowledge, escalate now, silence up to two
  hours) via `getUpdates` long polling, off unless
  `telegram_actions.enabled: true` (**Action buttons on Telegram
  notifications**).
- `victoria-gateway mcp`: read-only MCP tools over the RAG store, off
  unless `mcp.enabled: true`, stdio by default, HTTP only with a bearer
  token (**Read-only MCP server for agents**).
- `deploy/grafana-dashboard-metrics.json` (a dashboard over `/metrics`)
  and `deploy/prometheus-rules.yaml` (alerts for victoria-gateway itself),
  plus `victoria_gateway_telegram_actions_total` (**Grafana dashboard**).

Security notes for the two new ways in (both off by default):

- The MCP server is a new path for stored incident text to leave the
  process. It is read-only, masks credentials on the way out whatever
  `rag.mask_log_excerpt` says, caps result count and size, audits every
  call, and on HTTP requires a bearer token; it has no TLS of its own.
  An agent using it can read anything the tools return, and labelling
  results as untrusted data lowers, but can't remove, the risk of a
  stored text steering that agent.
- The Telegram buttons can spend money (escalate) and hide alerts
  (silence). Only allowlisted user ids in the configured chat can use
  them, each button works once and expires, callback data is
  HMAC-signed and carries no action or target, escalation goes through
  `escalation.max_per_hour`, a silence lasts at most two hours, and
  every press, refused or not, is audited. Keep `hmac_secret` and the
  bot token out of the config file (environment variables), and set
  `escalation.max_per_hour`.
