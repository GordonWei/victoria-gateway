# Requirements and configuration

[← Back to the README](../README.md)

## Requirements

- Go 1.25+ (see `go.mod`) to build from source; release binaries and the
  container image are built with Go 1.26.10 or newer, which carries the
  `crypto/x509` fix for CVE-2026-111943
- Docker, only if you're using the container path instead
- Postgres with the pgvector extension, only if you enable RAG (see below)

## Config

`config.yaml`, flat structure:

```yaml
listen_addr: ":8090"   # optional, defaults to :8090

loki:
  endpoint: "http://loki:3100"
  lookback_sec: 300     # optional, defaults to 300
  limit: 200             # optional, defaults to 200

summarizer:
  endpoint: "http://your-llm-host:1234"   # OpenAI-compatible /v1/chat/completions
  model: "your-model-name"
  # api_key: ""      # optional; only for a real cloud endpoint requiring auth, see below
  # timeout_sec: 180 # optional; per-call timeout, default 60 — raise above your
                     # model server's cold-load time (LM Studio JIT reload after idle).
                     # Connecting is capped separately at 5s, so a host that's
                     # powered off fails over in seconds, not after timeout_sec.
  # probe_timeout_sec: 5      # optional; health check before each call, 0 = off
  # breaker_failures: 2       # optional; circuit breaker, 0 = off
  # breaker_cooldown_sec: 120 # optional; see "Health checks and the circuit breaker"

# summary_language: "en"  # optional; "zh-TW" (default), "zh-CN" or "en", see "Summary language"

telegram:
  bot_token: ""   # leave empty to disable the push
  chat_id: 0
```

`loki.endpoint` and `summarizer.endpoint` are required — the process exits
on startup if either is missing (unless `log_source.type` switches away
from Loki, see below, or there's no local model at all: see "Cloud-only"
under "Triage"). Everything else has a default or is optional. See
`deploy/config.docker.yaml` for the same shape with container-specific
comments (including the optional sections below).

### Summary language

The AI summary is written in Traditional Chinese by default. Set
`summary_language` to get it in Simplified Chinese or English instead:

```yaml
summary_language: "zh-CN"   # "zh-TW" (default), "zh-CN" or "en"
```

It applies to the local summarizer and to cloud escalations alike, so
an escalated alert comes back in the same language as a local one. The
switch replaces the whole prompt — system prompt, field labels and the
data-block markers — not just an "answer in English" line, because small
local models follow the language the prompt is written in much more
reliably than an instruction to switch. The zh-CN prompt is written with
mainland technical terms (日志, 告警, 数据), not converted character by
character from the zh-TW one. Any other value fails config validation at
startup (`doctor` reports it too) rather than quietly falling back.

Since v1.19.0 the same setting also picks the language of the fixed text
around the summary: notification headings, Telegram button labels and
replies, the tracker issue body, and the `/pending`, `/incidents` and
`/audit` pages. With `summary_language` unset (or `"zh-TW"`) all of it is
byte for byte what earlier versions sent. Only labels change; Telegram
button callback data doesn't depend on the language.

What it doesn't change: the alert, log and past-incident text is sent as
is (a RAG entry written in Chinese stays Chinese), the audit log's action
names and the gateway's own log lines stay English, and a custom
`body_template` keeps whatever text you wrote in it (its `.Text` and
`truncate` follow the language).

### Environment variable overrides

Multiple `config.yaml` files (one per environment) already cover most of
what "12-factor config" would otherwise be for here — this repo doesn't
try to make every field environment-variable-driven. The one real gap
multiple YAML files don't close is keeping credentials *out of a file*
at all — for a `config.yaml` templated by CI, or mounted read-only from
a ConfigMap while the secret itself comes from a container
orchestrator's own secret store. A handful of credential fields can be
supplied this way instead, always winning over whatever `config.yaml`
has when set (an unset var never blanks out a value the file already
set):

