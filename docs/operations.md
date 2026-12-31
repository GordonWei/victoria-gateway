# Running and operating

[← Back to the README](../README.md)

## Running

```bash
go build -o victoria-gateway ./cmd/victoria-gateway/
VICTORIA_GATEWAY_CONFIG=./config.yaml ./victoria-gateway
```

Config path resolution: `--config <path>` flag, else `$VICTORIA_GATEWAY_CONFIG`,
else `/etc/victoria-gateway/config.yaml`. `--port <n>` overrides `listen_addr`
from the config file if you need to override it without editing the file.

```bash
./victoria-gateway --config ./config.yaml --port 9000
```

### Checking a deployment: `victoria-gateway doctor`

*(v1.14.0.)* `victoria-gateway doctor [--config path]` loads
and validates the config the server would use, then checks every
dependency it names and prints one line each (`OK`, `WARN`, `FAIL`,
`SKIP`), exiting 1 if anything failed:

| Check | What it does by default |
|---|---|
| Config | Loads and validates; each **Startup warnings** condition is a `WARN` |
| Log sources | Loki: `GET /ready`. CloudWatch / GCP Cloud Logging: `SKIP` unless `--probe-cloud-logs` (a one-minute read-only query) |
| Local models | `GET /v1/models` on the summarizer and each fallback |
| Postgres | Connects, checks for the `dup_of` migration and embedding-model drift (`WARN` if either is off) |
| Embedding | Embeds one fixed string, reports the dimension |
| Notifications | Telegram: `getMe` (no message sent). Slack (`type: slack`): `auth.test` (no message sent; scopes and channel membership are not checked). Webhook channels: `SKIP` (no side-effect-free probe). With `slack_actions` on, one line with the channels, the Interactivity Request URL to configure and the allowlist size (configuration only: nothing is sent to the endpoint), plus a `WARN` per Slack incoming-webhook channel, which gets no buttons |
| Tracker | Reads the Gitea/GitHub repository's metadata; never creates or edits an issue |
| Alertmanager | `GET /api/v2/status` (only with an `alertmanager:` block) |
| Cloud targets | `SKIP` unless `--probe-cloud`, which sends one tiny billed chat request per chat-style target. `aws-devops-agent` and `gcp-cloud-assist` are never probed: any request starts a billed investigation |

`--send-test` additionally pushes a message marked `[TEST]` to every
notification channel. `--timeout` (default 15s) bounds each check.
Without those three flags the command has no side effects, and its
output never contains a secret from the config: tokens, passwords,
API keys and DSNs are replaced with `****` even inside error messages
that quote a request URL. In a container:
`docker compose exec victoria-gateway victoria-gateway doctor`.

### Health and metrics endpoints

`GET /healthz` returns `200 ok` once the process is up — use it for a
container healthcheck or a quick "is this running" check. A container
healthcheck only tells the container runtime *on the same host* though —
if the whole host goes down, nothing local is left to notice. See
`deploy/external-healthcheck/` for a Kubernetes CronJob that checks
`/healthz` from a genuinely separate machine and pushes a Telegram alert
if it can't reach it: victoria-gateway watches other services for silent
failure, which makes it worth having something watch it back.

`GET /metrics` exposes counters in Prometheus text exposition format —
alerts processed/errored, dedup/resolved skips, webhook auth rejections,
escalation attempts/failures/rate-limits, RAG capture/search failures,
tracker issue-creation failures, per-channel notification pushes/failures
(`victoria_gateway_notify_push_total{channel=...}`) — plus duration
sum/count pairs (`victoria_gateway_analysis_duration_seconds_sum`/`_count`,
and the same for `loki_query`, `local_llm`, `cloud_llm`, `rag_search`)
so a dashboard can graph average latencies ("is the local model slower
today"). No external dependency for this (`pkg/metrics` is hand-rolled,
not `prometheus/client_golang`) — point a Prometheus scrape config at this
port's `/metrics` path if you want them collected.

A few families carry a label saying where the work went. The names
didn't change when the labels were added, so a query that sums over the
family (`sum(rate(victoria_gateway_escalations_total[1h]))`) gives the
same number it always did; until the first sample, each family shows one
unlabeled `0`.

