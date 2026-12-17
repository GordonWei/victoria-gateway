# Quickstart: victoria-gateway on GKE, from nothing

Everything needed to watch one alert go all the way through — a pod
crash-loops, Prometheus notices, Alertmanager sends the webhook,
victoria-gateway pulls that pod's logs from Loki, a small model in the
cluster writes a first pass, Gemini on Vertex AI writes the real
analysis, and the result lands in a channel you can read with `kubectl
logs` (Telegram optional) — on a cluster you create and delete in one
sitting.

```
demo pod crash-loops
  → Prometheus rule (alert-rule.yaml) → Alertmanager
  → victoria-gateway ── Loki (logs, shipped by Alloy)
                     ── Ollama qwen2.5:1.5b in the cluster (first pass)
                     ── Gemini on Vertex AI, via Workload Identity (no key)
  → alert-sink (kubectl logs)  [+ Telegram, optional]
```

If you already run Alertmanager and Loki, you don't need this — see
`deploy/k8s/README.md` (or the docker-compose path) and point your own
Alertmanager at the gateway. This directory is for trying the whole loop
without one.

## What it costs, and what it leaves behind

One zonal GKE Standard cluster with two `e2-standard-2` nodes (2 vCPU /
8 GiB, amd64) — roughly US$0.15 an hour in `us-central1` for the nodes.
The cluster management fee of a single zonal cluster is covered by GKE's
free tier on most billing accounts. Add a few cents of Vertex AI calls and
one Cloud Build run. Nothing uses a persistent volume (every component
here keeps its data in `emptyDir`); the node boot disks go away with the
cluster. Delete it the same day.

| File | What it is |
|---|---|
| `monitoring-values.yaml` | kube-prometheus-stack trimmed to Prometheus + Alertmanager + kube-state-metrics, with a route to the gateway |
| `loki-values.yaml` | Loki as a single pod on `emptyDir` |
| `alloy-values.yaml` | Grafana Alloy shipping pod logs to Loki with `namespace`/`pod`/`container` labels |
| `ollama.yaml` | Ollama on CPU with `qwen2.5:1.5b` |
| `demo-app.yaml` | A pod that logs a database error and exits — the thing that breaks |
| `alert-rule.yaml` | `VGQuickstartCrashLoop`: fires on that pod's restarts |
| `config.yaml` | victoria-gateway config for this setup |
| `cloudbuild.yaml` | Builds the image in Cloud Build, so nothing is built on your machine |
| `vg/` | `deploy/k8s` plus the Workload Identity ServiceAccount, the `alert-sink` echo server, and your image |

## Prerequisites

- A Google Cloud project with billing enabled, where you can create a GKE
  cluster and grant IAM roles
- `gcloud`, `kubectl` (with `gke-gcloud-auth-plugin`) and `helm`. No
  Docker needed: the image is built by Cloud Build
- Optional: a Telegram bot token and chat ID — main README, "Getting a
  Telegram bot token and chat ID"

All commands below run from this directory unless they say otherwise.

```sh
export PROJECT_ID=<your-project-id>
export REGION=us-central1 ZONE=us-central1-a CLUSTER=vg-quickstart REPO=vg-quickstart
export PROJECT_NUMBER=$(gcloud projects describe $PROJECT_ID --format='value(projectNumber)')
export VG_VERSION=v1.22.0   # the release you have checked out (git describe --tags)
export IMAGE=$REGION-docker.pkg.dev/$PROJECT_ID/$REPO/victoria-gateway:$VG_VERSION
# keep this cluster's credentials out of your main kubeconfig
export KUBECONFIG=$PWD/.kubeconfig-vg-quickstart
```

## 1. Create the cluster and grant Vertex AI access (~8–10 min)

```sh
gcloud services enable container.googleapis.com aiplatform.googleapis.com \
  artifactregistry.googleapis.com cloudbuild.googleapis.com --project $PROJECT_ID

gcloud container clusters create $CLUSTER --project $PROJECT_ID --zone $ZONE \
  --num-nodes 2 --machine-type e2-standard-2 --disk-type pd-standard --disk-size 30 \
  --workload-pool=$PROJECT_ID.svc.id.goog \
  --logging=SYSTEM --monitoring=SYSTEM
gcloud container clusters get-credentials $CLUSTER --project $PROJECT_ID --zone $ZONE
kubectl get nodes   # two Ready nodes
```

