# RAG

[← Back to the README](../README.md)

## RAG: grounding the summary in past incidents

Optional, and off by default. When enabled, victoria-gateway embeds each new
alert and searches a Postgres+pgvector store for similar past incidents,
inserting whatever it finds into the prompt as reference context (both the
local and any escalated cloud call see it).

### The shape of this RAG, and its edges

If you've come in expecting document-RAG concerns — chunk size, overlap,
splitting strategy — this doesn't have any of that, on purpose. Each row in
`incidents` is one past alert: an alert name, a host, and a few hundred
characters of log/summary text. There's no long document to split, so
there's nothing to chunk.

What it does instead, deliberately:

- **Query and stored text are built the same shape.** `rag.BuildQueryText`
  is used for both what gets embedded when a record is captured and what
  gets embedded when a new alert is searched for — a query and the records
  it's meant to match need to look like the same *kind* of text for cosine
  similarity to mean anything. Field labels in that text are plain
  `key=value` ASCII tokens, not natural-language words, so the repo works
  the same whether `embedding_model` is a multilingual model or not.
- **Log context is the last N lines, not the first.** An incident's log
  excerpt is truncated to the most recent lines — the error is usually at
  the tail, not the head.
- **Only Confirmed records are retrieved.** Pending (unconfirmed, auto-
  captured) records are excluded from `Search` — an LLM's own guess isn't
  ground truth, and surfacing it as a "similar past incident" risks
  reinforcing a wrong guess.
- **Two thresholds, on purpose different.** `top_k` controls how many
  records the *summarizer prompt* sees (a weak match is still useful
  context for a model). `similarity_threshold` separately gates what a
  *human* sees in a notification (a weak match shown to a person reads as
  a claim, not a hint) — see [Similar incidents in
  notifications](incidents-ui.md#similar-incidents-in-notifications-and-the-incidents-pages).
- **A known, unresolved asymmetry.** The text embedded when a record is
  *captured* is built from the LLM's analysis summary (richer, written
  after investigation); the text embedded when a new alert is *queried*
  is built from Alertmanager's own (usually terse, templated)
  `description`/`summary` annotation. That's deliberate — the stored side
  is meant to be the more useful, information-dense half — but it rests on
  an unverified assumption that the two stay close enough in vector space
  for cosine similarity to still connect them. If your alerts' Alertmanager
  descriptions are very short relative to your summarizer's output, this is
  worth measuring for your own data before trusting retrieval quality.

What this means for scale: at home-lab volume (tens to low hundreds of
confirmed incidents), none of the usual document-RAG tuning knobs —
reranking, hybrid search, HNSW `ef_search`/`m` tuning — are worth adding.
`schema.sql` builds the HNSW index with pgvector's defaults, and at this
scale recall is not the bottleneck. If you're running this against a much
larger incident history (many thousands of confirmed rows), HNSW recall
under default parameters is where you'd start looking — but that's a
decision for whoever has that data and that failure mode in front of them,
not something this repo should preemptively build in.

**One failure mode is worth calling out specifically because it's silent.**
pgvector enforces the `embedding` column's *dimension*, not which model
produced a given vector. Swap `rag.embedding_model` to a different model
(same output dimension, or the same model name re-released with different
weights) and every write and read still succeeds — old rows just live in a
different coordinate space than new queries, so `Search` keeps returning
results, they're just increasingly meaningless, and nothing about that
errors. Every row records the `embedding_model` that actually produced its
vector, and victoria-gateway checks this at startup: if any row's recorded
model doesn't match what's currently configured (including rows from before
this column existed, which read as unknown), it logs a warning naming which
rows are affected. It's a warning, not a hard failure — you may already be
mid-migration — but it's the only thing standing between a silent model
swap and slowly-degrading answers nobody notices.

**Measuring retrieval: `cmd/rag-eval`.** The asymmetry above and any
change of `embedding_model`, `top_k` or `similarity_threshold` can be
checked with a number instead of by feel. `rag-eval` is read-only against
the RAG database and only calls the embedding endpoint. It takes every
Confirmed record as a query (leave-one-out: the record itself is dropped
from its own results) and counts a hit when another record with the same
alert name comes back in the top K:

```sh
go run ./cmd/rag-eval \
  --postgres-dsn "$VICTORIA_GATEWAY_RAG_DSN" \
  --embedding-endpoint http://llm-host:1234 --embedding-model bge-m3 \
  --top-k 3 --threshold 0.75          # add --min-recall 0.8 to gate on it, --json for machines
```