| Metric | Label | Value in single-backend (non-hybrid) mode |
|---|---|---|
| `victoria_gateway_alerts_total`, `victoria_gateway_alerts_error_total` | `route` (`hybrid_routes[N]` or `default`) | `legacy` |
| `victoria_gateway_escalations_total`, `victoria_gateway_escalation_failures_total`, `victoria_gateway_escalation_rate_limited_total` | `target` (escalation target name) | provider, e.g. `bedrock`; a fallback is `bedrock (cloud_fallbacks[0])` |
| `victoria_gateway_escalation_no_target_total` | `route` | `legacy` |
| `victoria_gateway_escalation_source_denied_total` (a target skipped because the alert's source isn't in its `allowed_sources`) | `target` | as for `escalations_total` |
| `victoria_gateway_escalation_skipped_recently_confirmed_total` (an escalation skipped by `escalation.skip_if_recently_confirmed`) | `route` | `legacy` |
| `victoria_gateway_loki_query_duration_seconds_sum`/`_count` (every log backend, despite the name) | `log_source` (log source name) | the type: `loki`, `cloudwatch`, `gcp_logging`, `docker`, `elasticsearch`, `none` |
| `victoria_gateway_log_query_refused_total` (alert summarized without logs because its search term was refused) | `log_source` | as above |
| `victoria_gateway_cloud_llm_duration_seconds_sum`/`_count` | `target` | as for `escalations_total` |
| `victoria_gateway_local_llm_skipped_total` (local backend skipped without a chat call) | `backend` (`summarizer` or `summarizer.fallbacks[N]`), `reason` (`probe` or `breaker`) | same |
| `victoria_gateway_local_llm_breaker_open` (gauge, 1 = open) | `backend` | same; one series per backend with a breaker from startup, none if every breaker is off |
| `victoria_gateway_mitigation_plan_total` (mitigation plans requested alongside a successful escalation; only `aws-devops-agent` with `mitigation_plan: true` today) | `target`, `result` (`ok`, `none`, `error`) | as for `escalations_total` |
| `victoria_gateway_telegram_actions_total` (Telegram button presses, v1.14.0) | `action` (`ack`, `escalate`, `silence`, `judge_correct`, `judge_wrong`, `denied`), `result` (outcome, or the refusal reason for `denied`) | same |
| `victoria_gateway_slack_actions_total` (Slack button presses and refused requests to `/slack/interactions`) | `action` (`ack`, `escalate`, `silence`, `judge_correct`, `judge_wrong`, `denied`), `result` (outcome; for `denied` the reason: `wrong_channel`, `user_not_allowed`, `bad_signature`, `expired`, `already_used`, or request-level `request_signature`, `request_stale`, `request_too_large`, `bad_payload`) | same |
| `victoria_gateway_judgments` (gauge; captured analyses by human verdict, read from Postgres at each scrape, so with several replicas use `max`, not `sum`). Present only when [verdicts](incidents-ui.md#was-it-right-verdicts-and-quality) are on | `scope` (`local`, `escalated`, `unknown`), `verdict` (`correct`, `wrong`, `unlabeled`); missed escalations are `scope="local",verdict="wrong"` | same |

Label values are written with the text format's own escaping (only `\`,
`"` and newline), so a route, target or channel name comes back from a
scrape exactly as configured.

Or in a container — same image either way, two deployment shapes on top
of it depending on where the rest of your monitoring stack already runs:

**Docker Compose** — for a single host already running
Loki/Prometheus/Alertmanager in one `docker-compose.yml`, which is how
the reference deployment runs it:

```bash
docker build -t victoria-gateway:latest .
```

`deploy/docker-compose.snippet.yml` has the service block to add to an
existing docker-compose stack (same network as Loki/Prometheus/Alertmanager).
`deploy/alertmanager_receiver_example.md` covers wiring it into an existing
Alertmanager route as an additive second webhook target.