| Field | Env var |
|---|---|
| `summarizer.api_key` | `VICTORIA_GATEWAY_SUMMARIZER_API_KEY` |
| `summarizer.fallbacks[N].api_key` | `VICTORIA_GATEWAY_SUMMARIZER_FALLBACK_<N>_API_KEY` (by position, e.g. `…_FALLBACK_0_API_KEY`) |
| `cloud.api_key` | `VICTORIA_GATEWAY_CLOUD_API_KEY` |
| `cloud_fallbacks[N].api_key` | `VICTORIA_GATEWAY_CLOUD_FALLBACK_<N>_API_KEY` |
| `escalation_targets.<name>.api_key` | `VICTORIA_GATEWAY_ESCALATION_<NAME>_API_KEY` (name upper-cased, non-alphanumerics → `_`, e.g. `aws-prod` → `…_AWS_PROD_API_KEY`; two names that map to the same variable, like `aws-prod` and `aws_prod`, are a startup error) |
| `judge.api_key` | `VICTORIA_GATEWAY_JUDGE_API_KEY` |
| `telegram.bot_token` | `VICTORIA_GATEWAY_TELEGRAM_BOT_TOKEN` |
| `rag.postgres_dsn` | `VICTORIA_GATEWAY_RAG_POSTGRES_DSN` |
| `rag.gitea.token` | `VICTORIA_GATEWAY_GITEA_TOKEN` |
| `rag.github.token` | `VICTORIA_GATEWAY_GITHUB_TOKEN` |
| `webhook_auth.password` | `VICTORIA_GATEWAY_WEBHOOK_AUTH_PASSWORD` |
| `webui_auth.password` | `VICTORIA_GATEWAY_WEBUI_AUTH_PASSWORD` |
| `metrics_auth.password` | `VICTORIA_GATEWAY_METRICS_AUTH_PASSWORD` |
| `alertmanager.password` | `VICTORIA_GATEWAY_ALERTMANAGER_PASSWORD` |
| `notifications.channels[].bot_token` of a `type: slack` channel | `VICTORIA_GATEWAY_NOTIFY_<NAME>_BOT_TOKEN` (channel name upper-cased, non-alphanumerics → `_`, e.g. `slack-app` → `…_NOTIFY_SLACK_APP_BOT_TOKEN`; only `type: slack` channels read it) |
| `slack_actions.signing_secret` | `VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET` |

Each one only overrides a field inside a block `config.yaml` already
configures — `VICTORIA_GATEWAY_JUDGE_API_KEY` does nothing if there's no
`judge:` block at all, on purpose: an env var meant to hold a credential
for later use shouldn't be able to silently turn a whole feature on by
itself. (`VICTORIA_GATEWAY_CONFIG`, which picks *which* config.yaml to
load, is unrelated to this table and already existed.)

### Log window and error lines first

The log query covers `startsAt − lookback_sec` to now. A rule that counts
errors over a range *and* waits a `for:` period fires well after the first
bad line (a `[10m]` count with `for: 5m` can fire 15 minutes in), so a short
global lookback can miss the incident entirely. Give such a rule its own
window with an annotation instead of raising it for every alert:

```yaml
annotations:
  vg_lookback: "15m"   # Go duration, clamped to 1m–24h; unset/invalid = lookback_sec
```

Within the window VG fetches up to 5 × `limit` lines (at most 5000) and keeps
`limit` of them, error-looking lines first (`error`, `fatal`, `panic`,
`[E]`, `level=error`, `500 Internal Server Error`, tracebacks…). A quarter
of `limit` is held for the other lines, so a flood of one error can't push
out the warning that explains it; whatever one kind doesn't need goes to the
other. Within each kind the newest win, and the kept lines stay in the order
the backend returned them. On a busy pod the errors that fired the alert are
no longer pushed out by newer info lines. The prompt holds at most 80 lines;
a larger `limit` is cut down the same way. The `logs.query` span carries
`logs.error_lines`.

### Log source: Loki, CloudWatch, GCP Cloud Logging, Docker, Elasticsearch/OpenSearch, or none

Loki is the default and requires no extra config beyond `loki.endpoint`
above. If your alerts' logs live in CloudWatch or GCP Cloud Logging
instead, `log_source` switches the backend `summarizeOne` fetches from —
`loki.lookback_sec`/`loki.limit` remain the general "how far back"/"how
many lines" knobs regardless of which one is active, since they aren't
Loki-specific, just historically homed on that block.

