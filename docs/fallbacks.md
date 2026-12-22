# Fallbacks

[← Back to the README](../README.md)

## Fallbacks: when a model is down

Both the local summarizer and escalation can name backups. For the
local summarizer, only an unavailable backend triggers the next one —
connection refused or reset, timeout, a 5xx, or a 429. Any other 4xx
(401, 400, 404, ...) means the request itself is wrong — a bad
`api_key`, model name or endpoint path — so the alert fails right there
with that error: no fallback, no cloud, since either would only hide a
configuration mistake behind extra load or cloud spend. A model that
answers, even with something that isn't valid JSON, has answered: its
reply is used as-is, the same as without fallbacks. (A model that
returns an empty reply twice in a row isn't treated as unavailable
either; that alert fails as it always did.)

### Local summarizer fallbacks

```yaml
summarizer:
  endpoint: "http://llm-a:8091"     # primary, e.g. MLX
  model: "primary-model"
  timeout_sec: 180
  fallbacks:                         # tried in order
    - endpoint: "http://llm-b:1234"  # e.g. LM Studio on another box
      model: "backup-model"
      timeout_sec: 180
      # api_key: "..."   # or VICTORIA_GATEWAY_SUMMARIZER_FALLBACK_0_API_KEY
```

Each switch is logged (`aiops: summarizer failed for alert "X": ...;
trying summarizer.fallbacks[0]`, then `summarized by fallback
summarizer.fallbacks[0]`). A fallback can't have `fallbacks` of its own.

**If every local model is down**, the alert isn't failed straight away:
when its route has an escalation target (the `cloud` block, or the
hybrid route's `escalation`), it's handed to that target with reason
`local LLM unavailable`. This still counts against
`escalation.max_per_hour`, and skips Jev (Jev judges the local summary,
and there isn't one). Only when there's no target, the hourly budget is
spent, or the escalation fails too does the alert fail — and then the
error names both halves, e.g. `summarize: all 2 local summarizers
failed: ...; cloud escalation (local LLM unavailable) also failed: ...`.
With no escalation target configured, the error text is exactly what it
was before fallbacks existed.

If an escalation target is configured, also set `escalation.max_per_hour`:
while the local model is down every alert becomes a cloud call, and
this is what caps that bill during an outage or an alert storm.

### Health checks and the circuit breaker

The 5-second connect cap only helps when the host is gone. A Mac that
went to sleep, or a model server that's wedged, still accepts the TCP
connection and then never sends a response header — without anything
else, every alert would wait out the whole `timeout_sec` (180s in the
example above) before moving on, and each fallback adds its own wait on
top. Two things, both on by default, stop that:

- **Health check.** Before every chat call, each backend gets a
  `GET /v1/models` bounded by `probe_timeout_sec` (default 5). If that
  times out, can't connect, or gets a 5xx or 429, the backend is skipped
  as unavailable — the chat isn't sent — and the next fallback, or the
  cloud, takes the alert. Any other answer, such as a 404 from a server
  that doesn't implement `/v1/models` or a 401, says nothing about
  whether chat works, so chat goes ahead (logged once per backend).
  `/v1/models` is a static list on LM Studio, Ollama and the MLX shim and
  answers while a generation is running, so the check adds milliseconds
  on a healthy host.
- **Circuit breaker.** After `breaker_failures` (default 2) unavailable
  failures in a row — health check or chat — the backend's breaker opens
  and for `breaker_cooldown_sec` (default 120) it's skipped outright, with
  no health check and no chat. When the cooldown ends, the next alert is
  let through as a trial while concurrent alerts keep skipping: if it
  gets an answer the breaker closes, otherwise it opens for another
  cooldown. Only unavailable failures count; any answer, including one
  that isn't valid JSON or a 4xx configuration error, resets the count.

```yaml
summarizer:
  endpoint: "http://llm-a:8091"
  timeout_sec: 180
  probe_timeout_sec: 5         # 0 turns the health check off
  breaker_failures: 2          # 0 turns the breaker off
  breaker_cooldown_sec: 120    # 0 turns the breaker off too
  fallbacks:
    - endpoint: "http://llm-b:1234"
      probe_timeout_sec: 10    # a fallback inherits the three values above
                               # unless it sets its own
```

A config that doesn't mention these fields gets the defaults. Setting
`probe_timeout_sec: 0` and `breaker_failures: 0` gives exactly the
behavior from before they existed. Negative values are rejected at
startup.

When every local backend is skipped — each one's health check failed or
its breaker is open — the alert goes down the same **If every local
model is down** path as before: escalated with reason `local LLM
unavailable` when there's a target, failed otherwise. Breaker changes
are logged with the backend name (`circuit breaker for summarizer
opened after 2 consecutive unavailable failure(s); skipping it for
2m0s`, `... half-open after 2m0s; letting one alert through to test it`,
`... closed; it is answering again`, `... re-opened: the trial alert
failed too`), and `/metrics` has
`victoria_gateway_local_llm_breaker_open{backend=...}` (1 while open or
testing, 0 while closed) and
`victoria_gateway_local_llm_skipped_total{backend=...,reason="probe"|"breaker"}`.
Breaker state lives in memory, so a restart starts every backend closed.

### Limiting concurrent calls to the local model

By default every alert calls the local model as soon as it arrives. In an
alert storm a single model server then gets dozens of requests at once,
they all time out, the breaker opens after two of them, and the whole
batch goes to the cloud, where `escalation.max_per_hour` stops most of it.
`summarizer.max_concurrent` makes the extra alerts wait their turn
instead:

```yaml
summarizer:
  endpoint: "http://localhost:1234"
  model: "your-model"
  max_concurrent: 2        # 0 (default) = no limit, the old behavior
  queue_timeout_sec: 120   # how long an alert waits for a slot;
                           # 0 = the summarizer's timeout_sec (60s if unset)
```

One alert holds one slot while it walks the whole local chain (primary
and fallbacks), so the cap is set once on the top-level block. An alert
that waits past `queue_timeout_sec` goes on as if the local model were
unreachable: escalated if its route has a target, failed otherwise.
Waiting never counts against a backend's circuit breaker. `/metrics` has
`victoria_gateway_local_llm_queued` (alerts waiting now) and
`victoria_gateway_local_llm_queue_timeout_total`; the startup banner
prints the setting. 2 to 4 suits one model server.

### Escalation target fallbacks

Single-`cloud` configs add `cloud_fallbacks`, a list of blocks with the
same shape as `cloud`:

```yaml
cloud:
  provider: bedrock
  region: us-east-1
  model: us.anthropic.claude-haiku-4-5-20251001-v1:0
cloud_fallbacks:
  - provider: bedrock
    region: us-west-2
    model: us.anthropic.claude-haiku-4-5-20251001-v1:0
  - provider: anthropic
    model: claude-haiku-4-5
    # api_key via VICTORIA_GATEWAY_CLOUD_FALLBACK_1_API_KEY
```

With `hybrid_routes`, list targets in the route instead
(`escalation: [aws, default]`); `cloud_fallbacks` alongside
`hybrid_routes` is rejected.

Targets are tried in order until one answers. Unlike the local
summarizer, *any* failure moves on to the next target — a 401, 403 or
bad model name as much as a 5xx, 429 or timeout; the status code only
changes the error text. Each failure is logged
(`cloud escalation to "aws" failed ...`, then `falling back to escalation
target "default"`) and counted in
`victoria_gateway_escalation_failures_total{target=...}`; if every target
fails, the local result is used, as before. However many targets one
alert tries, it uses **one** slot of `escalation.max_per_hour` — a failed
call isn't the spend that budget exists to bound.