`--workload-pool` turns on Workload Identity Federation for GKE. Grant
Vertex AI to the gateway's Kubernetes ServiceAccount directly — no Google
service account and no key:

```sh
gcloud projects add-iam-policy-binding $PROJECT_ID --condition=None \
  --role=roles/aiplatform.user \
  --member="principal://iam.googleapis.com/projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/$PROJECT_ID.svc.id.goog/subject/ns/victoria-gateway/sa/victoria-gateway"
```

## 2. Build the image in Cloud Build

```sh
gcloud artifacts repositories create $REPO --project $PROJECT_ID \
  --location $REGION --repository-format docker

# from the repo root
cd ../../.. && gcloud builds submit --project $PROJECT_ID \
  --config deploy/quickstart/gke/cloudbuild.yaml \
  --substitutions=_IMAGE=$IMAGE,_VERSION=$VG_VERSION . && cd -
```

The nodes run as the project's default compute service account, which
can usually pull from Artifact Registry in the same project. If the
gateway pod later shows `ImagePullBackOff` with a 403, grant that account
`roles/artifactregistry.reader` on the repository.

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

Fill in the config and load it:

```sh
sed "s/REPLACE_PROJECT_ID/$PROJECT_ID/" config.yaml > my-config.yaml
# optional: enable the telegram channel in my-config.yaml (see its comments)

kubectl apply -f ../../k8s/namespace.yaml
kubectl -n victoria-gateway create secret generic victoria-gateway-config \
  --from-file=config.yaml=my-config.yaml
# optional, only if you enabled Telegram:
# kubectl -n victoria-gateway create secret generic victoria-gateway-telegram \
#   --from-literal=bot_token="$TELEGRAM_BOT_TOKEN"
```

Point the kustomization at your image and apply:

```sh
cd vg && kustomize edit set image REPLACE-your-registry/victoria-gateway=$IMAGE && cd ..
kubectl apply -k vg
kubectl -n victoria-gateway rollout status deploy/victoria-gateway
```

(No standalone `kustomize`? Edit `newName`/`newTag` in
`vg/kustomization.yaml` by hand — `kubectl apply -k` does the rest.)

## 6. Check every dependency before sending anything

```sh
kubectl -n victoria-gateway exec deploy/victoria-gateway -- victoria-gateway doctor --probe-cloud
```

Loki `/ready` and the local model's `/v1/models` should be `OK`. Webhook
channels show `SKIP` (there is no side-effect-free probe for them).
`--probe-cloud` sends one tiny billed Vertex AI call; with
`gemini-2.5-flash` it currently reports `FAIL ... empty reply` even when
Workload Identity works — see "What bit me". Step 8 is the real proof.

## 7. Break something

```sh
kubectl apply -f demo-app.yaml
kubectl -n monitoring apply -f alert-rule.yaml
```

`checkout-api` logs a DNS failure for its database and exits; the alert
goes pending at its second restart and fires a minute later (about 2½
minutes after `kubectl apply` in the test run). Watch it:

```sh
kubectl -n victoria-gateway logs deploy/victoria-gateway -f
```

## 8. What you should see

The analysis, as delivered to the `sink` channel:

```sh
kubectl -n victoria-gateway logs deploy/alert-sink
```

It is the webhook body: `alert_name`, `host`, `summary`, `analyzed_by`.
`VGQuickstartCrashLoop` is in `escalation.always_cloud`, so it goes
straight to Vertex AI (`"analyzed_by": "cloud"`) and the local model is
not called for it.

To watch the local model work first and decide on its own, send a
synthetic alert with a name that is not on that list. The webhook answers
synchronously unless async mode is on:

