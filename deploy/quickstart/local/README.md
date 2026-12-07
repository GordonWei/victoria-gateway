# Quickstart: victoria-gateway on one machine, no cloud and no log store

Everything needed to watch two alerts go all the way through, with nothing
but Docker: a demo app starts failing, Prometheus notices, Alertmanager
sends the webhook, victoria-gateway reads that app's container logs straight
from Docker and the numbers behind the alert from Prometheus, a small model
writes a first pass, a bigger one writes the escalated analysis, and the
result is printed by a tiny receiver instead of being sent to Telegram.

```
demo-shop logs errors and counts them on /metrics
  → Prometheus rule (alert-rules.yml) → Alertmanager
  → victoria-gateway ── Docker container logs, via a read-only socket proxy
                     ── the alert's metric, from Prometheus
                     ── Ollama qwen2.5:1.5b (first pass)
                     ── Ollama qwen2.5:7b (escalation; or any cloud model)
  → receiver (prints each summary)
```

There's no Loki, Promtail or Alloy here: `log_source: docker` reads logs the
same way `docker logs` does. If your logs already live in Loki,
Elasticsearch/OpenSearch, CloudWatch or Cloud Logging, see **Log source** in
the main README; the rest of this setup is the same.

## What you need

- Docker with Compose v2 (Docker Desktop on macOS or Windows is fine).
- About 6 GB of disk for the two models, and about 6 GB of memory free
  inside Docker (Ollama keeps one model loaded at a time; the 7B alone
  takes about 5 GB). Everything runs on the CPU; no GPU needed. With less
  memory the 7B fails to load, and victoria-gateway falls back to the 1.5B
  for that alert, which its log says (`falling back to the local model`).
- Nothing listening on `127.0.0.1:8090`.

## Run it

From this directory:

```bash
docker compose up -d --build
```

The first start pulls `qwen2.5:1.5b` and `qwen2.5:7b` (a few minutes on a
normal connection); victoria-gateway starts once they're in. Then:

```bash
docker compose exec victoria-gateway victoria-gateway doctor -config /tmp/config.yaml
```

`log source` should say `Docker <version>` and `metrics` should be OK. The
two `WARN` lines (no `webhook_auth`, no masking) are expected on a demo
bound to localhost; turn both on before pointing anything real at it.

Watch the summaries arrive:

```bash
docker compose logs -f receiver
```

Within a few minutes of the models being ready, both alerts fire:

- **DemoCheckoutErrors** carries `host` and `container` labels, so
  victoria-gateway reads exactly that container's logs. It's on the
  `always_cloud` list, so it goes straight to the escalation model:
  `analyzed by: ... (escalated to ...)`.
- **DemoSlowResponses** only has `host: demo-shop`. A container is named like
  that host, so its logs are read; the small local model handles this one.

Each summary sees the log lines (the `ERROR checkout failed ...` and `WARN
... db pool exhausted` lines) and the counter's recent values from
Prometheus. It's slow on a CPU: on Docker Desktop on an Apple-silicon Mac,
the 7B escalation took about 4 minutes, and the 1.5B, which waits for the 7B
to unload, finished about a minute after it. A cloud model for the
escalation (below) cuts that to the 1.5B's own time. The small model doesn't
always answer in victoria-gateway's structured format; its log then says
`was not valid structured JSON; showing raw reply`, and the receiver shows
the reply as it came.

To see what victoria-gateway itself did: `docker compose logs -f
victoria-gateway`.

To make both alerts go through again (after changing the config, say),
recreate Alertmanager together with its volume; it remembers what it already
sent and otherwise waits an hour before repeating:

```bash
docker compose rm -sfv alertmanager && docker compose up -d alertmanager
docker compose restart victoria-gateway   # clears its 10-minute duplicate filter
```

## How the logs are read, and why through a proxy

victoria-gateway never gets the Docker socket. `docker-socket-proxy` does,
and only lets through `GET` on containers (listing them, reading their logs)
and `/version`; victoria-gateway talks to it at `tcp://docker-socket-proxy:2375`.
Anything that can use the Docker socket directly can start a privileged
container, which is root on the host, so this is the setup to copy. Try it:

```bash
docker compose exec demo-shop python -c "import urllib.request as u; print(u.urlopen('http://docker-socket-proxy:2375/containers/json').status)"
docker compose exec demo-shop python -c "import urllib.request as u; u.urlopen(u.Request('http://docker-socket-proxy:2375/containers/create', data=b'{}', method='POST'))"
```

The first prints `200`; the second fails with `HTTP Error 403: Forbidden`.

`docker.host` is left empty in `config.template.yaml` because there's
exactly one machine. Once alerts from other hosts arrive at the same
victoria-gateway, set it to this machine's name as alerts label it, so an
alert about another machine doesn't get this one's logs.

## Using a cloud model for the escalation

The escalation target comes from environment variables. For example, any
OpenAI-compatible endpoint (a hosted API, OpenRouter, a LiteLLM proxy):

```bash
VG_ESCALATION_ENDPOINT=https://api.openai.com \
VG_ESCALATION_MODEL=<model name> \
VICTORIA_GATEWAY_CLOUD_API_KEY=<key> \
VG_PULL_MODELS=qwen2.5:1.5b \
docker compose up -d
```

`VG_ESCALATION_ENDPOINT` is the base URL; `/v1/chat/completions` is
appended. For Claude directly, set `VG_ESCALATION_PROVIDER=anthropic`,
`VG_ESCALATION_ENDPOINT=https://api.anthropic.com` and a Claude model name.
`VG_PULL_MODELS=qwen2.5:1.5b` skips downloading the 7B model you no longer
need. `VG_SUMMARY_LANGUAGE` takes `en` (the default here), `zh-TW` or
`zh-CN`.

## Making it yours

- Replace `demo-shop` with your own containers, and `alert-rules.yml` with
  rules for them. Give each alert a `host` label, and a `container` label
  when it's about one container (the Compose service name works).
- Replace the `receiver` channel with Telegram, Slack or Teams (see
  **Notification routing** in the main README).
- Add `webhook_auth` before anything other than this Alertmanager can reach
  port 8090.

## Clean up

```bash
docker compose down -v
```

`-v` also deletes the `ollama` volume holding the models; leave it off to
keep them for next time. The `victoria-gateway:quickstart` image stays
until you `docker rmi` it.
