<p align="center">
  <img src="docs/images/victoria-gateway.jpg" alt="Victoria Gateway" width="820">
</p>

# Victoria Gateway

[![CI](https://github.com/GordonWei/victoria-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/GordonWei/victoria-gateway/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/gordonwei/victoria-gateway.svg)](https://pkg.go.dev/github.com/gordonwei/victoria-gateway)
[![Mentioned in Awesome A2A](https://awesome.re/mentioned-badge.svg)](https://github.com/ai-boost/awesome-a2a)
[![GordonWei/victoria-gateway MCP server](https://glama.ai/mcp/servers/GordonWei/victoria-gateway/badges/score.svg)](https://glama.ai/mcp/servers/GordonWei/victoria-gateway)
<a href="https://serverdex.io/server/io-github-gordonwei-victoria-gateway?utm_source=badge"><img src="https://serverdex.io/brand/badge.svg" alt="Victoria Gateway — listed on Serverdex" height="20"></a>

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/GordonWei/victoria-gateway/badge)](https://scorecard.dev/viewer/?uri=github.com/GordonWei/victoria-gateway)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/19102/badge)](https://www.bestpractices.dev/projects/19102)
[![Canopii Trust Score](https://index.canopii.dev/api/badge/io.github.GordonWei/victoria-gateway)](https://index.canopii.dev/server/io.github.GordonWei/victoria-gateway)

[![Victoria Gateway MCP server](https://mcprush.com/badge/victoria-gateway-mcp/card.svg)](https://mcprush.com/to/victoria-gateway-mcp?ref=badge)

**English** ｜ [繁體中文快速開始](docs/quickstart.zh-TW.md) ｜ [简体中文快速开始](docs/quickstart.zh-CN.md)

**An alert comes in; Victoria Gateway reads the logs around it, has a local
LLM write the first triage, sends only the hard cases to a cloud model or
agent, and pushes the result to chat — and remembers what a human confirmed
as the fix, so the next one starts from there.** One Go binary. Your logs
and prompts stay on your own model unless an alert is worth escalating.

<img src="docs/images/example-triage.png" alt="Triage for a slow-response alert: the log line says the db pool is exhausted, and the summary names connection pool exhaustion as the likely cause" width="720">

## How it works

![Victoria Gateway architecture](docs/images/architecture.svg)

A Mermaid version of the same flow is in [docs/architecture.md](docs/architecture.md).

- **Alert sources**: Alertmanager, Grafana, CloudWatch (via SNS), Google
  Cloud Monitoring, Azure Monitor, PagerDuty, or any JSON webhook.
- **Logs**: Loki, Elasticsearch/OpenSearch, CloudWatch Logs, GCP Cloud
  Logging, Docker container logs, or none.
- **Escalation** (optional): Gemini, Anthropic, Bedrock, Azure OpenAI or
  any OpenAI-compatible endpoint, or an agent that investigates on its own
  (AWS DevOps Agent). An optional independent judge can add escalations,
  never remove them.
- **Memory** (optional): incidents a human confirmed are stored in
  Postgres + pgvector and fed back into the next similar alert. People can
  also mark each analysis right or wrong, on the web page or with buttons on
  the Telegram and Slack notification; `/quality` shows accuracy and missed
  escalations.
- **For agents**: a read-only MCP server (`search_incidents`,
  `get_incident`, `list_pending`, HTTP + bearer token) and an A2A endpoint
  that lets another agent ask for a triage.

## Quickstart: the whole loop on one machine

Only Docker is needed: no Loki, no cloud account, no API key. Two demo
services start failing, Prometheus and Alertmanager fire, Victoria Gateway
reads their container logs, two small Ollama models write the triage and the
escalation, and a tiny receiver prints the result instead of sending it to
Telegram.

You need Docker with Compose v2, about 15 GB of disk and 6 GB of memory
free inside Docker. No GPU.

```bash
git clone https://github.com/GordonWei/victoria-gateway.git
cd victoria-gateway/deploy/quickstart/local
docker compose up -d                  # first start pulls images and ~6 GB of models
docker compose exec victoria-gateway victoria-gateway doctor
docker compose logs -f receiver       # summaries show up here
```

`up` shows no progress while the models download (several minutes); watch it
with `docker compose logs -f models` in another terminal. The two demo alerts
fire about two minutes after `up`; on a CPU the two summaries take a few more
minutes after the models are in. Details, timings and troubleshooting:
[`deploy/quickstart/local`](deploy/quickstart/local).

Next steps:

- On Kubernetes: [`deploy/quickstart/eks`](deploy/quickstart/eks)
  (escalation to Claude on Bedrock) or
  [`deploy/quickstart/gke`](deploy/quickstart/gke) (escalation to Gemini on
  Vertex AI).
- Against your own stack: build with `go build -o victoria-gateway
  ./cmd/victoria-gateway/`, write a `config.yaml`
  ([Requirements and configuration](docs/configuration.md)), point an
  Alertmanager webhook receiver at `POST /webhook/alertmanager`, and run
  `victoria-gateway doctor` to check every connection.

## Documentation

This README used to hold everything. The long sections now live under
[`docs/`](docs/); every old link into this page still lands on the line
below that points to where the section moved.

- **[Alert intake: payloads, sources and what an alert is about](docs/alert-intake.md)**
    - <a id="alert-sources-other-than-alertmanager"></a>[Alert sources other than Alertmanager](docs/alert-intake.md#alert-sources-other-than-alertmanager)
      - <a id="cloud-and-saas-alert-sources"></a>[Cloud and SaaS alert sources](docs/alert-intake.md#cloud-and-saas-alert-sources)
    - <a id="identifying-what-an-alert-is-about"></a>[Identifying what an alert is about](docs/alert-intake.md#identifying-what-an-alert-is-about)
    - <a id="attaching-the-metric-to-the-analysis-metrics_source"></a>[Attaching the metric to the analysis: `metrics_source`](docs/alert-intake.md#attaching-the-metric-to-the-analysis-metrics_source)
- **[Requirements and configuration](docs/configuration.md)**
  - <a id="requirements"></a>[Requirements](docs/configuration.md#requirements)
  - <a id="config"></a>[Config](docs/configuration.md#config)
    - <a id="summary-language"></a>[Summary language](docs/configuration.md#summary-language)
    - <a id="environment-variable-overrides"></a>[Environment variable overrides](docs/configuration.md#environment-variable-overrides)
    - <a id="log-window-and-error-lines-first"></a>[Log window and error lines first](docs/configuration.md#log-window-and-error-lines-first)
    - <a id="log-source-loki-cloudwatch-gcp-cloud-logging-docker-elasticsearchopensearch-or-none"></a>[Log source: Loki, CloudWatch, GCP Cloud Logging, Docker, Elasticsearch/OpenSearch, or none](docs/configuration.md#log-source-loki-cloudwatch-gcp-cloud-logging-docker-elasticsearchopensearch-or-none)
      - <a id="docker-container-logs-type-docker"></a>[Docker container logs: `type: docker`](docs/configuration.md#docker-container-logs-type-docker)
      - <a id="elasticsearch--opensearch-type-elasticsearch"></a>[Elasticsearch / OpenSearch: `type: elasticsearch`](docs/configuration.md#elasticsearch--opensearch-type-elasticsearch)
      - <a id="no-log-search-type-none"></a>[No log search: `type: none`](docs/configuration.md#no-log-search-type-none)
      - <a id="checking-it-doctor"></a>[Checking it: `doctor`](docs/configuration.md#checking-it-doctor)
    - <a id="securing-the-webhook"></a>[Securing the webhook](docs/configuration.md#securing-the-webhook)
    - <a id="securing-metrics"></a>[Securing `/metrics`](docs/configuration.md#securing-metrics)
    - <a id="build-version"></a>[Build version](docs/configuration.md#build-version)
    - <a id="startup-warnings"></a>[Startup warnings](docs/configuration.md#startup-warnings)
- **[Maintenance windows](docs/maintenance-windows.md)**
  - <a id="maintenance-windows"></a>[Maintenance windows](docs/maintenance-windows.md#maintenance-windows)
    - <a id="timezones"></a>[Timezones](docs/maintenance-windows.md#timezones)
    - <a id="hot-reloading-windows-getput-maintenance-windows"></a>[Hot-reloading windows: `GET`/`PUT /maintenance-windows`](docs/maintenance-windows.md#hot-reloading-windows-getput-maintenance-windows)
- **[Notifications](docs/notifications.md)**
  - <a id="notification-routing-multiple-channels"></a>[Notification routing: multiple channels](docs/notifications.md#notification-routing-multiple-channels)
      - <a id="slack-teams-and-other-chat-webhooks"></a>[Slack, Teams and other chat webhooks](docs/notifications.md#slack-teams-and-other-chat-webhooks)
      - <a id="slack-through-an-apps-bot-token-type-slack"></a>[Slack through an app's bot token: `type: slack`](docs/notifications.md#slack-through-an-apps-bot-token-type-slack)
      - <a id="getting-alerts-from-something-other-than-alertmanager"></a>[Getting alerts from something other than Alertmanager](docs/notifications.md#getting-alerts-from-something-other-than-alertmanager)
    - <a id="getting-a-telegram-bot-token-and-chat-id"></a>[Getting a Telegram bot token and chat ID](docs/notifications.md#getting-a-telegram-bot-token-and-chat-id)
    - <a id="action-buttons-on-telegram-notifications"></a>[Action buttons on Telegram notifications](docs/notifications.md#action-buttons-on-telegram-notifications)
    - <a id="action-buttons-on-slack-notifications"></a>[Action buttons on Slack notifications](docs/notifications.md#action-buttons-on-slack-notifications)
    - <a id="verdict-buttons"></a>[Verdict buttons](docs/notifications.md#verdict-buttons)
- **[Similar incidents and the /incidents pages](docs/incidents-ui.md)**
  - <a id="similar-incidents-in-notifications-and-the-incidents-pages"></a>[Similar incidents in notifications, and the /incidents pages](docs/incidents-ui.md#similar-incidents-in-notifications-and-the-incidents-pages)
    - <a id="what-data-this-stores-and-where-it-goes"></a>[What data this stores, and where it goes](docs/incidents-ui.md#what-data-this-stores-and-where-it-goes)
    - <a id="rag-has-nothing-to-retrieve-until-something-is-confirmed"></a>[RAG has nothing to retrieve until something is Confirmed](docs/incidents-ui.md#rag-has-nothing-to-retrieve-until-something-is-confirmed)
    - <a id="turning-repeat-confirmations-into-suppression-rule-candidates"></a>[Turning repeat confirmations into suppression rule candidates](docs/incidents-ui.md#turning-repeat-confirmations-into-suppression-rule-candidates)
    - <a id="securing-the-web-ui"></a>[Securing the web UI](docs/incidents-ui.md#securing-the-web-ui)
      - <a id="sso-in-front-of-the-web-ui-with-oauth2-proxy"></a>[SSO in front of the web UI with oauth2-proxy](docs/incidents-ui.md#sso-in-front-of-the-web-ui-with-oauth2-proxy)
    - <a id="audit-log"></a>[Audit log](docs/incidents-ui.md#audit-log)
- **[Async delivery, graceful shutdown and HA](docs/delivery-and-ha.md)**
  - <a id="async-webhook-mode-and-graceful-shutdown"></a>[Async webhook mode and graceful shutdown](docs/delivery-and-ha.md#async-webhook-mode-and-graceful-shutdown)
    - <a id="surviving-a-restart-that-runs-past-the-grace-period-webhook_outbox"></a>[Surviving a restart that runs past the grace period: `webhook_outbox`](docs/delivery-and-ha.md#surviving-a-restart-that-runs-past-the-grace-period-webhook_outbox)
  - <a id="running-more-than-one-replica-ha"></a>[Running more than one replica: `ha`](docs/delivery-and-ha.md#running-more-than-one-replica-ha)
- **[Escalating to a cloud model or agent](docs/escalation.md)**
  - <a id="triage-escalating-a-hard-alert-to-a-cloud-model"></a>[Triage: escalating a hard alert to a cloud model](docs/escalation.md#triage-escalating-a-hard-alert-to-a-cloud-model)
    - <a id="not-re-escalating-something-already-confirmed-escalationskip_if_recently_confirmed"></a>[Not re-escalating something already confirmed: `escalation.skip_if_recently_confirmed`](docs/escalation.md#not-re-escalating-something-already-confirmed-escalationskip_if_recently_confirmed)
    - <a id="cloud-only-no-local-model-at-all"></a>[Cloud-only: no local model at all](docs/escalation.md#cloud-only-no-local-model-at-all)
    - <a id="aws-bedrock"></a>[AWS Bedrock](docs/escalation.md#aws-bedrock)
    - <a id="azure-openai"></a>[Azure OpenAI](docs/escalation.md#azure-openai)
    - <a id="any-openai-compatible-endpoint-vllm-litellm-openrouter-ollama"></a>[Any OpenAI-compatible endpoint (vLLM, LiteLLM, OpenRouter, Ollama)](docs/escalation.md#any-openai-compatible-endpoint-vllm-litellm-openrouter-ollama)
    - <a id="vertex-ai-gemini-on-gcp-no-api-key"></a>[Vertex AI (Gemini on GCP, no API key)](docs/escalation.md#vertex-ai-gemini-on-gcp-no-api-key)
    - <a id="optional-escalating-to-aws-devops-agent-instead-of-a-chat-completion"></a>[Optional: escalating to AWS DevOps Agent instead of a chat completion](docs/escalation.md#optional-escalating-to-aws-devops-agent-instead-of-a-chat-completion)
      - <a id="mitigation-plan-in-the-tracker-issue-mitigation_plan"></a>[Mitigation plan in the tracker issue (`mitigation_plan`)](docs/escalation.md#mitigation-plan-in-the-tracker-issue-mitigation_plan)
    - <a id="optional-escalating-to-a-gemini-cloud-assist-investigation-experimental"></a>[Optional: escalating to a Gemini Cloud Assist investigation (experimental)](docs/escalation.md#optional-escalating-to-a-gemini-cloud-assist-investigation-experimental)
    - <a id="jev--typesafe-ai-escalation-judge-optional"></a>[Jev / TypeSafe AI escalation judge (optional)](docs/escalation.md#jev--typesafe-ai-escalation-judge-optional)
- **[Fallbacks](docs/fallbacks.md)**
  - <a id="fallbacks-when-a-model-is-down"></a>[Fallbacks: when a model is down](docs/fallbacks.md#fallbacks-when-a-model-is-down)
    - <a id="local-summarizer-fallbacks"></a>[Local summarizer fallbacks](docs/fallbacks.md#local-summarizer-fallbacks)
    - <a id="health-checks-and-the-circuit-breaker"></a>[Health checks and the circuit breaker](docs/fallbacks.md#health-checks-and-the-circuit-breaker)
    - <a id="limiting-concurrent-calls-to-the-local-model"></a>[Limiting concurrent calls to the local model](docs/fallbacks.md#limiting-concurrent-calls-to-the-local-model)
    - <a id="escalation-target-fallbacks"></a>[Escalation target fallbacks](docs/fallbacks.md#escalation-target-fallbacks)
- **[Hybrid cloud routing](docs/hybrid-routing.md)**
  - <a id="hybrid-cloud-routing-several-log-backends-and-escalation-targets-in-one-deployment"></a>[Hybrid cloud routing: several log backends and escalation targets in one deployment](docs/hybrid-routing.md#hybrid-cloud-routing-several-log-backends-and-escalation-targets-in-one-deployment)
    - <a id="which-alert-sources-may-use-a-target-allowed_sources"></a>[Which alert sources may use a target: `allowed_sources`](docs/hybrid-routing.md#which-alert-sources-may-use-a-target-allowed_sources)
- **[RAG](docs/rag.md)**
  - <a id="rag-grounding-the-summary-in-past-incidents"></a>[RAG: grounding the summary in past incidents](docs/rag.md#rag-grounding-the-summary-in-past-incidents)
    - <a id="the-shape-of-this-rag-and-its-edges"></a>[The shape of this RAG, and its edges](docs/rag.md#the-shape-of-this-rag-and-its-edges)
- **[For agents: MCP server and A2A endpoint](docs/mcp-and-a2a.md)**
  - <a id="read-only-mcp-server-for-agents"></a>[Read-only MCP server for agents](docs/mcp-and-a2a.md#read-only-mcp-server-for-agents)
  - <a id="a2a-agent-other-agents-can-ask-for-a-triage"></a>[A2A agent: other agents can ask for a triage](docs/mcp-and-a2a.md#a2a-agent-other-agents-can-ask-for-a-triage)
- **[Running and operating](docs/operations.md)**
  - <a id="running"></a>[Running](docs/operations.md#running)
    - <a id="checking-a-deployment-victoria-gateway-doctor"></a>[Checking a deployment: `victoria-gateway doctor`](docs/operations.md#checking-a-deployment-victoria-gateway-doctor)
    - <a id="health-and-metrics-endpoints"></a>[Health and metrics endpoints](docs/operations.md#health-and-metrics-endpoints)
    - <a id="json-logs-and-opentelemetry-tracing"></a>[JSON logs and OpenTelemetry tracing](docs/operations.md#json-logs-and-opentelemetry-tracing)
    - <a id="grafana-dashboard"></a>[Grafana dashboard](docs/operations.md#grafana-dashboard)
    - <a id="starter-alert-rules-for-the-services-you-monitor"></a>[Starter alert rules for the services you monitor](docs/operations.md#starter-alert-rules-for-the-services-you-monitor)
- **[Changelog](CHANGELOG.md)**: <a id="v1270"></a>[v1.27.0](CHANGELOG.md#v1270) · <a id="v1265"></a>[v1.26.5](CHANGELOG.md#v1265) · <a id="v1264"></a>[v1.26.4](CHANGELOG.md#v1264) · <a id="v1263"></a>[v1.26.3](CHANGELOG.md#v1263) · <a id="v1262"></a>[v1.26.2](CHANGELOG.md#v1262) · <a id="v1261"></a>[v1.26.1](CHANGELOG.md#v1261) · <a id="v1260"></a>[v1.26.0](CHANGELOG.md#v1260) · <a id="v1251"></a>[v1.25.1](CHANGELOG.md#v1251) · <a id="v1250"></a>[v1.25.0](CHANGELOG.md#v1250) · <a id="v1240"></a>[v1.24.0](CHANGELOG.md#v1240) · <a id="v1230"></a>[v1.23.0](CHANGELOG.md#v1230) · <a id="v1220"></a>[v1.22.0](CHANGELOG.md#v1220) · <a id="v1210"></a>[v1.21.0](CHANGELOG.md#v1210) · <a id="v1200"></a>[v1.20.0](CHANGELOG.md#v1200) · <a id="v1190"></a>[v1.19.0](CHANGELOG.md#v1190) · <a id="v1180"></a>[v1.18.0](CHANGELOG.md#v1180) · <a id="v1173"></a>[v1.17.3](CHANGELOG.md#v1173) · <a id="v1172"></a>[v1.17.2](CHANGELOG.md#v1172) · <a id="v1171"></a>[v1.17.1](CHANGELOG.md#v1171) · <a id="v1170"></a>[v1.17.0](CHANGELOG.md#v1170) · <a id="v1160"></a>[v1.16.0](CHANGELOG.md#v1160) · <a id="v1150"></a>[v1.15.0](CHANGELOG.md#v1150) · <a id="v1141"></a>[v1.14.1](CHANGELOG.md#v1141) · <a id="v1140"></a>[v1.14.0](CHANGELOG.md#v1140)
- **[Roadmap and status](docs/status.md)**
  - <a id="roadmap"></a>[Roadmap](docs/status.md#roadmap)
  - <a id="status"></a>[Status](docs/status.md#status)

## Testing

```bash
go test ./...
```

## Artwork

The header image (`docs/images/victoria-gateway.jpg`) and the repository's
social preview (`docs/images/social-preview.jpg`) were generated with ChatGPT.
Both are the same artwork; the preview is only re-framed to 1280x640 so that
link unfurls do not crop it.

## Listed in

- [Awesome A2A](https://github.com/ai-boost/awesome-a2a) (Platforms & Integrated Solutions)
- [Official MCP Registry](https://registry.modelcontextprotocol.io/?q=io.github.GordonWei/victoria-gateway): `io.github.GordonWei/victoria-gateway`
- [Glama MCP directory](https://glama.ai/mcp/servers/GordonWei/victoria-gateway)
- [mcprush](https://mcprush.com/gordonwei/victoria-gateway-mcp)
- [Serverdex](https://serverdex.io/server/io-github-gordonwei-victoria-gateway)

## License

MIT — see [LICENSE](LICENSE).