```yaml
log_source:
  type: "cloudwatch"   # "loki" (default), "cloudwatch", or "gcp_logging"
  cloudwatch:
    region: "us-east-1"
    log_group_names:
      - "/aws/lambda/your-function"
    # query_template: 'fields @timestamp, @message | filter host = "{{TERM}}"'
    # timeout_sec: 30   # optional; bounds the StartQuery/GetQueryResults poll loop
```

or, on GCP:

```yaml
log_source:
  type: "gcp_logging"
  gcp_logging:
    project_id: "your-gcp-project"
    # filter_template: 'jsonPayload.host="{{TERM}}"'
    # timeout_sec: 30
```

Both credentials paths use the standard SDK default chain — AWS's (env
vars, `~/.aws/credentials`, an EC2/ECS/EKS instance role, SSO) for
CloudWatch, Application Default Credentials (`gcloud auth
application-default login` locally, or the GCE/GKE/Cloud Run metadata
server in production) for GCP — deliberately, the same reasoning as
`cloud.provider: bedrock`'s: there's no static-key config field here on
purpose, so this doesn't become another place long-lived credentials end
up in `config.yaml`.

**`query_template`/`filter_template` matter more here than they might
look.** Neither CloudWatch Logs Insights nor GCP Cloud Logging has
anything like Loki's stream labels — there's no structured `{host="..."}`
selector to build. The default templates do a generic full-text search
(CloudWatch: `@message like /{{TERM}}/`; GCP: `SEARCH("{{TERM}}")`) against
whichever single term is most specific for the alert (pod, then
deployment/statefulset, then host — same precedence Loki's selector uses).
That's a reasonable starting point, not a claim it's the right query for
your log shape — structured JSON logs with a known field almost always do
better with a template that filters on that field directly, e.g.
`filter host = "{{TERM}}"` (CloudWatch) or `jsonPayload.host="{{TERM}}"`
(GCP). The token `{{TERM}}` must appear exactly once; it's a literal
string replace, not a format verb, so it's safe even if your own query
text contains `%` characters.

A blackbox probe's `instance` is a URL (`https://kmp.tw/health`), which
no log line or Loki stream is labeled with. When the host is a URL with a
scheme and a host, every log backend — Loki included — searches for just
its hostname instead (`kmp.tw`: no port, path or query; `[2001:db8::1]`
becomes `2001:db8::1`), and the switch is logged (`log search host
"https://kmp.tw/health" is a URL, searching for its hostname "kmp.tw"
instead`). Anything else, including `host:port` instances such as
`192.0.2.6:9100`, is searched for exactly as before. The alert is still
shown, filed and matched against past incidents under the full URL; only
the log query changes.

The term comes from alert labels, so it's treated as untrusted: a term
containing a quote, backslash, `/`, `|`, backtick, parenthesis,
whitespace or a control character is refused rather than spliced into
the query, since it could close the literal it sits in and append query
syntax of its own. Real host/pod names never contain these, and after the
URL reduction above a probe URL doesn't either; what's left is a label
that is odd even as a hostname (`http://a'b.example/`) or an injection
attempt. A refused term doesn't fail the alert: the query is
skipped, the alert is summarized without logs (the same as a query that
found nothing), and the skip is logged (`log query skipped on log source
"..."`, with the `refusing to search for ...` reason) and counted in
`victoria_gateway_log_query_refused_total{log_source=...}`. Any other log
query error still fails the alert as before. The
default CloudWatch template also regexp-escapes the term (a bare
`192.0.2.6` inside `/.../` would match `192x0y2z6` too); a custom
template gets it verbatim, because it may place it in a quoted string
instead. On GCP the template is always wrapped in parentheses after the
time-window clause, so an `OR` in your template can't widen the window.

CloudWatch Logs Insights queries are asynchronous (StartQuery, then poll
GetQueryResults) — `timeout_sec` bounds that whole poll loop, not just one
HTTP call. GCP Cloud Logging's `entries.list` is a single synchronous
call, so its `timeout_sec` is a plain HTTP timeout.

Setting `log_source.loki.endpoint` (a `loki:` block nested inside the
top-level `log_source`) is a startup error: per-source Loki endpoints are
a `log_sources` feature, and this mode always queries the top-level
`loki.endpoint`. Put the address there, or switch to `log_sources` with
**Hybrid cloud routing**.

`log_source` picks exactly one backend for the whole deployment. To use
several at once — on-prem Loki *and* CloudWatch *and* Cloud Logging, with
each alert queried against the one it actually lives in — see
**Hybrid cloud routing** below.

#### Docker container logs: `type: docker`

No log store at all, just Docker on the machine whose alerts this is: the
logs are read straight from the Docker Engine API (the same thing `docker
logs` does), so a single box or a small Compose setup needs no Loki,
Promtail or Alloy.

```yaml
log_source:
  type: "docker"
  docker:
    host: "web-01"   # this machine's name as alerts label it; see below
    # endpoint: "unix:///var/run/docker.sock"   # the default
    # endpoint: "tcp://docker-socket-proxy:2375"   # recommended, see below
    # exclude_containers: ["promtail", "node-exporter*"]
    # max_containers: 20
```

Which containers an alert reads:

| Alert labels | Containers read |
|---|---|
| `container` (with or without `host`) | that container, by container name or Compose service name, running or stopped: a crashed container's last lines are usually the answer |
| `namespace` + `pod` | containers carrying the Kubernetes label `io.kubernetes.pod.name` (cri-dockerd); rarely useful, but cheap |
| `host` only | a container named like the host if there is one, otherwise every running container on this Docker host (up to `max_containers`), each line prefixed with `[container-name]` |
| `deployment` / `statefulset` / a host other than `docker.host` | nothing: Docker has no idea about either, so the analysis runs without logs rather than on the wrong machine's |

`docker.host` matters as soon as more than one machine sends alerts here:
it names the machine this Docker Engine belongs to (matched without regard
to case), and an alert for any other host gets no logs instead of this
machine's. Left empty, every host-only alert reads this machine's
containers, which is right only when there is exactly one machine. To
cover several Docker hosts, give each its own entry in `log_sources`,
each pointing at that host's Engine (over `tcp://` through a socket proxy
or `https://` with client certificates), and route alerts to them with
`hybrid_routes`.

