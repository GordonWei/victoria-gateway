# Quickstart: victoria-gateway on Amazon EKS, from nothing

Everything needed to watch one alert go all the way through — a pod
crash-loops, Prometheus notices, Alertmanager sends the webhook,
victoria-gateway pulls that pod's logs from Loki, a small model in the
cluster writes a first pass, Claude on Bedrock writes the real analysis,
and the result lands in Telegram — on a cluster you create and delete in
one sitting.

```
demo pod crash-loops
  → Prometheus rule (alert-rule.yaml) → Alertmanager
  → victoria-gateway ── Loki (logs, shipped by Alloy)
                     ── Ollama qwen2.5:1.5b in the cluster (first pass)
                     ── Claude Haiku 4.5 on Bedrock, via EKS Pod Identity
  → Telegram
```

If you already run Alertmanager and Loki, you don't need this — see
`deploy/k8s/README.md` (or the docker-compose path) and point your own
Alertmanager at the gateway. This directory is for trying the whole loop
without one.

## What it costs, and what it leaves behind

Two `t4g.large` nodes plus the EKS control plane, in a VPC with no NAT
gateway — roughly US$0.25–0.30 an hour in us-east-1 while it's up, plus
a few cents of Bedrock calls. Nothing uses an EBS volume (every component
here keeps its data in `emptyDir`), so step 9 leaves no volumes behind.
Delete it the same day.

| File | What it is |
|---|---|
| `cluster.yaml` | eksctl config: 2 Graviton nodes, public subnets, no NAT, Pod Identity for Bedrock |
| `monitoring-values.yaml` | kube-prometheus-stack trimmed to Prometheus + Alertmanager + kube-state-metrics, with a route to the gateway |
| `loki-values.yaml` | Loki as a single pod on `emptyDir` |
| `alloy-values.yaml` | Grafana Alloy shipping pod logs to Loki with `namespace`/`pod`/`container` labels |
| `ollama.yaml` | Ollama on CPU with `qwen2.5:1.5b` |
| `demo-app.yaml` | A pod that logs a database error and exits — the thing that breaks |
| `alert-rule.yaml` | `VGQuickstartCrashLoop`: fires on that pod's restarts |
| `config.yaml` | victoria-gateway config for this setup |
| `vg/` | `deploy/k8s` plus a Pod Identity ServiceAccount, the Telegram token Secret, and your image |

## Prerequisites

- An AWS account with access to Claude Haiku 4.5 on Bedrock in us-east-1
  (check: `aws bedrock list-inference-profiles --region us-east-1` lists
  `us.anthropic.claude-haiku-4-5-20251001-v1:0`)
- `aws` CLI v2, `eksctl`, `kubectl`, `helm`, and Docker (or Podman)
- A Telegram bot token and the chat ID to send to — main README, "Getting
  a Telegram bot token and chat ID"

All commands below run from this directory.

## 1. Create the cluster (~15–20 min)

```sh
eksctl create cluster -f cluster.yaml
kubectl get nodes   # two Ready nodes, arm64
```

`cluster.yaml` also installs the `eks-pod-identity-agent` add-on and
creates the IAM role the gateway uses for Bedrock — scoped to
`bedrock:InvokeModel` on Claude Haiku 4.5 only.

## 2. Build the image and push it to ECR

The nodes are Graviton, so build for `linux/arm64`:

```sh
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
REPO=$ACCOUNT.dkr.ecr.us-east-1.amazonaws.com/victoria-gateway

aws ecr create-repository --repository-name victoria-gateway --region us-east-1
aws ecr get-login-password --region us-east-1 | docker login --username AWS --password-stdin ${REPO%%/*}

# the release you have checked out (git describe --tags)
VG_VERSION=v1.22.0
docker build --platform linux/arm64 --build-arg VERSION=$VG_VERSION -t $REPO:$VG_VERSION ../../..
docker push $REPO:$VG_VERSION
```

The node group's IAM role can already pull from ECR in the same account;
nothing else to configure.

## 3. Monitoring: Prometheus, Alertmanager, Loki, Alloy (~3 min)

