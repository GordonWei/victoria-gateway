# A2A agent: let other agents ask Victoria Gateway (experimental)

`victoria-gateway a2a` serves an [Agent2Agent (A2A)](https://a2a-protocol.org)
agent. Another agent — a coding assistant, an incident bot, an agent
platform such as kagent — sends one question ("is something wrong with
`payments/api-0` around 01:05 UTC?"), and gets back the same kind of log
triage the webhook pushes to chat: a summary, a confidence, optionally the
masked error lines, and similar past incidents.

> **Experimental.** The skill names, input fields and the shape of the
> structured result may still change between minor versions.

It is a third entry point to the same binary and the same config:

```mermaid
flowchart LR
    AM(["Alertmanager /<br/>other alert sources"]) -->|webhook| SERVE["serve"]
    MCPC(["MCP client<br/>(Claude Code …)"]) -->|tools| MCP["mcp"]
    AG(["another agent /<br/>agent gateway"]) -->|A2A| A2A["a2a"]

    subgraph CORE["shared core"]
        direction TB
        L["query logs<br/>errors first"] --> M["mask"] --> R["similar past<br/>incidents (RAG)"] --> S["local model<br/>summary"]
    end

    SERVE --> CORE
    A2A --> CORE
    MCP --> R
    SERVE -->|"dedup · capture · issue · push"| OUT(["Telegram / Slack /<br/>tracker"])
    A2A -->|"Task result only,<br/>no side effects"| AG

    classDef trigger fill:#8ecae6,stroke:#0b5f7a,stroke-width:1.5px,color:#03045e;
    classDef gateway fill:#95d5b2,stroke:#2d6a4f,stroke-width:1.5px,color:#1b4332;
    classDef llm fill:#cdb4db,stroke:#5a189a,stroke-width:1.5px,color:#3c096c;
    classDef output fill:#ffafcc,stroke:#c9184a,stroke-width:1.5px,color:#590d22;
    class AM,MCPC,AG trigger;
    class SERVE,MCP,A2A,L,M,R gateway;
    class S llm;
    class OUT output;
    style CORE fill:#eafaf1,stroke:#2d6a4f,stroke-width:1.5px;
```

The A2A path does **not** deduplicate, store a pending incident, open an
issue or push a notification: a question from an agent is not an alert.
It runs as its own process (`victoria-gateway a2a`), on its own port, so a
burst of agent questions cannot take the webhook down with it.

## How a call goes

```mermaid
sequenceDiagram
    participant C as Caller agent
    participant G as Gateway (LiteLLM, …)
    participant V as victoria-gateway a2a
    participant L as Log store
    participant M as Local model
    participant X as Cloud model
    C->>G: SendMessage (gateway key)
    G->>V: GET /.well-known/agent-card.json
    G->>V: SendMessage (Authorization: Bearer <static token>)
    V->>V: caller · skill · rate limit · extract fields · allowlist
    V->>L: logs for namespace/pod or host, time window
    V->>M: summarize (masked logs, never the caller's sentence)
    opt local model asks for escalation and a2a.allow_escalation
        V->>X: same masked input
    end
    V-->>G: Task completed + artifact (text + JSON)
    G-->>C: result
    C->>G: GetTask (optional, later)
    G->>V: GetTask
```

## Turning it on

```yaml
summarizer:                 # required: A2A always runs the local model first
  endpoint: "http://local-llm:8080"
  model: "your-model"
loki:
  endpoint: "http://loki:3100"

a2a:
  enabled: true
  listen_addr: ":8096"
  public_url: "https://agents.example.com/victoria-gateway"   # what the Agent Card advertises
  bearer_token: ""          # ≥32 chars, or VICTORIA_GATEWAY_A2A_BEARER_TOKEN
  allowed_namespaces: ["payments", "checkout"]   # empty = refuse everything
  allowed_hosts: []
  audit_stdout: true        # or keep rag.audit_log on; one of the two is required
```

```bash
victoria-gateway a2a --config /etc/victoria-gateway/config.yaml
```

Check it:

```bash
curl -s http://localhost:8096/.well-known/agent-card.json | jq .name

curl -s http://localhost:8096/ \
  -H "Authorization: Bearer $VICTORIA_GATEWAY_A2A_BEARER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{
        "messageId":"m1","role":"ROLE_USER",
        "parts":[{"text":"namespace=payments pod=api-0 around 01:05 UTC, last 30 minutes"}]}}}' \
  | jq '.result.task.status.state, .result.task.artifacts[0].parts[0].text'
```

An A2A 0.3 client can send `message/send` with the same body shape it
always used; both protocol versions' method names are served on the same
URL (see **Protocol** below).

### All settings

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Off: the subcommand refuses to start. |
| `listen_addr` | `:8096` | Must differ from `listen_addr` and `mcp.http.listen_addr`. |
| `public_url` | `http://localhost<listen_addr>` | Base URL in the Agent Card. Set it to the gateway's URL so callers never learn the internal address. |
| `bearer_token` | — | Token of the implicit caller `default`, allowed every skill. |
| `callers[]` | — | Named callers: `name`, `bearer_token` or `bearer_token_env`, `skills` (empty = all). At least one of `bearer_token`/`callers` is required. |
| `identity_header` | — | `name` of a header carrying the end user as asserted by a gateway, and `trusted_callers` allowed to send it. Recorded in the audit log only; never used to authorize. |
| `allowed_namespaces` | `[]` | Kubernetes namespaces a caller may ask about. |
| `allowed_hosts` | `[]` | Hosts (or the host part of `host:port`) a caller may ask about. |
| `default_lookback_minutes` | `15` | Window either side of the asked-about time when none is given. |
| `max_lookback_minutes` | `60` | Cap on the asked-for window (at most 1440). |
| `include_log_excerpt` | `false` | Return the masked error lines. |
| `max_excerpt_runes` | `2000` | Cap on that excerpt (at most 2000). |
| `allow_escalation` | `false` | Let a triage go to the route's escalation target — only when the local model asks. |
| `max_escalations_per_hour` | `10` | This process's own hourly cap on A2A escalations. |
| `model_extraction` | `true` | When the fixed patterns find no namespace or host, ask the local model to extract them (the answer is checked against the allowlists). |
| `max_concurrent` | `2` | Triages running at once (at most 16). |
| `max_requests_per_minute` | `30` | New tasks per caller per minute; negative disables. |
| `max_tasks` | `200` | Finished tasks kept in memory for `GetTask`; oldest dropped first. |
| `task_timeout_sec` | `180` | Bound on one triage (at most 900). |
| `audit_stdout` | `false` | One JSON line per call on stdout, for deployments without the RAG Postgres. |

## Skills

| Skill (`metadata.skillId`) | Input | Output |
|---|---|---|
| `triage_alert` (default) | An Alertmanager alert or webhook payload as JSON (text or data part), plain fields (`namespace`, `pod`, `container`, `host`, `time`, `lookback_minutes`), or a sentence. | Text summary + JSON: `summary`, `confidence`, `analyzed_by`, `escalation`, `log_window`, `log_lines`, `error_lines`, `log_excerpt` (if enabled), `similar_incidents`, `extracted_by`. |
| `search_incidents` (needs `rag.enabled`) | A short description. | The three most similar confirmed incidents with their resolutions, masked, in the same envelope as the MCP tool. |

The task ends `TASK_STATE_COMPLETED` with one artifact, `TASK_STATE_REJECTED`
when the request is refused (namespace not allowlisted, nothing to look
at, a time in the future…) with the reason as the status message, or
`TASK_STATE_FAILED` with a short, fixed reason (log store or model down).
Calls are blocking by default (the result comes back in the `SendMessage`
response, typically 10–60 s); `configuration.returnImmediately: true` returns
the task at once for `GetTask` later.

## What keeps this a narrow door

- **Authenticated.** Every JSON-RPC call needs `Authorization: Bearer`,
  compared in constant time against every caller. The Agent Card is
  public (gateways and registries fetch it without credentials) and
  says nothing a caller could use to reach logs.
- **Per-skill callers.** A caller limited to `search_incidents` gets
  `permission denied` for `triage_alert`. Tasks belong to their caller;
  another caller asking for a task id gets `task not found`.
- **Allowlisted scope.** Only `allowed_namespaces` / `allowed_hosts` can
  be queried; both empty refuses everything. A namespace that isn't
  listed is refused — the request is never widened to "the whole host".
  The window is capped (`max_lookback_minutes`), may not be in the
  future and not more than 30 days back.
- **The caller's words never reach the summary prompt.** Fields are
  pulled out of the message with fixed patterns, each value checked
  against a strict name shape, and the summarizer sees only those fields
  and the logs. A JSON alert's annotations are dropped for the same
  reason. Only when the patterns find nothing (and `model_extraction` is
  on) does the sentence go to a separate, tiny extraction prompt whose
  JSON answer is re-validated against the allowlists like any other
  input.
- **Masked.** Logs are masked before they reach any model, whatever
  `rag.mask_log_excerpt` says; the excerpt is masked again and cut to
  2,000 characters; model output is masked on the way out.
- **Data, not instructions.** The text part says the content is untrusted
  data from logs and model output, and the JSON part carries a `notice`
  field saying the same, as the MCP server does.
- **Bounded spend.** Cloud escalation is off by default. On, it happens
  only when the local model itself asks for it: `escalation.always_cloud`
  and the judge are not applied to A2A requests, and a caller cannot ask
  for the cloud. `max_escalations_per_hour` caps it per process, and an
  escalation target's `allowed_sources` can list or leave out `a2a`.
- **Bounded load.** `max_concurrent`, a per-caller `max_requests_per_minute`,
  `task_timeout_sec`, a 256 KiB body cap, and at most `max_tasks` tasks in
  memory.
- **Audited.** Every call — refused, failed or done, including requests
  with a wrong token — is an `a2a.*` audit entry: actor `a2a:<caller>`,
  what was looked at, the window, how the fields were extracted, which
  model answered, the gateway trace id (`X-LiteLLM-Trace-Id`) and the
  asserted end user, if any. Use the trace id to match a call with the
  gateway's own logs, which know which key made it.
- **Observable.** `GET /metrics` on the A2A port (same bearer token)
  exposes `victoria_gateway_a2a_requests_total{method,caller,skill,result}`;
  each task logs one line with task id, caller, skill and result.

Task state lives in memory: a restart forgets finished tasks. Streaming
and push notifications are not offered (`capabilities.streaming: false`);
follow-up messages on an existing task are refused — send a new message.

## Protocol

JSON-RPC over HTTP at `POST /`, built on the official Go SDK
([a2a-go](https://github.com/a2aproject/a2a-go) v2). A2A 1.0 method names
(`SendMessage`, `GetTask`, `ListTasks`, `CancelTask`) and 0.3 names
(`message/send`, `tasks/get`, `tasks/cancel`) are both accepted; the
response uses the matching version's shapes. A request without an
`A2A-Version` header is read as the version its method name belongs to.
The Agent Card at `/.well-known/agent-card.json` (and the older
`/.well-known/agent.json`) is a union of the 1.0 and 0.3 card formats.

## Integration: LiteLLM Agent Gateway

LiteLLM (1.96 or later) can front A2A agents: callers use a LiteLLM key,
LiteLLM checks the key may use the agent, logs and meters the call, and
forwards it with headers only the admin sees.

1. Register the agent through the API (or the Admin UI, *Agentic › Agents*).
   Put the VG token in **static headers with the literal value** —
   `os.environ/…` is **not** resolved in agent headers (the agent receives
   the text as written):

   ```bash
   curl -s "$LITELLM/v1/agents" -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
     -H 'Content-Type: application/json' -d @- <<EOF
   {"agent_name": "victoria-gateway",
    "agent_card_params": {"name": "Victoria Gateway", "url": "http://victoria-gateway:8096", "protocolVersion": "1.0"},
    "litellm_params": {"static_headers": {"Authorization": "Bearer $VG_A2A_TOKEN"}}}
   EOF
   ```

   `PATCH /v1/agents/{id}` replaces `static_headers` as a whole: send every
   header again when changing one.
2. LiteLLM fetches the Agent Card **before every call, with the static
   headers**. The card endpoint is public, so this just works; if the
   card can't be fetched LiteLLM answers `500 no compatible transports
   found`.
3. Set `PROXY_BASE_URL` on LiteLLM so the interface URL it hands to
   callers is its own public address.
4. **Give every LiteLLM key an explicit agent list.** A key without
   `object_permission.agents` may call *every* agent, including one
   restricted only to models. Keys meant for VG list it; all others list
   their own agents (or none):

   ```bash
   curl -s "$LITELLM/key/generate" -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
     -d '{"key_alias":"oncall-bot","object_permission":{"agents":["<victoria-gateway agent_id>"]}}'
   ```
5. Call it as an A2A agent (`/a2a/victoria-gateway`, pass
   `metadata.skillId` to pick a skill), or as a model:
   `model="a2a/victoria-gateway"` on `/chat/completions`.
6. LiteLLM sends `X-LiteLLM-Trace-Id` and `X-LiteLLM-Agent-Id`, which VG
   writes into its audit log. It does **not** forward which key or user
   made the call; that stays in LiteLLM's logs, matched by trace id.

If LiteLLM stores prompts (`store_prompts_in_spend_logs`) or sends traces
to Langfuse or similar, the triage result — summary and, if enabled, the
masked error lines — is kept there too. When `allow_escalation` sends to
a cloud model through another LiteLLM, that LiteLLM's logging applies to
the escalation prompt.

**Behind a plain reverse proxy (Envoy, NGINX…)**: route `/.well-known/*`
without auth if you like, keep `POST /` behind the bearer, and raise the
route timeout — Envoy's default 15 s is shorter than a typical triage.

## Integration: kagent (BYO agent)

[kagent](https://kagent.dev) can run VG as a *bring-your-own* agent: kagent
creates the Deployment and a Service on port 8080 from an `Agent` resource,
and lists the agent in its UI.

```yaml
apiVersion: kagent.dev/v1alpha2
kind: Agent
metadata:
  name: victoria-gateway
  namespace: vg
spec:
  type: BYO
  description: Read-only log triage (A2A). Ask about a namespace/pod or host and a time.
  byo:
    deployment:
      image: ghcr.io/example/victoria-gateway:vX.Y.Z   # your build
      cmd: victoria-gateway
      args: ["a2a", "--config", "/etc/victoria-gateway/config.yaml"]
      env:
        - name: VICTORIA_GATEWAY_A2A_BEARER_TOKEN
          valueFrom: {secretKeyRef: {name: victoria-gateway, key: a2a-bearer-token}}
      volumes:
        - name: config
          configMap: {name: victoria-gateway-config}
      volumeMounts:
        - {name: config, mountPath: /etc/victoria-gateway, readOnly: true}
```

with `a2a.listen_addr: ":8080"` in the config, since kagent's Service
targets 8080. Things to know:

- kagent's own A2A proxy and its in-cluster *Agent* tool call the agent
  without VG's bearer token, so those calls get `401` unless you give
  them a caller (if your kagent version can add a header) — by design, if
  every call should go through a gateway that holds the token.
- Older kagent releases (0.10.x) can only use agents defined as `Agent`
  resources as tools, addressed directly; they cannot call a remote A2A
  agent through LiteLLM. Check your version before relying on either path.
- Put a NetworkPolicy on the namespace so only the gateway can reach port
  8080, and the pod can reach only the log store, the model endpoints
  and DNS.

## Not yet

- OIDC/JWT bearer validation (for gateways that only speak OAuth, such
  as some cloud agent registries) — planned; static bearer only today.
- Streaming progress, push notifications, and task state that survives a
  restart.
