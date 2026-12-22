# Roadmap and status

[← Back to the README](../README.md)

## Roadmap

Later, not in v1.14.0:

- OpenTelemetry tracing (one trace per alert across the log query,
  local model, cloud escalation and RAG), as an option that stays off
  unless an OTLP endpoint is configured, and that records timings and
  status only, never prompts or log lines.
- A tokens-per-second metric for the local model, so
  `VictoriaGatewayLocalLLMSlow` can tell a slower model from longer
  prompts.

## Status

**Kubernetes deployment** (`deploy/k8s/`): verified end to end on a real
6-node cluster as of 2026-09-22 — image built and pushed to a private
registry, pulled and run successfully on every node (including working
through a `x509: certificate signed by unknown authority` failure on
the 5 nodes that didn't yet trust that registry's CA, fixed via each
node's container-runtime registry config), Secret-mounted config,
`/healthz` reachable through the Service, and a real synthetic alert
processed correctly end to end (Loki query, local LLM summary) through
a port-forward. **RAG verified separately, same day**: a second
deployment with `rag.enabled: true` (same Postgres/pgvector store and
embedding endpoint the docker-compose deployment uses) captured a real
alert as Pending, retrieved and correctly referenced two genuinely
existing Confirmed incidents in the generated summary (proving
embedding + pgvector search + prompt grounding all work cross-subnet
from inside the cluster, not just connectivity), and the web confirm
form (`POST /pending/{id}`) moved it to Confirmed and onto `/incidents`
correctly. Both deployments torn down after verification — this
deployment shape is new and unproven in long-running production, unlike
the docker-compose
path below.

Running in production against a home Alertmanager/Loki/LM Studio stack,
with CI (gofmt/build/vet/`go test -race`/golangci-lint) on every push and
PR. Every feature above — Triage, RAG capture/retrieval, the Gitea/GitHub
tracker integrations, webhook auth, fingerprint dedup, concurrent
multi-alert processing, maintenance windows — has been exercised against
real alerts on that deployment, not just unit tests.

**Jev / TypeSafe AI escalation judge**: live in production (not dry-run)
as of 2026-09-21, `judge.escalate_threshold` at the 0.70 default. Before
enabling it for real, this deployment's own past incident text (2
Confirmed + several Pending records) was run through `cmd/judge-eval`,
including repeat-calling identical text 8 times each on the two most
divergent-looking records to separate genuine model variance from
ordinary record-to-record differences — severity/escalate_probability
came back highly reproducible (σ ≈ 0.03–0.06 on the 0-3 severity scale)
once the same exact input was held fixed, so the spread seen across
different records reflects real content differences, not an unstable
judge. Verified end-to-end against the real deployment post-cutover: a
test alert through the live webhook produced a `judge:` log line with
real severity/confidence/escalate_probability, correctly identifying an
explicitly-test-labeled alert as severity 0 with high confidence (the
same signal a human would read off it), OR-merged with the existing
local/always_cloud signal, captured to RAG, and filed to Gitea — test
artifacts (the pending record and the issue) were cleaned up afterward.

Maintenance windows specifically: shipped 2026-08-27, with two real bugs
found in review before it reached production — a cross-midnight schedule
combined with `Nth-DOW` matched every occurrence of that weekday instead of
just the specified one, and the glob matcher (`filepath.Match`) silently
failed to match any pattern containing `/`, which is common in label values
like paths — both fixed with regression tests, then re-verified end-to-end
against the live deployment (a synthetic alert matching a temporary test
window was confirmed suppressed; a non-matching one correctly proceeded
through the full pipeline). See `pkg/maintenance/maintenance_test.go` for
the regression cases.

2026-08-31 batch — v1.2.0 (notification routing, similar-incident
references, the `/incidents` pages, async webhook mode, graceful
shutdown, Telegram truncation/retry, Loki/embedder retry, duration
metrics): implemented with unit coverage across `pkg/notify`,
`pkg/config`, `pkg/rag`, and `cmd/victoria-gateway`, then deployed to the
production monitoring host the same day and verified end-to-end with a
real test alert: 202 in ~5ms (async mode), Loki query, RAG retrieval,
local summarize, a genuine local-model-requested cloud escalation,
Telegram delivery, RAG capture and tracker issue filing all confirmed via
logs and the new duration/notify metrics (test artifacts cleaned up
afterwards). One pre-existing behavior observed, not caused by this
batch: the local LLM's 60s default client timeout can fail the first
analysis after the model server has been idle (cold model load); the
retry lands on a warm model. Fixed properly in v1.2.1 via
`summarizer.timeout_sec` — set it above the cold-load time (e.g. 180).

Started as a subcommand of a larger CLI project; this repo is that logic
extracted and trimmed down to just what the service needs (no CLI, REPL, or
unrelated routing/session code came along).
