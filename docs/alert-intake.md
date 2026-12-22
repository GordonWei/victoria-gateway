# Alert intake: payloads, sources and what an alert is about

[← Back to the README](../README.md)

Alertmanager only checks a webhook's HTTP status code — it never reads the
response body. So the notification push is the only place the LLM's answer
actually reaches anyone; without it, the summary would be computed and then
silently discarded.

`summarize` uses whatever the local LLM produces on its own, plus — when RAG
is enabled — similar past incidents added to the prompt as context.

`POST /webhook/alertmanager` accepts Alertmanager's standard webhook payload
(one or more alerts). Each alert must carry either a `host`/`instance` label
or a `namespace`+`pod` pair — see **Identifying what an alert is about**,
below, for why there are two and how the right one is picked. Alerts with
neither are reported back as an error entry rather than failing the whole
request. `resolved` deliveries are never analyzed — they just clear the
dedup entry for that fingerprint so a genuinely new firing of the same
alert isn't mistaken for a duplicate.

### Alert sources other than Alertmanager

More endpoints can be turned on under `alert_sources`. Each converts
its payload into the same alerts `/webhook/alertmanager` produces, so
everything after that (dedup, log lookup, routing, RAG, notifications) is
identical. None is registered unless configured — an unconfigured
gateway answers these paths with `404`.