A host-wide search never includes victoria-gateway's own container, and
`exclude_containers` (globs with `*` and `?`, matched against container and
Compose service names) drops others whose chatter only gets in the way:
log shippers, exporters, the socket proxy itself. Asking for an excluded
container by name in a `container` label still works.

Docker applies `tail` before the time window, so with very chatty
containers the oldest part of the window can be cut off: the newest
`loki.limit` lines per container are what you get, which for an alert that
just fired is the part that matters.

**Giving the container access to the socket.** The image runs as a
non-root user, and the socket is root-owned with group `docker`. Mounting
`/var/run/docker.sock` alone fails with "no permission to use the Docker
socket"; add the socket's group:

```yaml
  victoria-gateway:
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    group_add:
      - "999"   # stat -c %g /var/run/docker.sock on the host
```

The `:ro` doesn't make the API read-only: anything that can talk to the
Docker socket can start a privileged container, which is root on the host.
**Prefer a read-only socket proxy** such as
[`tecnativa/docker-socket-proxy`](https://github.com/Tecnativa/docker-socket-proxy)
with `CONTAINERS=1`, and point `endpoint` at it; victoria-gateway needs
nothing but `GET /version`, `GET /containers/json` and
`GET /containers/{id}/logs`. With the proxy there's no socket mount and no
`group_add` on victoria-gateway at all, and a `POST` (create, start, exec)
is refused before it reaches Docker.

The proxy can't narrow it down further than that: `CONTAINERS=1` allows
every `GET` under `/containers`, including inspect, which shows each
container's environment variables (victoria-gateway's own API keys among
them), and archive, which copies files out. So don't put the proxy on a
network other containers share: give it an internal network that only
victoria-gateway joins. The image also allows `/events` and `/_ping` by
default; victoria-gateway uses neither.

```yaml
services:
  victoria-gateway:
    networks: [default, dockerapi]
  docker-socket-proxy:
    image: tecnativa/docker-socket-proxy:v0.4.2
    environment:
      CONTAINERS: 1
      EVENTS: 0
      PING: 0
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    networks: [dockerapi]
networks:
  dockerapi:
    internal: true
```

[`deploy/quickstart/local`](../deploy/quickstart/local) runs exactly this.

