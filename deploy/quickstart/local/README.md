# Quickstart: victoria-gateway on one machine, no cloud and no log store

Everything needed to watch two alerts go all the way through, with nothing
but Docker: two demo services start failing, Prometheus notices, Alertmanager
sends the webhook, victoria-gateway reads each service's container logs straight
from Docker and the numbers behind the alert from Prometheus, a small model
writes a first pass, a bigger one writes the escalated analysis, and the
result is printed by a tiny receiver instead of being sent to Telegram.

```
demo-shop and demo-search log faults and count them on /metrics
  → Prometheus rule (alert-rules.yml) → Alertmanager
  → victoria-gateway ── Docker container logs, via a read-only socket proxy
                     ── the alert's metric, from Prometheus
                     ── Ollama qwen2.5:1.5b (first pass)
                     ── Ollama qwen2.5:7b (escalation; or any cloud model)
  → receiver (prints each summary)
```

There's no Loki, Promtail or Alloy here: `log_source: docker` reads logs the
same way `docker logs` does. If your logs already live in Loki,
Elasticsearch/OpenSearch, CloudWatch or Cloud Logging, see [Log source](../../../docs/configuration.md#log-source-loki-cloudwatch-gcp-cloud-logging-docker-elasticsearchopensearch-or-none)
in the docs; the rest of this setup is the same.

## What you need

- Docker with Compose v2. Docker Desktop on macOS or Windows works, and so
  does Docker Engine on Linux, with two exceptions:
  - SELinux in enforcing mode (Fedora, RHEL and similar) stops a container
    from reading the Docker socket. Add `security_opt: ["label=disable"]`
    to the `docker-socket-proxy` service.
  - Rootless Docker keeps its socket elsewhere; set `DOCKER_SOCK` to it
    (for example `DOCKER_SOCK=$XDG_RUNTIME_DIR/docker.sock` in `.env`).
- About 15 GB of disk: 5.7 GB for the two models, 8.5 GB for the Ollama
  image (the size `docker images` reports on a fresh Docker 29 install; the
  download is about 3.4 GB), and under 1 GB for the other images. Building
  victoria-gateway from source needs a few GB more.
- About 6 GB of memory free inside Docker. Ollama keeps one model loaded at
  a time, and the 7B alone takes about 5 GB. Everything runs on the CPU; no
  GPU needed. With less memory the 7B fails to load, and victoria-gateway
  falls back to the 1.5B for that alert; its log then says `falling back to
  the local model`.
- Nothing listening on `127.0.0.1:8090`.

## Run it

From this directory:

```bash
docker compose up -d
```

This runs the published victoria-gateway image. To build it from your
checkout instead, add the override file (and keep adding it to later
`docker compose` commands):

```bash
docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
```

The first start pulls `qwen2.5:1.5b` and `qwen2.5:7b`, about 6 GB, and the
command waits until they're in before starting victoria-gateway, without
printing any progress. To watch the download, run `docker compose logs -f
models` in another terminal. If a download fails, run the same `up` command
again; models already pulled aren't downloaded twice.

Then:

```bash
docker compose exec victoria-gateway victoria-gateway doctor
```

`log source` should say `Docker <version>` and `metrics` should be OK. The
two `WARN` lines (no `webhook_auth`, no masking) are expected on a demo
bound to localhost; turn both on before pointing anything real at it.

Watch the summaries arrive:

```bash
docker compose logs -f receiver
```

Both alerts start firing about two minutes after `up`. Alertmanager keeps
retrying until victoria-gateway is up, so they arrive right after the models
are ready:

- **DemoCheckoutErrors** carries `host` and `container` labels, so
  victoria-gateway reads exactly the `demo-shop` container's logs. It's on
  the `always_cloud` list, so it goes straight to the escalation model. The
  receiver shows `analyzed by: cloud (escalated to openai-compatible)`:
  "cloud" is victoria-gateway's name for the escalation slot, which here is
  the local 7B reached through Ollama's OpenAI-compatible API.
- **DemoSlowResponses** only has `host: demo-search`. A container is named
  like that host, so its logs are read; the small local model handles this
  one (`analyzed by: local`).

Each summary sees the log lines (the `ERROR checkout failed ...` and `WARN
... db pool exhausted` lines) and what Prometheus returns for the alert's
expression over the last few minutes. It's slow on a CPU: the two alerts
queue on one Ollama, so whichever goes second waits for the first. On
Docker Desktop on an Apple-silicon Mac, the 1.5B took about a minute and
the 7B three to four minutes, so both summaries were in four to five
minutes after the models were ready. On a fresh Ubuntu 24.04 VM with 4
vCPUs and 8 GB, `up` took about 7 minutes (images and models) and both
summaries were in about 13 minutes after starting it.
Both model calls are allowed 15 minutes (`timeout_sec: 900`), the wait
included. On a slower machine, a log line `local summarizer unavailable ...
escalating instead` or `falling back to the local model` means a call ran
out of time; raise `timeout_sec`, or use a cloud model for the escalation
(below), which leaves only the 1.5B's own time. The small model doesn't
always answer in victoria-gateway's structured format; its log then says
`was not valid structured JSON; showing raw reply`, and the receiver shows
the reply as it came.

To see what victoria-gateway itself did: `docker compose logs -f
victoria-gateway`.

## What the small model gets wrong

The demo keeps its two faults in two containers. Put both in one container's
log and the answer for the slow-search alert goes wrong: it blames the
checkout errors. We replayed the same prompt, with both kinds of line in it,
20 times on `qwen2.5:1.5b` and none of the answers named the database pool
as the cause without also blaming the payment gateway. With only the search
lines it was right about 9 times in 10. The 7B wasn't reliable on the mixed
prompt either (1 in 5). This is a handful of runs on one made-up log, not a
benchmark, but the lesson carries over: treat a first pass as a pointer to
the lines, not a verdict.

With one container per service, this mostly doesn't come up. It can when an
alert only names a host and many things log to it. Error lines get first
claim on the lines sent to the model; from v1.27.0 a quarter of them is held
for other lines, so a flood of one error no longer pushes out every `WARN`
(before that it could). A `WARN` can still be crowded out by newer `INFO`
lines, and getting the line into the prompt doesn't mean a small model reads
it correctly (see [Log window and error lines first](../../../docs/configuration.md#log-window-and-error-lines-first)).
Give alerts a `container` label where you can, and use an escalation model
you trust for the ones that matter.

## Seeing the alerts again

Alertmanager remembers what it already sent, and waits an hour
(`repeat_interval`) before sending the same alert again. After changing
something, recreate it together with its volume, and recreate
victoria-gateway (which also clears its 10-minute duplicate filter and
picks up any change to `config.template.yaml`):

```bash
docker compose rm -sfv alertmanager
docker compose up -d --force-recreate victoria-gateway alertmanager
```

## How the logs are read, and why through a proxy

victoria-gateway never gets the Docker socket. `docker-socket-proxy` does,
and lets through only `GET` requests under `/containers` and `/version`;
anything that writes, such as creating or starting a container, is refused
before it reaches Docker. Anything that can use the Docker socket directly
can start a privileged container, which is root on the host.

`GET` under `/containers` is still more than reading logs: it includes
inspecting a container, which shows its environment variables (an API key
you pass to victoria-gateway, for instance), and copying files out of it.
So the proxy sits on an internal network of its own, `dockerapi`, which
only victoria-gateway joins; the demo app, Prometheus and the rest can't
reach it. Try it:

```bash
docker compose exec victoria-gateway wget -qO- http://docker-socket-proxy:2375/version
docker compose exec victoria-gateway wget -qO- --post-data='{}' http://docker-socket-proxy:2375/containers/create
docker compose exec demo-shop python -c "import urllib.request as u; u.urlopen('http://docker-socket-proxy:2375/version')"
```

The first prints Docker's version; the second fails with `403 Forbidden`;
the third fails because `docker-socket-proxy` isn't reachable from
`demo-shop` at all. Keep both parts when you copy this: the proxy, and a
network only victoria-gateway shares with it.

`docker.host` is left empty in `config.template.yaml` because there's
exactly one machine. Once alerts from other hosts arrive at the same
victoria-gateway, set it to this machine's name as alerts label it, so an
alert about another machine doesn't get this one's logs.

## Using a cloud model for the escalation

The escalation target comes from environment variables. Put them in a
`.env` file in this directory, which Compose reads on every command (and
which git ignores), rather than on the command line: they then stay set for
later `docker compose up` runs, the key doesn't land in your shell history,
and it works the same in PowerShell. For any OpenAI-compatible endpoint (a
hosted API, OpenRouter, a LiteLLM proxy):

```dotenv
VG_ESCALATION_ENDPOINT=https://api.openai.com
VG_ESCALATION_MODEL=<chat model name>
VICTORIA_GATEWAY_CLOUD_API_KEY=<key>
VG_PULL_MODELS=qwen2.5:1.5b
```

`VG_ESCALATION_ENDPOINT` is the base URL; `/v1/chat/completions` is
appended. victoria-gateway sends `max_tokens` and `temperature`, which some
reasoning models reject (the call then fails and the alert falls back to
the 1.5B); use a regular chat model. For Claude directly, set `VG_ESCALATION_PROVIDER=anthropic`,
`VG_ESCALATION_ENDPOINT=https://api.anthropic.com` and a Claude model name.
`VG_PULL_MODELS=qwen2.5:1.5b` skips the 7B model you no longer need.
`VG_SUMMARY_LANGUAGE` takes `en` (the default here), `zh-TW` or `zh-CN`.

Then apply it and send the alerts again:

```bash
docker compose up -d
docker compose rm -sfv alertmanager && docker compose up -d alertmanager
```

## Making it yours

- Replace `demo-shop` with your own containers, and `alert-rules.yml` with
  rules for them. Give each alert a `host` label, and a `container` label
  when it's about one container (the Compose service name works).
- Replace the `receiver` channel with Telegram, Slack or Teams (see
  [Notification routing](../../../docs/notifications.md#notification-routing-multiple-channels)).
- Add `webhook_auth` before anything other than this Alertmanager can reach
  port 8090.
- `config.template.yaml` is filled in with `sed` when victoria-gateway
  starts; a value containing `|` or `&` would need escaping there.

## Optional: let an agent ask victoria-gateway too

The same image also serves an A2A agent (see
[docs/a2a.md](../../../docs/a2a.md)): another agent sends a question and
gets the triage back as a task result, no alert needed. To try it here,
append to `config.template.yaml`:

```yaml
a2a:
  enabled: true
  listen_addr: ":8096"
  bearer_token: "change-me-to-32-or-more-random-characters"
  allowed_hosts: ["demo-shop"]
  include_log_excerpt: true
  audit_stdout: true
```

and run a second container from the same image next to the first one:

```bash
docker compose run -d --name vg-a2a -p 8096:8096 --entrypoint sh victoria-gateway -c \
  'sed -e "s|\${VG_LOCAL_MODEL}|$VG_LOCAL_MODEL|g" -e "s|\${VG_ESCALATION_PROVIDER}|$VG_ESCALATION_PROVIDER|g" \
       -e "s|\${VG_ESCALATION_ENDPOINT}|$VG_ESCALATION_ENDPOINT|g" -e "s|\${VG_ESCALATION_MODEL}|$VG_ESCALATION_MODEL|g" \
       -e "s|\${VG_SUMMARY_LANGUAGE}|$VG_SUMMARY_LANGUAGE|g" /etc/victoria-gateway/config.template.yaml > /tmp/config.yaml \
   && exec victoria-gateway a2a'

curl -s localhost:8096/ -H "Authorization: Bearer change-me-to-32-or-more-random-characters" \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"host=demo-shop, last 15 minutes"}]}}}' \
  | jq -r '.result.task.artifacts[0].parts[0].text'
```

## Clean up

```bash
docker compose down -v --rmi all
docker builder prune
```

`-v` also deletes the `ollama` volume holding the models; leave it off to
keep them for next time. `--rmi all` removes the images this setup pulled
or built. `docker builder prune` is only needed if you built victoria-gateway
from source.