| Endpoint | Sender | Enable with |
|---|---|---|
| `POST /webhook/alertmanager` | Prometheus Alertmanager (always on) | — |
| `POST /webhook/grafana` | Grafana Alerting webhook contact point | `alert_sources.grafana.enabled: true` |
| `POST /webhook/generic/{name}` | Anything that POSTs JSON (Zabbix, Datadog, in-house tools) | one `alert_sources.generic` entry per sender |
| `POST /webhook/cloudwatch` | AWS CloudWatch alarms via an SNS HTTPS subscription | `alert_sources.cloudwatch` (see [below](#cloud-and-saas-alert-sources)) |
| `POST /webhook/gcp-monitoring` | Google Cloud Monitoring webhook notification channel | `alert_sources.gcp_monitoring.enabled: true` |
| `POST /webhook/azure-monitor` | Azure Monitor action group webhook (common alert schema) | `alert_sources.azure_monitor.enabled: true` |
| `POST /webhook/pagerduty` | Anything that sends PagerDuty Events API v2 events | `alert_sources.pagerduty.enabled: true` |
| `POST /webhook/pagerduty/v3` | PagerDuty's own Webhooks v3 (incident events) | `alert_sources.pagerduty.webhooks_v3` |

```yaml
alert_sources:
  grafana:
    enabled: true
  generic:
    - name: zabbix                   # -> POST /webhook/generic/zabbix
      alerts_path: ""                # empty: the body is one alert; "$.alerts": an array
      fields:
        alertname: trigger.name      # required
        status: event.status         # optional; unset = always firing
        starts_at: event.time        # optional; unset = when the webhook arrived
        fingerprint: event.id        # optional; unset = hash of the labels.
                                     # Either way the source name is prefixed
                                     # (generic:zabbix:48213), so the same id
                                     # from two senders is never deduped together
      status_map: {PROBLEM: firing, OK: resolved}
      starts_at_format: "2006.01.02 15:04:05"   # rfc3339 (default), unix, unix_ms, or a Go layout
      labels:
        host: host.name              # map host, or namespace + pod, so logs can be found
        severity: trigger.severity
      annotations:
        summary: trigger.description
      static_labels: {source: zabbix}
```

Paths walk the JSON with dots, an optional leading `$.`, and numbers for
array indexes (`tags.0.value`).

**Grafana**: in Grafana, add a contact point of type *Webhook* with URL
`http://<gateway>:8090/webhook/grafana` and, if `webhook_auth` is set, the
same username and password under *HTTP Basic Authentication*. Keep the
HTTP method on POST (PUT gets `405`) and leave *Custom Payload* off — a
custom template is no longer this format and gets `400`. Labels,
annotations, status, start time and fingerprint carry over unchanged.
Grafana's extra per-alert fields become annotations: `grafana_values`
(the query values, e.g. `B=44.2394, C=1`), `grafana_dashboard_url`,
`grafana_panel_url`, `grafana_silence_url`, `grafana_image_url`. As with
Alertmanager, the alert rule needs a `host`/`instance` label (or
`namespace`+`pod`) for logs to be found; an alert without one comes back as
an error entry.

**Generic**: stricter than the other two. If any alert in the body has no
alertname, a status value that isn't in `status_map`, a start time that
doesn't parse, nothing at a configured `fingerprint` path, or no `host`/`instance`/`namespace`+`pod` label after
mapping, the whole request gets `400` with the reason, and the gateway
logs it. A mapping that doesn't match what the sender actually posts is
a configuration error, and failing loudly beats sending an empty host to
log lookup.

Whoever feeds a Grafana or generic webhook also writes the labels that
pick a hybrid route, and with it an escalation target. To keep those
sources off a costly target, see **Which alert sources may use a target:
`allowed_sources`**.

#### Cloud and SaaS alert sources

Four built-in sources for hosted monitoring. Their payloads have a fixed
shape, so nothing has to be mapped for them to work, and each is off
until enabled. What they share:

- **Same pipeline.** `webhook_auth`, the 4 MiB body limit, dedup, routes,
  maintenance windows, notifications and metrics behave exactly as for
  `/webhook/alertmanager`. Each source has an identifier
  (`cloudwatch`, `gcp-monitoring`, `azure-monitor`, `pagerduty`,
  `pagerduty-v3`) that appears in the gateway's log lines and prefixes
  every fingerprint (`cloudwatch:<alarm ARN>`), so retries dedup and an
  id from one source never collides with another's.
- **Resolved clears.** The provider's "resolved" notice carries the same
  fingerprint as the firing one, so it clears the dedup entry, exactly
  like an Alertmanager `resolved`.
- **Missing identity is accepted, not refused** (except PagerDuty Events
  v2, below). When no host or `namespace`+`pod` can be derived (a
  CloudWatch composite alarm, a GCP policy on a `global` resource), the
  alert still goes through and comes back as an error entry that reaches
  your notification channels, the same as an Alertmanager alert without a
  `host` label. Refusing it with `400` would only put it in the provider's
  delivery-failure log, which nobody watches. Generic is stricter because
  its mapping is yours; here the shape is the provider's.
- **Overrides.** Every source takes `labels` and `annotations`
  (label/annotation name -> JSON path, the same path syntax as `generic`,
  walking the provider's own JSON) and `static_labels`. They are applied
  after the built-in mapping, so `labels: {host: ...}` is how to fix log
  lookup when the built-in identity is not what your logs are labeled
  with. A path that is missing in a particular payload leaves the label
  as it was. `alertname` may be overridden under `labels`.
- **Status codes.** `400` for a body that isn't the source's format,
  `401` for `webhook_auth`, `403` for a failed signature or a topic /
  routing key that isn't allowed, `502` when the gateway couldn't reach
  AWS to fetch a signing certificate or confirm a subscription (so the
  sender retries).
- **doctor** lists each enabled endpoint and how it is authenticated.

```yaml
alert_sources:
  cloudwatch:
    enabled: true
    allowed_topic_arns: [arn:aws:sns:us-east-1:123456789012:vg-alarms]  # required
    dimension_labels: {Hostname: host}   # optional; see the table below
    insufficient_data: ignore            # ignore (default) | firing | resolved
    static_labels: {cloud: aws}
  gcp_monitoring:
    enabled: true
  azure_monitor:
    enabled: true
    annotations:
      metric: data.alertContext.condition.allOf.0.metricName
  pagerduty:
    enabled: true
    routing_keys: []                     # optional allowlist; empty = any
    webhooks_v3:
      enabled: true
      signing_secrets: ["REPLACE-subscription-secret"]   # required
      labels: {host: event.data.service.summary}
```

##### AWS CloudWatch (via SNS): `POST /webhook/cloudwatch`

Setup:

1. Create (or pick) an SNS topic and put its ARN in
   `allowed_topic_arns`. **This list is required**: a valid SNS signature
   only proves a message came from SNS, not from *your* account; anyone
   can create a topic and subscribe your URL to it.
2. Subscribe the gateway: SNS console -> the topic -> *Create
   subscription* -> Protocol **HTTPS**, Endpoint
   `https://<user>:<password>@<gateway>/webhook/cloudwatch` (the
   credentials are your `webhook_auth`; SNS sends them as HTTP basic auth;
   leave them out if `webhook_auth` is unset). Leave **raw message
   delivery off**: the gateway needs the signed envelope. Or:
   `aws sns subscribe --topic-arn <arn> --protocol https --notification-endpoint https://<user>:<password>@<gateway>/webhook/cloudwatch`.
3. SNS posts a `SubscriptionConfirmation`. The gateway verifies its
   signature, checks the topic is allowed, and confirms by visiting its
   `SubscribeURL` itself; the subscription turns *Confirmed* within
   seconds. A confirmation from a topic not in the list gets `403` and no
   URL is visited.
4. Point alarms at the topic for both transitions:
   `aws cloudwatch put-metric-alarm ... --alarm-actions <arn> --ok-actions <arn>`
   (in the console: *Notification* -> "In alarm" **and** "OK").
5. Optional: `aws sns set-topic-attributes --topic-arn <arn> --attribute-name SignatureVersion --attribute-value 2`
   (SHA256 signatures; version 1, SHA1, is still accepted).

Verification: every message (confirmation or notification) must carry a
valid RSA signature (SignatureVersion 1 or 2) over the fields AWS
documents. The signing certificate is fetched only from
`https://sns.<region>.amazonaws.com/` (or `.amazonaws.com.cn`); any other
host, scheme, port or userinfo is refused before a request is made, and
redirects are not followed. The certificate must chain to the system's
trusted roots and is cached per URL. `UnsubscribeConfirmation` is logged
and acknowledged; the gateway never re-subscribes on its own.

| Alert field | From the alarm message |
|---|---|
| `alertname` | `AlarmName` |
| status | `NewStateValue`: `ALARM` -> firing, `OK` -> resolved, `INSUFFICIENT_DATA` -> `insufficient_data` |
| `startsAt` | `StateChangeTime` (else the SNS `Timestamp`) |
| fingerprint | `cloudwatch:` + `AlarmArn` |
| `host` | first dimension present of `InstanceId`, `DBInstanceIdentifier`, `DBClusterIdentifier`, `CacheClusterId`, `FunctionName`, `ServiceName` (ECS), `AutoScalingGroupName`, `ClusterName` |
| `namespace`, `pod` | dimensions `Namespace`, `PodName` (Container Insights on EKS) |
| other labels | every dimension under its own name; `aws_account_id`, `aws_region` (from the ARN), `aws_namespace`, `metric_name`, `cloudwatch_state`; alarm tags (if tag propagation is on), keys with `:`/`-` turned into `_` |
| `severity` | an alarm tag named `severity`; CloudWatch has no severity of its own |
| annotations | `summary` (`AlarmDescription`, else the reason), `description` (`NewStateReason`), `cloudwatch_alarm_arn`, `cloudwatch_alarm_rule` (composite), `sns_message_id` |
| generatorURL | the alarm in the CloudWatch console |

`dimension_labels` adds dimension -> label entries that take precedence
over the built-ins (`{Hostname: host}` for a CloudWatch-agent metric),
and mapping a built-in dimension to `""` turns it off. A `host` alarm tag
beats every dimension.

Limits: `INSUFFICIENT_DATA` is ignored by default (accepted, nothing
analyzed): it usually means the metric stopped arriving, which is not the
same thing as a problem; set `firing` to analyze it or `resolved` to treat
it as recovery. Ignoring it also means an `ALARM` -> `INSUFFICIENT_DATA`
episode is only cleared from dedup by the 10-minute window. Composite and
log alarms carry no dimensions, so they arrive without an identity unless
tagged or mapped. Metric-math alarms use the dimensions of their metrics.
Only CloudWatch alarm messages are understood: EventBridge events
forwarded through SNS, or any other message on the topic, get `400`. A
message's `Timestamp` is not checked for age; a replayed message is only
caught by dedup.

##### Google Cloud Monitoring: `POST /webhook/gcp-monitoring`

Setup: Monitoring -> Alerting -> *Edit notification channels* ->
*Webhooks* -> *Add new*, Endpoint URL `https://<gateway>/webhook/gcp-monitoring`,
and, if `webhook_auth` is set, tick *Use HTTP Basic Auth* with the same
username and password. Or:
`gcloud beta monitoring channels create --display-name=victoria-gateway --type=webhook_basicauth --channel-labels=url=https://<gateway>/webhook/gcp-monitoring,username=<user>,password=<password>`.
Cloud Monitoring sends the credentials only after a `401` challenge
carrying `WWW-Authenticate`, which the gateway answers with. The
token-in-query-string variant (`webhook_tokenauth`) is not checked by the
gateway; use basic auth. Add the channel to your alert policies; use
*Send test notification* to check it.

| Alert field | From `incident` (schema `version` 1.2) |
|---|---|
| `alertname` | `policy_name` (else `condition_name`) |
| status | `state`: `open` -> firing, `closed` -> resolved |
| `startsAt` | `started_at` (unix seconds) |
| fingerprint | `gcp-monitoring:` + `incident_id` (shared by an incident's open, repeat and closed notices) |
| `host` | `gce_instance`: the VM name (`metadata.system_labels.name`, else `resource_display_name`, else `instance_id`); `k8s_node`: `node_name`; `cloudsql_database`: `database_id`; `cloud_run_revision`: `service_name`; `uptime_url`: `host` |
| `namespace`, `pod` | `k8s_container`/`k8s_pod`: `namespace_name`, `pod_name` (plus `container`, `cluster`) |
| `severity` | `severity` lower-cased (`critical`, `error`, `warning`); "No severity" is dropped |
| other labels | every `resource.labels` key as-is, `policy_user_labels`, `gcp_project`, `resource_type`, `metric_type` |
| annotations | `summary`, `description` (documentation), `gcp_incident_url`, `observed_value`, `threshold_value` |

Limits: other resource types fall back to a `host`, `instance_id` or
`node_name` resource label, and otherwise have no identity. Any `state`
other than open/closed gets `400`.

##### Azure Monitor: `POST /webhook/azure-monitor`

Setup: Monitor -> Alerts -> *Action groups* -> *Create* (or edit) ->
*Actions* -> Action type **Webhook**, URI
`https://<gateway>/webhook/azure-monitor`, **Enable the common alert
schema: Yes**. Or:
`az monitor action-group create -g <rg> -n victoria-gateway --action webhook vg https://<gateway>/webhook/azure-monitor usecommonalertschema`.
Attach the action group to your alert rules; *Test action group* sends a
sample.

Authentication: the Webhook action has no username/password field, and
the *Secure Webhook* action (an Entra ID bearer token) is not supported
by the gateway. Credentials in the URI
(`https://<user>:<password>@<gateway>/webhook/azure-monitor`) are the
only way to satisfy `webhook_auth`; Azure does not document whether it
sends them, so check with *Test action group* (a `401` in the gateway
log means it did not). If it doesn't, the alternative is leaving
`webhook_auth` unset and allowing only Azure's `ActionGroup` service tag
addresses through your firewall or reverse proxy.

| Alert field | From `data.essentials` |
|---|---|
| `alertname` | `alertRule` |
| status | `monitorCondition`: `Fired` -> firing, `Resolved` -> resolved |
| `startsAt` | `firedDateTime` |
| fingerprint | `azure-monitor:` + `alertId` (same in Fired and Resolved), else `originAlertId` |
| `host` | `configurationItems[0]` (for log alerts, the computer), else the last segment of `alertTargetIDs[0]` |
| `severity` | `Sev0`..`Sev4` -> `critical`, `error`, `warning`, `informational`, `verbose` (raw value in `azure_severity`) |
| other labels | `azure_resource_id`, `azure_subscription_id`, `azure_resource_group`, `azure_resource_type`, `azure_signal_type`, `azure_monitoring_service` |
| annotations | `summary` (`description`, else the rule name), `azure_alert_id`, `azure_alert_target_ids` when there are several |

Limits: a body without `schemaId: azureMonitorCommonAlertSchema` (the
legacy per-signal schemas) gets `400`. Only the first target is used for
identity. `alertContext` differs per signal type and is not interpreted;
map what you need from it with `labels`/`annotations` paths. For AKS
alerts the target is the cluster, not a pod; map `namespace`/`pod` from
`alertContext` if your rule carries them.

##### PagerDuty Events API v2: `POST /webhook/pagerduty`

For tools that can send to PagerDuty: point their events URL at
`https://<gateway>/webhook/pagerduty` instead of (or, with a second
integration, alongside) `https://events.pagerduty.com/v2/enqueue`. Tools
that only let you change the base URL and append `/v2/enqueue`
themselves can use `https://<gateway>/webhook/pagerduty`;
`/webhook/pagerduty/v2/enqueue` is served too. If `webhook_auth` is set,
the sender must send basic auth (credentials in the URL work for most
HTTP clients). `routing_keys`, if set, is an allowlist of integration
keys (`403` otherwise).

| Alert field | From the event |
|---|---|
| `alertname` | `payload.summary` |
| status | `event_action`: `trigger` -> firing, `resolve` -> resolved, `acknowledge` -> accepted and ignored |
| `startsAt` | `payload.timestamp` (else arrival time) |
| fingerprint | `pagerduty:` + `dedup_key` (else a hash of the labels) |
| `host` | `payload.source` |
| labels | `severity`, `component`, `group`, `class` |
| annotations | `summary`, `custom_details` (as JSON), `pagerduty_client`; generatorURL is `client_url` |

A `trigger` without `payload.summary` or `payload.source` gets `400`,
the same answer PagerDuty gives: both are required by the API, and
`source` is where the host comes from, so here missing identity means a
malformed event rather than an unusual alert. `resolve` without
`dedup_key` gets `400`. Change events (`/v2/change/enqueue`) are not
supported. Limits: the response is the gateway's (`200` with results, or
`202` in async mode), not PagerDuty's `{"status":"success","dedup_key":...}`;
a sender that relies on the `dedup_key` PagerDuty generates should set
its own, or it won't be able to resolve. `links` and `images` are dropped.

##### PagerDuty Webhooks v3: `POST /webhook/pagerduty/v3`

PagerDuty's own outbound webhooks, for analyzing incidents that reach
PagerDuty from elsewhere. Setup: *Integrations* -> *Generic Webhooks
(v3)* -> *New Webhook*, URL `https://<gateway>/webhook/pagerduty/v3`,
scope (account, team or service), event subscription at least
`incident.triggered`, `incident.resolved` and `incident.reopened`. Copy
the signing secret PagerDuty shows once into `signing_secrets` (list the
old and new one while rotating). If `webhook_auth` is set, add a custom
header `Authorization: Basic <base64 of user:password>`.

Every delivery's `X-PagerDuty-Signature` (`v1=` + hex HMAC-SHA256 of the
raw body) must match one of the secrets (`403` otherwise).
`incident.triggered`/`incident.reopened` -> firing,
`incident.resolved` -> resolved; every other event type (acknowledged,
annotated, the `pagey.ping` test) is accepted and ignored.
`alertname` is the incident title, fingerprint `pagerduty-v3:` + incident
id, `startsAt` its `created_at`; labels `pagerduty_service`, `urgency`,
`priority`; annotations `summary`, `pagerduty_incident_url`,
`pagerduty_incident_number`.

Limit: a v3 incident names a PagerDuty *service*, not a machine; the
source host of the alerts behind it is not in the webhook. With no
`labels` override mapping `host` (for example
`{host: event.data.service.summary}` when services are named after
hosts), every incident arrives without an identity and comes back as an
error entry. If the alerts reach PagerDuty through Events API v2 from a
tool you control, sending them to `/webhook/pagerduty` as well gives the
gateway the real `source`.

### Identifying what an alert is about

Alerts arrive from two different worlds here, and they don't share a label
vocabulary. A `node_exporter`/blackbox-style alert (`InstanceDown`, disk,
CPU) carries `host` or `instance` — an IP:port or hostname — and its logs
live in Loki under the machine's `host` label (shipped by syslog/journald).
A Kubernetes alert sourced from `kube-state-metrics` carries `namespace`
instead — its `instance` label is kube-state-metrics' own scrape address,
not the affected workload's host — and its logs live in Loki under
`namespace`/`pod`/`container` (shipped by an in-cluster log agent such as
Grafana Alloy), a completely different set of labels.

The kube-state-metrics side further splits in two: a pod-level alert
(`KubePodCrashLooping`, `KubePodNotReady`) carries `namespace`+`pod` — the
most specific selector available. A workload-level alert (a Deployment or
StatefulSet replica-mismatch check) describes the Deployment/StatefulSet
object itself, which kube-state-metrics never attaches a `pod` label to —
there's no single pod the alert is "about" — so it falls back to a
namespace-only selector instead, which returns every pod's logs in that
namespace rather than a scoped-but-empty one.

Querying Loki with the wrong vocabulary doesn't error — `{host="..."}`
against a K8s alert is a perfectly well-formed query that always returns
zero rows, which silently starves both the LLM prompt and RAG capture of
log context while looking like everything worked. `Alert.AffectedIdentity()`
(`pkg/aiops/types.go`) is what closes that gap: pod-scoped when a `pod`
label is present, namespace-scoped when a `deployment`/`statefulset` label
confirms a workload-level alert, `host`/`instance` otherwise — and returns
both a human-readable display string (used for the LLM prompt, RAG's
stored record, and tracker issue titles — so a K8s alert reads
`gitea/gitea-585b7c9565-r2lc7` instead of a meaningless scrape address) and
the LogQL selector that actually finds the right logs. If you're adding a
third alert source with its own label shape, this is the function to teach
about it — the Loki client itself has no way to infer which selector shape
applies.

### Attaching the metric to the analysis: `metrics_source`

The models see an alert's text and the logs around it. For a CPU or
latency alert the number itself often says more: was it a spike, a slow
climb, still rising? With `metrics_source` set, the gateway adds a few
lines of numbers to the prompt, inside the alert data block:

```yaml
metrics_source:
  prometheus:
    endpoint: "http://prometheus:9090"   # anything with /api/v1/query_range
    # username: ""                       # optional Basic Auth; password via
    # password: ""                       # VICTORIA_GATEWAY_METRICS_SOURCE_PASSWORD
    timeout_sec: 10       # default 10
    window_minutes: 30    # start the query this long before the alert; default 30
    max_series: 5         # describe at most this many series; default 5
    # compare_offset: "1w"  # also show each series' same window this long ago; off by default
```

- **Prometheus rules via Alertmanager**: the rule's expression comes from
  the alert's `generatorURL` (`…/graph?g0.expr=…`). The gateway runs it
  from `window_minutes` before the alert started up to now and writes one
  line per series: min, max, latest value and whether it is rising,
  falling or flat. Series with the highest latest value come first; the
  text is capped at 1,200 characters so it never crowds the logs out.
- **Grafana-managed alerts**: Grafana's `generatorURL` is a link to the
  rule page with no expression in it, so nothing is queried. Grafana does
  send the values it evaluated when the alert fired (`grafana_values`);
  those are used instead.
- **Anything else** (no expression, no values) is analyzed exactly as
  before.
- **`compare_offset`** (off by default, e.g. `"1w"`; units `s m h d w`,
  combinable as `"1d12h"`): runs the same expression over the same window
  that long ago and adds a line under each series with that window's min,
  max and the value at the matching point, plus a plain-words comparison
  ("about the same as then (a recurring level)", "now 3.0x the highest
  value then", "now above anything in that window", "within the range seen
  then"). It lets the model tell the Monday-morning peak it sees every week
  from something new. Series are matched by identical labels; a series with
  no counterpart says so. It doubles the Prometheus queries per alert, and
  if the earlier query fails the current numbers still go in.

A failed query never fails the alert: it is logged and the analysis goes
ahead without the numbers. The numbers pass through the same
`mask_log_excerpt` redaction as the rest of the alert. `doctor` checks
the endpoint, and `/metrics` counts attempts in
`victoria_gateway_metrics_context_total{result="ok"|"skipped"|"error"}`.
Without the block nothing is queried and the prompt is unchanged.

Everything in brackets above is optional and off unless configured:
authenticating the webhook (see **Securing the webhook**, below), grounding
the prompt in similar past incidents and capturing new ones (**RAG**,
below), and escalating a hard alert from the local model to a cloud model
(**Triage**, below). Fingerprint dedup is the one piece that's always on —
it costs nothing to leave enabled and protects against Alertmanager retries
double-processing the same alert.