```sh
kubectl -n victoria-gateway port-forward svc/victoria-gateway 8090:8090 &
POD=$(kubectl -n demo get pod -l app=checkout-api -o jsonpath='{.items[0].metadata.name}')
curl -s -X POST http://localhost:8090/webhook/alertmanager -H 'Content-Type: application/json' -d '{
  "version":"4","status":"firing","receiver":"victoria-gateway",
  "alerts":[{"status":"firing","fingerprint":"manualtest0001","startsAt":"'$(date -u +%Y-%m-%dT%H:%M:%SZ)'",
    "labels":{"alertname":"CheckoutApiDown","namespace":"demo","pod":"'$POD'","container":"checkout-api"},
    "annotations":{"summary":"checkout-api keeps restarting"}}]}'
```

The response says whether the local model answered it (`"analyzed_by":
"local"`) or asked to escalate (`"escalated_to": "vertex-ai"`). In the
test run the 1.5B model on CPU took about 110 seconds and answered it
itself. Keep
`startsAt`: without it the gateway answers `parse startsAt` and analyzes
nothing.

## 9. Delete everything

```sh
kill %1 2>/dev/null   # the port-forward, if still running
gcloud container clusters delete $CLUSTER --project $PROJECT_ID --zone $ZONE --quiet
gcloud artifacts repositories delete $REPO --project $PROJECT_ID --location $REGION --quiet
gcloud projects remove-iam-policy-binding $PROJECT_ID --condition=None \
  --role=roles/aiplatform.user \
  --member="principal://iam.googleapis.com/projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/$PROJECT_ID.svc.id.goog/subject/ns/victoria-gateway/sa/victoria-gateway"
# Cloud Build keeps the uploaded source tarball: delete the one `gcloud
# builds submit` printed in step 2 ("Uploading tarball of [.] to [gs://…]").
# Don't wildcard the folder if other builds in the project use it.
gcloud storage rm "gs://${PROJECT_ID}_cloudbuild/source/<that-file>.tgz"
rm -f .kubeconfig-vg-quickstart my-config.yaml
```

Then confirm nothing is left:

```sh
gcloud container clusters list --project $PROJECT_ID
gcloud compute disks list --project $PROJECT_ID --filter="name~gke-$CLUSTER"
gcloud compute addresses list --project $PROJECT_ID
gcloud artifacts repositories list --project $PROJECT_ID --location $REGION --filter="name~$REPO"
gcloud projects get-iam-policy $PROJECT_ID --format=json | grep -c "ns/victoria-gateway/sa/victoria-gateway"
```

The first four should list nothing; the last should print `0`.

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

- **`doctor --probe-cloud` says `empty reply` for Vertex AI.** The probe
  asks for at most 16 output tokens; `gemini-2.5-flash` is a thinking
  model and spends that budget thinking, so the visible reply is empty.
  It is not an auth failure (a missing role is a 403 with a message). The
  real alert in step 8 went through Vertex AI fine.
- **The small model is slow.** About 110 seconds for one alert on an
  `e2-standard-2` node, inside `timeout_sec: 240` but far over the 60s
  default. That is why the demo alert is in `escalation.always_cloud`: it
  goes straight to Vertex AI and comes back in seconds.
- **The demo alert keeps coming back.** The demo never stops
  crash-looping, so Alertmanager re-sends it; each time is a new Vertex AI
  call. Delete the demo app once you've seen it.

Verified 2026-12-04 with v1.17.2: cluster created in ~7 minutes, Cloud
Build ~2 minutes, monitoring stack ~2½ minutes, Ollama ready ~2 minutes,
first escalated analysis in the sink ~2½ minutes after the demo app.
On 2026-12-07 `config.yaml` was checked against v1.22.0
(`victoria-gateway doctor` accepts it) and `vg/` was built with
`kubectl kustomize`, but the whole walkthrough wasn't run on a cluster
again.

## Not production

No webhook authentication (Alertmanager reaches the gateway in-cluster
only; nothing is exposed outside it), no persistence anywhere, a single
Loki pod, and an echo server standing in for a real notification
channel. For a real deployment see the main README's "Securing the
webhook" and `deploy/k8s/README.md`.