```sh
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm repo add grafana https://grafana.github.io/helm-charts
helm repo update

helm install kps prometheus-community/kube-prometheus-stack --version 92.22.0 \
  -n monitoring --create-namespace -f monitoring-values.yaml
helm install loki grafana/loki --version 7.5.0 -n monitoring -f loki-values.yaml
helm install alloy grafana/alloy --version 1.15.0 -n monitoring -f alloy-values.yaml

kubectl -n monitoring get pods   # all Running before you go on
```

## 4. The local model (~2 min, mostly the model download)

```sh
kubectl apply -f ollama.yaml
kubectl -n llm rollout status deploy/ollama --timeout=10m
```

The pod only turns Ready after `qwen2.5:1.5b` has finished downloading.

## 5. victoria-gateway

Fill in the config and load it, with the bot token as its own Secret:

```sh
cp config.yaml my-config.yaml
# edit my-config.yaml: telegram.chat_id

kubectl apply -f ../../k8s/namespace.yaml
kubectl -n victoria-gateway create secret generic victoria-gateway-config \
  --from-file=config.yaml=my-config.yaml
kubectl -n victoria-gateway create secret generic victoria-gateway-telegram \
  --from-literal=bot_token="$TELEGRAM_BOT_TOKEN"
```

Point the kustomization at your image and apply:

```sh
cd vg && kustomize edit set image REPLACE-your-registry/victoria-gateway=$REPO:$VG_VERSION && cd ..
kubectl apply -k vg
kubectl -n victoria-gateway rollout status deploy/victoria-gateway
```

(No standalone `kustomize`? Edit `newName`/`newTag` in
`vg/kustomization.yaml` by hand — `kubectl apply -k` does the rest.)

## 6. Check every dependency before sending anything

```sh
kubectl -n victoria-gateway exec deploy/victoria-gateway -- victoria-gateway doctor --probe-cloud
```

Expect `5 OK, 2 WARN, 0 FAIL, 3 SKIP`: Loki `/ready`, the local model's
`/v1/models`, Telegram `getMe`, and — because of `--probe-cloud` — one
tiny billed Bedrock call, which is the proof that Pod Identity works (no
key anywhere). The two `WARN`s are about `webhook_auth` and log masking
being off; see "Not production" below. `--send-test` additionally pushes
a `[TEST]` message to Telegram.

## 7. Break something

```sh
kubectl apply -f demo-app.yaml
kubectl -n monitoring apply -f alert-rule.yaml
```

`checkout-api` logs a DNS failure for its database and exits; the alert
goes pending at its second restart and fires a minute later (~3 minutes
in the test run).
Watch it happen:

```sh
kubectl -n victoria-gateway logs deploy/victoria-gateway -f
```

## 8. What you should see

In the gateway's log:

```
aiops: alert "VGQuickstartCrashLoop" escalated to cloud (alertname "VGQuickstartCrashLoop" is in the always_cloud escalation list)
```

Since v1.17.0 an `always_cloud` alert goes straight to Bedrock: the local
model isn't called at all (`victoria_gateway_local_llm_duration_seconds_count`
stays at 0). It only runs as a fallback if the Bedrock call fails or
`max_per_hour` is used up.

and a Telegram message marked 🔍 naming `demo/checkout-api-…`, quoting
the `no such host` lookup for `orders-db.demo.svc`, and suggesting what to
check. The summary is written in Traditional Chinese — the summarizer
prompt asks for it (`pkg/aiops/summarize.go`).

To see the same analysis as JSON, send a synthetic alert yourself (the
webhook answers synchronously unless async mode is on):

```sh
kubectl -n victoria-gateway port-forward svc/victoria-gateway 8090:8090 &
POD=$(kubectl -n demo get pod -l app=checkout-api -o jsonpath='{.items[0].metadata.name}')
curl -s -X POST http://localhost:8090/webhook/alertmanager -H 'Content-Type: application/json' -d '{
  "version":"4","status":"firing","receiver":"victoria-gateway",
  "alerts":[{"status":"firing","fingerprint":"manualtest0001","startsAt":"'$(date -u +%Y-%m-%dT%H:%M:%SZ)'",
    "labels":{"alertname":"VGQuickstartCrashLoop","namespace":"demo","pod":"'$POD'","container":"checkout-api"},
    "annotations":{"summary":"checkout-api keeps restarting"}}]}'
```