It prints recall@K, recall@K at or above the threshold (what a
notification would actually show), the mean best similarity to the same
alert versus to other alerts (the gap is how well the embedding tells them
apart), and every miss with what came back instead. Records whose alert
name occurs only once have nothing to find and aren't counted. Unlike the
startup check, a model mismatch is fatal here: if any row was embedded
with a known model other than `--embedding-model`, it exits 2 without a
number, since scores across models mean nothing. Rows from before the
`embedding_model` column only get a note. Exit 1 means recall fell below
`--min-recall`. One limit: a live query embeds the alert's description
annotation, which isn't stored, so the stored summary stands in for it;
treat the result as an upper bound on live recall.

No Postgres already running? `deploy/rag-quickstart/` has a
`docker-compose.yml` that stands up pgvector and applies `schema.sql`
automatically — `cd deploy/rag-quickstart && docker compose up -d` gets you
a `postgres_dsn` to paste below in about a minute, no manual pgvector
package install needed.

```yaml
rag:
  enabled: true
  postgres_dsn: "postgres://user:pass@host:5432/dbname"
  embedding_endpoint: "http://your-llm-host:1234"   # OpenAI-compatible /v1/embeddings
  embedding_model: "bge-m3"
  top_k: 3   # optional, defaults to 3
```

Setup, once, before turning this on:

