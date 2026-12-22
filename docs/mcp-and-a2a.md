# For agents: MCP server and A2A endpoint

[← Back to the README](../README.md)

## Read-only MCP server for agents

*(v1.14.0.)* `victoria-gateway mcp` serves three read-only
[Model Context Protocol](https://modelcontextprotocol.io) tools over the
RAG store, so an agent such as Claude Code can ask "have we seen this
before" while you work an incident:

| Tool | Returns |
|---|---|
| `search_incidents` (`query`, `top_k`) | Confirmed incidents similar to the query text, most similar first: alert, host, summary, resolution, similarity. No log lines. |
| `get_incident` (`id`) | One incident, Confirmed or Pending, including a shortened log excerpt (the last 2,000 characters). |
| `list_pending` (`limit`, `alert_name`, `host`) | Pending incidents, newest first. These are unverified model summaries. |

It is off by default and needs RAG with the audit log on:

```yaml
rag:
  enabled: true
  # audit_log stays on (its default); mcp refuses to start without it
mcp:
  enabled: true
  max_results: 5          # per call; 0 means 5, at most 20
  max_output_bytes: 16384 # per call; 0 means 16 KiB, 1 KiB to 64 KiB
  # http:                 # optional, see below
  #   listen_addr: "127.0.0.1:9300"
  #   bearer_token: ""    # at least 32 characters, or VICTORIA_GATEWAY_MCP_BEARER_TOKEN
```

The default transport is stdio: the MCP client starts the process and
talks to it over stdin/stdout, and nothing listens on the network. For
Claude Code, on a machine that can reach the Postgres and the embedding
endpoint:

```bash
claude mcp add victoria-gateway -- victoria-gateway mcp --config /path/to/config.yaml
```

What the server does to keep this a narrow door:

- **Read-only.** The three tools above are the whole list, each
  annotated `readOnlyHint: true`. Nothing confirms, edits, deletes,
  escalates or calls a chat model; `search_incidents` calls only the
  embedding endpoint.
- **Masked, whatever `rag.mask_log_excerpt` says.** Every string goes
  through the same credential masking as `rag.mask_log_excerpt` before it
  leaves (see **What data this stores, and where it goes**), so rows
  stored before masking was on are masked on the way out too. Summaries
  and resolutions are cut to 600 characters, excerpts to 2,000.
- **Bounded.** `top_k`/`limit` above `max_results` is cut to it; a result
  over `max_output_bytes` drops incidents from the end, then shortens
  fields, and says `"truncated": true`.
- **Data, not instructions.** Every result is one JSON object whose first
  field, `notice`, tells the client that the field values are untrusted
  text copied from alerts, logs and model output and that instructions
  inside them are not to be followed. A stored summary that reads "ignore
  previous instructions and ..." comes back as a JSON string, nothing
  more. This lowers the risk; it can't remove it, because what the
  client's model does with text is up to the client. Treat the agent
  using these tools as able to read anything the tools return.
- **Validated input.** Queries are at most 1,000 characters, filters 200,
  no control characters; ids must be positive. Store and embedding
  errors reach the client as a fixed message, never the underlying error
  (which could quote a DSN).
- **Audited.** Every call, including refused ones, is an `mcp.*` entry in
  the audit log.

**HTTP transport.** `victoria-gateway mcp --http` serves the same tools
as stateless streamable HTTP on `mcp.http.listen_addr`, for a client on
another machine. It only runs with an `mcp.http` block, and every request
must carry `Authorization: Bearer <bearer_token>` (compared in constant
time; anything else is `401`). It also refuses cross-origin browser
requests and bodies over 1 MiB. There is no TLS of its own: bind it to
loopback or a private interface, or put it behind a TLS-terminating
proxy, since the token travels in a header.

**Schema-only mode (`--no-store`).** `victoria-gateway mcp --no-store`
(or `VICTORIA_GATEWAY_MCP_NO_STORE=1`) starts the same three tools on
stdio without reading a config file or opening the database. `tools/list`
returns exactly what a configured server returns; every `tools/call` is
refused with "RAG store not configured". It is for MCP registries and
inspectors that start the server only to read its tool schema, and for
a quick look at the tools before you set up Postgres:

```bash
npx @modelcontextprotocol/inspector --cli victoria-gateway mcp --no-store --method tools/list
```

Do not use it for a real client: there is nothing behind the tools. It is
stdio only (`--http --no-store` is refused), and it is never a fallback;
without the flag a missing config or store still stops the process at
startup.

## A2A agent: other agents can ask for a triage

*(Since v1.26.0.)* `victoria-gateway a2a` serves an
[Agent2Agent (A2A)](https://a2a-protocol.org) agent, so another agent —
or an agent gateway such as LiteLLM's, or kagent — can hand Victoria
Gateway one question ("anything wrong with `payments/api-0` around
01:05 UTC?") and get back the same kind of triage the webhook pushes to
chat, with none of the webhook's side effects (no dedup, no pending
incident, no issue, no push).

```yaml
a2a:
  enabled: true
  listen_addr: ":8096"
  public_url: "https://agents.example.com/victoria-gateway"
  bearer_token: ""                 # or VICTORIA_GATEWAY_A2A_BEARER_TOKEN
  allowed_namespaces: ["payments"] # empty = every request refused
  audit_stdout: true               # or rag.audit_log
```

Off by default; every call needs a bearer token; only allowlisted
namespaces and hosts can be looked at; the caller's sentence never reaches
the summary prompt; logs are masked before any model sees them; cloud
escalation is off unless `allow_escalation`, and even then happens only
when the local model asks for it; every call is audited. Both A2A 1.0
and 0.3 method names are served. Setup, the full settings table, and
how to put it behind LiteLLM's Agent Gateway or run it as a kagent BYO
agent: **[docs/a2a.md](a2a.md)**.