**Kubernetes** — for a cluster instead of a single host: `deploy/k8s/`
has a Deployment/Service/Secret (1 replica unless `ha.enabled` — see that
directory's README), a direct translation of the same
`config.yaml` shape, not a different way of configuring the service.

Either path uses the same binary, the same `config.yaml`, and every
feature above works identically regardless of which one runs it — pick
whichever matches where you already run things.

### JSON logs and OpenTelemetry tracing

Both are off by default; with neither set, the gateway prints and does
exactly what it did before.

`log_format: json` turns every log line into one JSON object:

```json
{"time":"2026-12-07T09:12:03.4+08:00","level":"INFO","component":"aiops","msg":"alert \"DiskFull\" escalated to cloud (...)"}
```

The gateway's lines start with a short lower-case prefix (`aiops:`,
`outbox:`, `slack actions:`, `shutdown:`); it becomes `component`, so a
log pipeline can filter on it. Lines without one keep the whole text in
`msg`. Every line is `INFO`: the gateway's log calls don't carry a level,
and guessing one from the words in a message would be wrong often enough
to mislead.

`tracing` exports one OpenTelemetry trace per alert over OTLP/HTTP:

```yaml
tracing:
  enabled: true
  endpoint: "http://otel-collector:4318"   # spans go to <endpoint>/v1/traces
  # service_name: victoria-gateway
  # sample_ratio: 1.0                      # fraction of alerts traced
```

Leave `endpoint` empty to use the standard
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `OTEL_EXPORTER_OTLP_ENDPOINT`
variables (else `http://localhost:4318`). Headers for a hosted backend
(an API key) go in `OTEL_EXPORTER_OTLP_HEADERS`, so no credential sits in
`config.yaml`. Anything that accepts OTLP/HTTP works: an OpenTelemetry
Collector, Jaeger, Grafana Tempo, or a hosted service.

Each trace has an `alert` span (attributes `alert.name`, `alert.source`,
`alert.status`, `alert.fingerprint`, `alert.host`, `vg.analyzed_by`,
`vg.escalated_to`; marked as an error when the analysis failed) and one
child span per step:

| Span | What it covers | Attributes |
|---|---|---|
| `logs.query` | the log source query (a second one if a container query found nothing and it fell back to the whole host) | `vg.route`, `logs.count`, `logs.host_fallback` |
| `metrics.attach` | `metrics_source` query | |
| `rag.retrieve` | similar-incident search | `rag.similar` |
| `llm.local` | the local model | `llm.escalate_requested` |
| `llm.escalation` | the escalation chain, fallbacks included | `vg.escalation.reason`, `vg.escalation.steps`, `vg.escalation.target` |
| `notify` | handing the result to the notification channels | |

Prompts, log lines and summaries are never put on spans. A collector
that's down doesn't stop or slow the gateway: spans are batched and
dropped if they can't be sent. `doctor` sends an empty OTLP export (no
spans) to the traces URL and reports whether the collector accepted it.


### Grafana dashboard

