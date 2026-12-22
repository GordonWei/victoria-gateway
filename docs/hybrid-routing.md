# Hybrid cloud routing

[← Back to the README](../README.md)

## Hybrid cloud routing: several log backends and escalation targets in one deployment

`log_source` and `cloud` each pick exactly one thing for the whole
deployment. That's fine when everything you watch lives in one place, but
it breaks down as soon as a cloud account is meant to be an extension of
the machine room rather than a separate world: an alert about an on-prem
host has its logs in Loki, an alert about a Lambda function has them in
CloudWatch, and only the latter makes sense to hand to AWS DevOps Agent,
which can see the AWS account and nothing else.

`hybrid_routes` routes each alert by its labels to a named log source and
a named escalation target:

```yaml
loki:
  endpoint: "http://loki:3100"   # default for any type-loki source below
  lookback_sec: 300              # still global, for every backend
  limit: 200

log_sources:
  onprem: {type: loki}
  site-b:
    type: loki
    loki: {endpoint: "http://loki-site-b:3100"}   # a second Loki, e.g. another site
  aws:
    type: cloudwatch
    cloudwatch: {region: us-east-1, log_group_names: ["/aws/lambda/checkout"]}
  gcp:
    type: gcp_logging
    gcp_logging: {project_id: my-project}

escalation_targets:
  default: {provider: gemini, model: gemini-2.5-flash}   # api_key via VICTORIA_GATEWAY_ESCALATION_DEFAULT_API_KEY
  aws:
    provider: aws-devops-agent
    aws_devops_agent: {user_id: "...", space_id: "..."}

hybrid_routes:
  - matchers: {cloud: aws}
    log_source: aws
    escalation: aws
  - matchers: {cloud: gcp}
    log_source: gcp
    escalation: default
  - matchers: {site: b}
    log_source: site-b
    escalation: default
  - default: true
    log_source: onprem
    escalation: default
```

How it's evaluated:

- Routes are checked in config order; the first route whose matchers all
  match the alert's labels wins. Matchers use the same glob syntax as
  maintenance windows and `notifications.routes` (`env: "prod-*"`).
- A `default: true` route is required and must be last — every alert needs
  somewhere to get its logs from.
- `escalation` may be left out of a route: alerts on it never escalate,
  and the local result is final. It may also be a list,
  `escalation: [aws, default]` — later targets are tried only when an
  earlier one fails (see **Fallbacks** below).
- Routes that share a log source or escalation target name share one
  client.
- Where the `cloud` label comes from is up to you — typically a static
  label on the Prometheus/CloudWatch-exporter scrape job or the
  Alertmanager route that forwards those alerts.

What stays global: `loki.lookback_sec`/`loki.limit`, `escalation.always_cloud`
(an alert on a route without an escalation target still can't escalate —
it's logged as `would escalate (...) but route "..." has no escalation
target`, and startup prints a warning when `always_cloud` is set and some
route has no target), `escalation.max_per_hour` (one budget shared by
every target), and the Jev judge. `analyzed_by` in results and RAG
records is still `local`/`cloud`; which target answered is in the
separate `escalated_to` field of notifications, the webhook JSON and the
tracker issue (not in RAG records — that would need a schema migration
for a value the issue already carries). Which route, log source and
escalation target an alert used is logged per alert (`routed via
hybrid_routes[0] → log source "aws", escalation "aws"`), and the startup
line lists every configured source and target.

**Routing labels are an attack surface.** Whoever can put labels on an
alert decides which log backend is queried and which escalation target
is called — and anyone who can reach `/webhook/alertmanager` can send an
alert with any labels they like. If a route sends alerts to a costly or
powerful target (AWS DevOps Agent starts a real investigation in your
AWS account), turn on `webhook_auth` so only Alertmanager can post, set
`escalation.max_per_hour` so a flood of crafted alerts can't run up an
unbounded bill, and prefer matching on labels your own scrape config or
Alertmanager route sets over labels an application can emit itself.
Matcher globs are checked at startup (an unterminated `[` class is an
error, not a route that silently never matches).

**Relationship to the single-backend config:** with `hybrid_routes` unset,
`log_source`/`cloud` work exactly as before — existing configs need no
change. `hybrid_routes` and the legacy `log_source` or `cloud` block can't
be set together; `Validate` rejects that instead of silently picking one,
so there's never a question of which one is actually in effect. It also
rejects routes that reference an undefined name, and `log_sources`/
`escalation_targets` entries no route uses (almost always a typo'd route
name that would otherwise fall through to the default route unnoticed).

Shared incident memory falls out of this for free: one deployment means
one RAG store, so an incident confirmed on an AWS alert is retrievable
context for the next on-prem alert that looks like it, and vice versa —
including AWS DevOps Agent's conclusions, which are captured like any
other escalation result.

### Which alert sources may use a target: `allowed_sources`

`webhook_auth` decides who can post at all, but once Grafana or a generic
source is enabled, whoever feeds that webhook also writes the labels the
routes match on. A tool that posts to `/webhook/generic/zabbix` can add
`cloud: aws` and land on the AWS DevOps Agent route. `allowed_sources` on
an escalation target says which webhooks an alert must have arrived on to
escalate there:

```yaml
escalation_targets:
  aws:
    provider: aws-devops-agent
    aws_devops_agent: {user_id: "...", space_id: "..."}
    allowed_sources: ["alertmanager"]
  default:
    provider: gemini
    model: gemini-2.5-flash
    # no allowed_sources: every source may escalate here

hybrid_routes:
  - matchers: {cloud: aws}
    log_source: aws
    escalation: [aws, default]
  - default: true
    log_source: onprem
    escalation: default
```

With this, an Alertmanager alert labeled `cloud: aws` escalates to `aws`;
the same alert from Grafana or a generic source skips `aws` and goes to
`default`. A source that no target in the route allows is analyzed
locally only, as on a route with no escalation.

- Source names are `alertmanager`, `grafana`, `generic:<name>` for each
  `alert_sources.generic` entry, and the built-in `cloudwatch`,
  `gcp-monitoring`, `azure-monitor`, `pagerduty` and `pagerduty-v3`; a
  source can only be listed when it's enabled. The source is the endpoint the alert
  arrived on, set by the gateway; nothing in the request body can change
  it.
- It applies everywhere a target gets picked: the local model asking to
  escalate, `escalation.always_cloud`, the Jev judge, the "local model
  unavailable" handover, and the Telegram ☁️ escalate button (which only
  offers the targets the alert's source may use, and isn't shown when
  there are none). On a cloud-only gateway (no `summarizer`), an alert
  whose source no target allows gets an error instead of an answer;
  startup warns about that combination.
- It works on the single-backend blocks too (`cloud`, `cloud_fallbacks`).
- Skipping a target doesn't use an `escalation.max_per_hour` slot. Each
  skip is logged (`from source "generic:zabbix" skips escalation
  target(s) aws (...): not in their allowed_sources`), counted in
  `victoria_gateway_escalation_source_denied_total{target}`, and recorded
  in the audit log as `escalation.source_denied`.
- Unset means every source, exactly as before. Config load fails on an
  unknown name (`escalation_targets.aws.allowed_sources: unknown alert
  source "cloudwatch" (this config receives alerts from "alertmanager",
  "generic:zabbix", "grafana")`), on `grafana` while
  `alert_sources.grafana` is off, on a `generic:<name>` that isn't
  defined, and on an empty list. Startup and `doctor` print each
  restriction.
- An alert re-run from `webhook_outbox` after a restart keeps its source.
  One queued by a version before this setting existed has none, and only
  gets targets without `allowed_sources`.