It returns `"analyzed_by": "cloud", "escalated_to": "bedrock"` and the
summary in about 3 seconds. Keep `startsAt`: without it the gateway
answers `parse startsAt` and analyzes nothing.

## 9. Delete everything

```sh
eksctl delete cluster -f cluster.yaml --disable-nodegroup-eviction --wait
aws ecr delete-repository --repository-name victoria-gateway --region us-east-1 --force
```

Then confirm nothing is left:

```sh
aws cloudformation list-stacks --region us-east-1 --output json \
  --stack-status-filter CREATE_COMPLETE UPDATE_COMPLETE DELETE_FAILED \
  --query "StackSummaries[?contains(StackName,'vg-quickstart')].StackName"
aws ec2 describe-volumes --region us-east-1 --output json \
  --filters Name=tag:kubernetes.io/cluster/vg-quickstart,Values=owned --query 'Volumes[].VolumeId'
aws logs describe-log-groups --region us-east-1 --output json \
  --log-group-name-prefix /aws/eks/vg-quickstart --query 'logGroups[].logGroupName'
```

All three should print `[]`.

## Optional: let an agent ask victoria-gateway too

The same image also serves an A2A agent (experimental, see
[docs/a2a.md](../../../docs/a2a.md)): another agent — or an agent gateway
such as LiteLLM, or kagent — sends a question and gets the triage back,
no alert needed. Add to `my-config.yaml` and re-create the config secret:

```yaml
a2a:
  enabled: true
  listen_addr: ":8096"
  allowed_namespaces: ["demo"]   # what agents may ask about
  include_log_excerpt: true
  audit_stdout: true
```

Then run a second Deployment from the same image with
`args: ["a2a"]`, the env var `VICTORIA_GATEWAY_A2A_BEARER_TOKEN` from a
Secret (32+ random characters), `containerPort: 8096` and a Service in
front. Check it from inside the cluster:

```sh
kubectl -n victoria-gateway port-forward deploy/victoria-gateway-a2a 8096 &
curl -s localhost:8096/ -H "Authorization: Bearer $A2A_TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"namespace=demo, last 15 minutes"}]}}}' \
  | jq -r '.result.task.artifacts[0].parts[0].text'
```

Keep the A2A port internal: let only the gateway in with a NetworkPolicy.

## What bit me

- **The Prometheus operator never started on Graviton.**
  kube-prometheus-stack 93.x pins `prometheus-operator:v0.95.1`, which at
  the time was published for amd64 only: `ImagePullBackOff`, "no match
  for platform in manifest". Hence `--version 92.22.0` (operator v0.94.2,
  multi-arch). Check before moving up:
  `docker manifest inspect quay.io/prometheus-operator/prometheus-operator:<tag>`.
- **The small model is slow and doesn't follow the format.** In a v1.15.0
  run it took 54 seconds for one alert on a 2-vCPU node — inside
  `timeout_sec: 240`, but close to the 60s default — and didn't answer in
  the structured JSON the gateway asks for, so its own `escalate` judgment
  couldn't count. That's what `escalation.always_cloud` is for: alerts you
  already know need the stronger model go straight to Bedrock (about 3
  seconds), and since v1.17.0 they skip the local model entirely.
- **The demo alert keeps coming back.** The demo never stops
  crash-looping, and in the v1.17.0 run the gateway received the alert
  again every ~5 minutes after the first one, each time a new Bedrock call
  and a new Telegram message. Delete the demo app once you've seen it.

Last run end to end on EKS on 2026-11-11 with v1.17.0. On 2026-12-07
`config.yaml` was checked against v1.22.0 (`victoria-gateway doctor`
accepts it) and `vg/` was built with `kubectl kustomize`, but the whole
walkthrough wasn't run on a cluster again.

## Not production

No webhook authentication (Alertmanager reaches the gateway in-cluster
only; nothing is exposed outside it), no persistence anywhere, a single
Loki pod, and nodes on public subnets. For a real deployment see the main
README's "Securing the webhook" and `deploy/k8s/README.md`.