A remote Engine over TLS takes `endpoint: "https://host:2376"` with
`ca_file`, and `cert_file` + `key_file` for a client certificate.

#### Elasticsearch / OpenSearch: `type: elasticsearch`

For logs already shipped to Elasticsearch or OpenSearch (Filebeat, Elastic
Agent, Fluent Bit, Logstash, Data Prepper). Both speak the same `_search`
API; one type covers them.

```yaml
log_source:
  type: "elasticsearch"
  elasticsearch:
    endpoint: "https://es.internal:9200"
    index: "logs-*,filebeat-*"   # anything _search accepts: names, patterns, aliases, data streams
    api_key: ""      # base64 "id:key", as Elasticsearch's API key endpoint returns it ("encoded")
    # username: "vg"   # or basic auth (OpenSearch's security plugin, ES native users)
    # password: ""
    # ca_file: "/etc/victoria-gateway/es-ca.pem"
    # fields:          # only where your documents differ from ECS
    #   timestamp: "@timestamp"
    #   message: "message"
    #   host: "host.name"
    #   container: "container.name"
    #   namespace: "kubernetes.namespace"
    #   pod: "kubernetes.pod.name"
```

The defaults are ECS field names, which is what Filebeat, Elastic Agent and
Elastic's Kubernetes integration write. Other shippers name things their
own way; Fluent Bit's Docker input, for instance, writes `log`,
`container_name` and whatever field you add for the host:

```yaml
    fields:
      message: "log"
      container: "container_name"
      host: "host_name"
```

Per alert, the query is a time-range filter plus an exact phrase match on
each field the alert identifies (pod and namespace; or host, and container
if the alert has one). Deployment and StatefulSet alerts match pods whose
name starts with `<name>-`, which needs a keyword field: the query tries
both the field and its `.keyword` subfield, so it works whether your
mapping is a template's keyword or the dynamic `text` + `.keyword`. The
newest `loki.limit` hits are returned, oldest first. A document without the
`message` field is shown as its whole `_source` in JSON rather than
dropped. Label values only ever appear as JSON string values, never as
query syntax, so there's no escaping to get wrong and nothing refused.

Give victoria-gateway an identity that can only read: an API key with
`read` on the log indices (`POST /_security/api_key` with a role
descriptor), or an OpenSearch user mapped to a role with `read` on them.
A key that can't `GET /` is fine; `doctor` just reports less. The
password and key can come from the environment instead of the file:
`VICTORIA_GATEWAY_ELASTICSEARCH_PASSWORD` / `_API_KEY` for `log_source`,
and `VICTORIA_GATEWAY_LOG_SOURCE_<NAME>_PASSWORD` / `_API_KEY` for an
entry in `log_sources` (the name upper-cased, anything but letters and
digits as `_`).

`ignore_unavailable` and `allow_no_indices` are set, so a pattern that
matches nothing yet returns no logs instead of an error; a search where
every shard failed (typically a field of the wrong type) is an error, and
one where only some shards failed returns what the others found.

#### No log search: `type: none`

```yaml
log_source:
  type: "none"
```

Each alert is analyzed from its own labels and annotations, plus
`metrics_source` if that's set. Useful when there's nowhere to read logs
from yet, or when the metric says more than the logs would. The prompt
tells the model that no logs are available rather than that the window was
empty, so it shouldn't read silence as health.

#### Checking it: `doctor`

`docker` and `elasticsearch` are always probed by `victoria-gateway
doctor` (unlike CloudWatch and Cloud Logging, which need
`--probe-cloud-logs` because a query costs money): it reports the Docker
version or the Elasticsearch/OpenSearch version and index, or the actual
reason it can't search, such as the socket permission, a TLS name
mismatch, or a 401/403.

`summarizer` is normally an unauthenticated local server, but
`summarizer.api_key` lets it be a real cloud OpenAI-compatible endpoint
instead — sent as `Authorization: Bearer <key>`. Useful if a local backend
is too slow or unreliable and you'd rather every alert go straight to cloud,
not just escalated ones (see Triage below). Gemini exposes an
OpenAI-compatible layer at
`https://generativelanguage.googleapis.com/v1beta/openai` that works here
with the same API key used for `cloud.api_key`.

