# Architecture

The overview image in the README is the same diagram used in the
[introduction post](https://www.kmp.tw/post/victoria-gateway-intro/).
Below is the same flow as a Mermaid diagram, kept here because it renders as
text on GitHub and is easy to edit.

```mermaid
flowchart TB
    SRC["<b>Alert sources</b><br/>Alertmanager · Grafana · CloudWatch · Cloud Monitoring<br/>Azure Monitor · PagerDuty · any JSON webhook"]

    subgraph VG["Victoria Gateway — one Go binary"]
        direction TB
        V1["Intake<br/><i>auth · dedup · maintenance windows</i>"]
        V2["Fetch the logs around the alert<br/><i>errors first</i>"]
        V3["Find similar confirmed incidents<br/><i>optional — RAG</i>"]
        V4["First triage by a local LLM<br/><i>any OpenAI-compatible model</i>"]
        V5{"Escalate?<br/><i>rules · model flag · judge</i>"}
        V1 --> V2 --> V3 --> V4 --> V5
    end

    LOGS[("<b>Logs</b><br/>Loki · Elasticsearch/OpenSearch<br/>CloudWatch · Cloud Logging · Docker")]
    MEM[("<b>Confirmed memory</b><br/>Postgres + pgvector")]
    CLOUD["<b>Cloud model or agent</b> — hard cases only<br/>Gemini · Anthropic · Bedrock<br/>Azure OpenAI · AWS DevOps Agent"]
    OUT["<b>People</b><br/>Telegram · Slack · webhook<br/>Gitea / GitHub issue"]
    AG["<b>Other agents</b><br/>MCP — read-only incident search<br/>A2A — ask for a triage"]

    SRC -->|webhook| V1
    V2 <-.-> LOGS
    V3 <-.-> MEM
    V5 -->|no| OUT
    V5 -->|yes| CLOUD
    CLOUD --> OUT
    OUT -.->|a human confirms the fix| MEM
    AG <-.->|for agents| VG

    classDef src fill:#8ecae6,stroke:#0b5f7a,stroke-width:1.5px,color:#03045e;
    classDef vg fill:#95d5b2,stroke:#2d6a4f,stroke-width:1.5px,color:#1b4332;
    classDef store fill:#dee2e6,stroke:#495057,stroke-width:1.5px,color:#212529;
    classDef cloud fill:#ffd166,stroke:#b07d1a,stroke-width:1.5px,color:#5c3d05;
    classDef out fill:#ffafcc,stroke:#c9184a,stroke-width:1.5px,color:#590d22;
    classDef agent fill:#cdb4db,stroke:#5a189a,stroke-width:1.5px,color:#3c096c;

    class SRC src;
    class V1,V2,V3,V4,V5 vg;
    class LOGS,MEM store;
    class CLOUD cloud;
    class OUT out;
    class AG agent;

    style VG fill:#eafaf1,stroke:#2d6a4f,stroke-width:1.5px,color:#1b4332;
```