`deploy/grafana-dashboard.json` is a 3-panel dashboard over the `incidents`
table — Confirmed count, Pending count, and a sortable/filterable table of
every incident (alert, host, status, linked issue number, log excerpt,
summary, resolution, timestamps). Requires `rag.enabled` (it reads straight
from Postgres, not through victoria-gateway's own API) and a Grafana
Postgres datasource pointed at that same database.

Import it either through Grafana's UI (Dashboards → New → Import, paste the
file's contents or upload it) or by dropping it into a
[dashboard provisioning](https://grafana.com/docs/grafana/latest/administration/provisioning/#dashboards)
directory for GitOps-style setups. Either way, the datasource UID the
dashboard's panels reference (`victoria-gateway-postgres`) needs to match an
actual datasource in your Grafana — either name/configure your Postgres
datasource with that UID, or re-point each panel's datasource after
importing.

*(v1.14.0.)* `deploy/grafana-dashboard-metrics.json` is the
counterpart over `/metrics`, through a Prometheus datasource with UID
`victoria-gateway-prometheus` and a `job` variable defaulting to
`victoria-gateway`: running version and commit, up, alerts and errors by
route, escalations by target (ok, failed, rate limited, no target),
average durations (whole analysis, local and cloud model, log query, RAG
search), local model breaker state, notifications by channel, RAG and
tracker failures, skipped/refused deliveries, and Telegram button
presses.

`deploy/prometheus-rules.yaml` is a rule group for watching
victoria-gateway itself (load it with `rule_files:`; it assumes the
scrape job is named `victoria-gateway`):

| Alert | Fires when | Severity |
|---|---|---|
| `VictoriaGatewayDown` | the target hasn't answered a scrape for 5 minutes | critical |
| `VictoriaGatewayMetricsAbsent` | there is no `up` series for the job at all | warning |
| `VictoriaGatewayVersionChanged` | `build_info` shows a version it didn't show an hour ago | info |
| `VictoriaGatewayAnalysisErrors` | over 20% of alerts fail before a summary, for 15 minutes | warning |
| `VictoriaGatewayEscalationFailureRate` | over half of the cloud escalation calls in 30 minutes failed (at least 3) | warning |
| `VictoriaGatewayEscalationRateLimited` | `escalation.max_per_hour` stopped an escalation in the last hour | info |
| `VictoriaGatewayNotificationFailures` | any channel's push failed after retries in 15 minutes | critical |
| `VictoriaGatewayLocalLLMBreakerOpen` | a local backend's breaker stayed open for 10 minutes | warning |
| `VictoriaGatewayLocalLLMSlow` | the 30-minute average local model call is over twice the 7-day average | warning |
| `VictoriaGatewayLocalLLMQueueTimeouts` | an alert gave up waiting for a `summarizer.max_concurrent` slot in the last 30 minutes | warning |
| `VictoriaGatewayRAGFailures` | RAG capture or search failed, for 15 minutes | warning |
| `VictoriaGatewayTrackerFailures` | issue creation failed in the last hour | warning |
| `VictoriaGatewayTelegramButtonRefused` | a button press was refused as not allowed, wrong chat or bad signature | warning |

If your Alertmanager also feeds victoria-gateway, route
`VictoriaGatewayDown` to a receiver that doesn't depend on it. Local
model degradation is judged on call latency only: there is no
tokens-per-second metric yet. A test (`pkg/metrics/deploy_contract_test.go`)
checks that both files only use metric names `/metrics` really exposes
and that the rules file has the rule-file structure; it does not parse
PromQL, so run `promtool check rules deploy/prometheus-rules.yaml` where
promtool is installed.

### Starter alert rules for the services you monitor

`deploy/prometheus-rules.yaml` watches the gateway; `deploy/service-alert-rules.yaml`
is a starting point for the alerts the gateway is there to analyze. Each
rule already carries what the gateway needs: a `host` label derived from
`instance` with the port stripped (or `namespace`+`pod` on Kubernetes),
so the log search finds the right stream, and `summary`/`description`
annotations written as plain sentences, since those go into the prompt.

| Group | Needs | Alerts |
|---|---|---|
| `vg-service-hosts` | node_exporter | `HostDown`, `HostHighCPU`, `HostMemoryPressure`, `HostOOMKill`, `HostDiskAlmostFull`, `HostDiskWillFillIn24h` |
| `vg-service-containers` | cAdvisor | `ContainerRestarting` |
| `vg-service-kubernetes` | kube-state-metrics | `PodCrashLooping`, `PodNotReady`, `DeploymentReplicasMissing` |
| `vg-service-http` | `http_requests_total`, `http_request_duration_seconds` | `ServiceHighErrorRate`, `ServiceHighLatency` |

Delete the groups for exporters you don't run, and check that the `host`
value matches the `host` label your log shipper sets; if your logs use
another label, change the `label_replace` in each rule. For services
without metrics, `deploy/service-alert-rules.loki.yaml` has two Loki
ruler rules (`ErrorLogBurst`, `OutOfMemoryInLogs`). Thresholds are
conservative starting points, not tuned values. `promtool check rules
deploy/service-alert-rules.yaml` passes, and a test checks that every rule
has both annotations and a label the gateway can search logs by.