### Securing the webhook

`/webhook/alertmanager` (and `/webhook/grafana`, `/webhook/generic/{name}` when enabled) has no auth by default (matching Alertmanager's own
default-open `webhook_configs`), which is fine if it's only reachable from a
private network you already trust. If it's exposed more broadly, add
`webhook_auth` to require HTTP Basic Auth:

```yaml
webhook_auth:
  username: "alertmanager"
  password: "a-real-secret"
```

Requests without valid credentials get `401`, before any Loki/LLM/cloud/RAG
work happens. Configure the matching `basic_auth` on Alertmanager's side —
see `deploy/alertmanager_receiver_example.md`.

Request bodies are capped at 4 MiB regardless of auth (`413` above that).
A real Alertmanager payload is a few KB even for a large group; the cap
only keeps a misbehaving client from making the process buffer an
arbitrarily large body.

### Securing `/metrics`

`/metrics` is served on the main port with no auth by default, as it always
has been, so existing Prometheus scrape configs keep working. It exposes
counts and route/target/channel names, not log content. Two optional
settings change that:

```yaml
metrics_listen_addr: ":9091"   # serve /metrics on a second listener; the main port then 404s it
metrics_auth:                  # require Basic Auth on /metrics, wherever it is served
  username: "prometheus"
  password: "a-real-secret"    # or VICTORIA_GATEWAY_METRICS_AUTH_PASSWORD
```

They are independent: `metrics_auth` alone protects `/metrics` on the main
port; `metrics_listen_addr` alone moves it, e.g. to a port you don't
publish beyond the monitoring network. There is no default address for
the second listener. Inside a container, bind `":9091"` (and publish it)
rather than `127.0.0.1:9091`, or Prometheus outside the container can't
reach it. `metrics_listen_addr` on the same address as the main listener
is a startup error. `/healthz` stays on the main port. Both listeners
are shut down together on SIGTERM. *(v1.14.0.)*

### Build version

`victoria-gateway version` prints the build's version and commit, and
`/metrics` carries them as `victoria_gateway_build_info{version="...",commit="..."} 1`.
They are set at build time:

```bash
docker build \
  --build-arg VERSION=v1.22.0 \
  --build-arg COMMIT=$(git rev-parse --short HEAD) \
  -t victoria-gateway:v1.22.0 .
# or, without Docker:
go build -ldflags "-X main.version=v1.22.0 -X main.commit=$(git rev-parse --short HEAD)" ./cmd/victoria-gateway
```

Without the build args the image reports `version="docker"`,
`commit="unknown"` (a plain `go build`: `dev`/`unknown`). The version is
whatever you pass, not derived from git: build the release image with
the version you intend to tag, verify it on the target, then put the tag
on that same commit, so `version` matches the tag and `commit` matches
what's deployed. *(v1.14.0.)*

### Startup warnings

Several defaults are open on purpose (they suit a private network and an
operator trying the service out), but some combinations deserve a second
look. The server prints a `⚠️` line under the startup banner for each of
these; none of them changes behavior or blocks startup:

| Condition | Why it matters |
|---|---|
| A cloud escalation target (`cloud` or `escalation_targets`) and no `webhook_auth` | Anyone who can reach the alert webhooks (`/webhook/alertmanager`, and `/webhook/grafana`, `/webhook/generic/{name}` when enabled) can trigger paid cloud calls (an `always_cloud` alert name, or annotations that talk the local model into `escalate: true`). |
| A cloud escalation target and `escalation.max_per_hour: 0` (the default, unlimited) | Nothing caps how many alerts go to a paid model in an hour. |
| A cloud escalation target and `rag.mask_log_excerpt` off (or RAG disabled, which masking needs) | Log lines reach the cloud model as they are. See **What data this stores, and where it goes**. |
| `rag.enabled: true` and no `webui_auth` | `/incidents` and `/pending` show stored log excerpts to anyone who can reach the port. |
| `telegram_actions` on, a cloud escalation target, and `escalation.max_per_hour: 0` | The escalate button has no hourly cap either. |
| `slack_actions` on, a cloud escalation target, and `escalation.max_per_hour: 0` | Same, for the Slack escalate button. |

*(v1.14.0.)*