1. Install the pgvector extension on the Postgres server itself (an OS/apt
   package — `CREATE EXTENSION` alone won't work if the extension binary
   isn't installed).
2. Run `pkg/rag/schema.sql` against the target database. It defaults the
   embedding column to `vector(1024)`, matching `bge-m3`'s output dimension
   — if you use a different embedding model, check its dimension and edit
   the column definition before running the migration.
3. Point `embedding_endpoint`/`embedding_model` at wherever that model is
   served (the same LM Studio/Ollama/vLLM instance `summarizer` uses is
   fine, as long as it also has an embedding model loaded).

**Only Confirmed records are ever retrieved.** Every analyzed alert gets
captured as a Pending record automatically (no config needed beyond `rag`
itself) — but Pending records don't show up in Search, because an LLM's
own guess about an alert isn't confirmed truth, and retrieving unconfirmed
guesses risks a wrong one getting repeated later. A record only becomes
Confirmed, and therefore retrievable, once a human attaches a real
resolution. Two ways to do that:

**Manually**, any time, for any record (whether or not it came from an
auto-capture):

```bash
victoria-gateway note --id 42 --resolution "舊測試機殘留的 scrape target，機器已下線，從 node.yml 拿掉了"

# or, for an incident that predates capture / was never auto-captured:
victoria-gateway note \
  --alert-name "InstanceDown" --host "192.0.2.7" \
  --resolution "舊測試機殘留的 scrape target，機器已下線，從 node.yml 拿掉了"
```

`--resolution` is always required, and either `--id` (confirms an existing
Pending record) or `--alert-name` (creates a new Confirmed one from
scratch) must be given.

**Automatically, via Gitea or GitHub**, if you add a `gitea` or `github`
block (configure at most one — having both set is a startup error):

```yaml
rag:
  enabled: true
  postgres_dsn: "postgres://user:pass@host:5432/dbname"
  embedding_endpoint: "http://your-llm-host:1234"
  embedding_model: "bge-m3"
  gitea:
    endpoint: "https://your-gitea-instance"
    token: "..."          # needs write:issue scope on the target repo
    owner: "your-username"
    repo: "victoria-gateway-incidents"   # a dedicated repo, not the code repo
```

or, on GitHub instead:

```yaml
rag:
  enabled: true
  postgres_dsn: "postgres://user:pass@host:5432/dbname"
  embedding_endpoint: "http://your-llm-host:1234"
  embedding_model: "bge-m3"
  github:
    # endpoint: ""   # optional, defaults to https://api.github.com; set for GitHub Enterprise Server
    token: "..."          # needs the "issues" repo permission on the target repo
    owner: "your-username"
    repo: "victoria-gateway-incidents"   # a dedicated repo, not the code repo
```

With either set, every analyzed alert also files an issue (title = alert
name + host, body = the analysis) alongside the Pending record it's linked
to. Investigate as normal; before closing the issue, leave one comment
describing what it actually was — that's what gets pulled back as the
resolution. Then run:

```bash
victoria-gateway sync
```

`sync` checks every Pending record with a linked issue, and for any issue
that's since closed, reads its last comment in as the resolution and marks
the record Confirmed. It's meant to run on a schedule (cron), not stay
running — one pass, then exit. An issue closed with no comment is left
Pending; there's nothing to confirm it with, and `note --id` still works on
it by hand later.

That leaves two independent ways to confirm a record — the `/pending/{id}`
web form, or closing the linked issue yourself — and by default they don't
talk to each other: confirming via the web form only writes to the
database, the issue stays open until `sync` or someone notices. Set
`rag.close_issue_on_web_confirm: true` to keep them in sync in that
direction too: confirming via `/pending/{id}` then also closes the linked
issue, posting the typed-in resolution as the closing comment. Off by
default — some setups deliberately want the issue tracker to stay the
single source of truth (e.g. an existing on-call process built around
"closing the issue is the confirmation"), and this toggle exists so the web
form doesn't quietly become a second one behind their back. A failure to
reach the tracker here is logged, not surfaced to whoever just confirmed
(they have no tracker credentials to act on it anyway) — the database
confirmation already succeeded and is never rolled back for it; the issue
just stays open until the next `sync` tick or a manual close.

```yaml
rag:
  close_issue_on_web_confirm: true   # optional, defaults to false
```

**Real-time sync via webhook.** `sync` only runs when its cron job fires —
however often that's scheduled (commonly every 30 minutes), that's the
worst-case lag between closing an issue and the database/notifications/
Grafana reflecting it. Configuring a
`webhook_secret` under `gitea:` or `github:` turns on an endpoint that
resyncs the one issue that just closed, immediately:

```yaml
rag:
  gitea:
    # ...endpoint/token/owner/repo as above...
    webhook_secret: "..."   # enables POST /webhook/gitea-issues
  # or, symmetrically:
  # github:
  #   webhook_secret: "..."   # enables POST /webhook/github-issues
```

Each endpoint is disabled (404s unconditionally) unless its `webhook_secret`
is set, and verifies every request against it before doing anything else:
Gitea's `X-Gitea-Signature` header (hex HMAC-SHA256 of the raw body) or
GitHub's `X-Hub-Signature-256` header (`sha256=` + hex HMAC-SHA256),
matching each tracker's own documented scheme. Only the `issues` event's
`closed` action triggers a resync; anything else (opened, edited, reopened,
a non-issue event) is accepted and ignored. Register it on the *issues*
repo (`rag.gitea.repo`/`rag.github.repo` — the dedicated repo issues get
filed to, not the code repo) pointing at
`http://<this-host>:<port>/webhook/gitea-issues` (or `/webhook/github-issues`),
subscribed to the "Issues" event, with the same secret configured above.

`sync` isn't replaced by this — it keeps running as the fallback for any
delivery the webhook missed (the service was down, the request timed out,
network hiccup) or for issues closed before the webhook was ever set up.
If both `close_issue_on_web_confirm` and a webhook are enabled, confirming
via the web form closes the issue, which then fires the webhook back at
this same service — handled as an expected no-op (the record is already
Confirmed by then), not an error, so the two features don't chase each
other in a loop.

Retrieval and capture failures (embedding endpoint down, Postgres or the
issue tracker unreachable) are logged and treated as "skip this part" rather
than failing the alert — none of RAG is a dependency the core summarizer
needs to stay up.

Setup, once, before turning `rag.enabled` on:

1. Get a Postgres with the pgvector extension available. Easiest path:
   `cd deploy/rag-quickstart && docker compose up -d` (uses the
   `pgvector/pgvector` image, which ships the extension binary preinstalled,
   and applies `schema.sql` automatically on first start). Otherwise, install
   the pgvector extension on your existing Postgres server yourself (an
   OS/apt package — `CREATE EXTENSION` alone won't work if the extension
   binary isn't installed) and run `pkg/rag/schema.sql` against the target
   database by hand (already-deployed databases from before the
   Pending/Confirmed split should run `pkg/rag/migrate_0001_pending_status.sql`
   instead, and databases from before the `embedding_model` column existed
   should also run `pkg/rag/migrate_0002_embedding_model.sql` — both upgrade
   an existing `incidents` table in place, a fresh install needs neither).
   Both schema files default the embedding column to `vector(1024)`, matching
   `bge-m3`'s output dimension — if you use a different embedding model,
   check its dimension and edit the column definition before running either
   one.
2. Point `embedding_endpoint`/`embedding_model` at wherever that model is
   served (the same LM Studio/Ollama/vLLM instance `summarizer` uses is
   fine, as long as it also has an embedding model loaded).
3. If using Gitea or GitHub capture, create a dedicated repo for issues
   first (don't reuse the code repo) and generate a token scoped to
   `write:issue` (Gitea; plus `write:repository`/`write:user` if creating
   the repo via the API too, as opposed to the web UI) or the `issues` repo
   permission (GitHub, fine-grained PAT).
