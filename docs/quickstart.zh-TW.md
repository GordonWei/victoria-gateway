# Victoria Gateway 快速開始

[English](../README.md) ｜ **繁體中文** ｜ [简体中文](quickstart.zh-CN.md)

> 想先在一台電腦上看完整流程？[`deploy/quickstart/local`](../deploy/quickstart/local) 只要 Docker：示範程式出錯、Prometheus 發告警、VG 直接讀容器 log 並交給本地模型分析，不需要 Loki 或任何雲端帳號。說明為英文，摘要預設也是英文；要繁體中文摘要，在該目錄的 `.env` 加 `VG_SUMMARY_LANGUAGE=zh-TW`。在 Kubernetes 上可看 [`deploy/quickstart/eks`](../deploy/quickstart/eks)（升級到 Bedrock 上的 Claude）或 [`deploy/quickstart/gke`](../deploy/quickstart/gke)（升級到 Vertex AI 上的 Gemini）。

Victoria Gateway 收到 Alertmanager 告警後，先撈同一台主機、同一段時間的 log，交給本地模型整理成摘要，再推送到 Telegram。繁體中文是預設語言，不用另外設定：摘要、通知、Telegram 按鈕、Issue 內容和 `/pending`、`/incidents`、`/audit` 頁面都是繁體中文。

1. 建置映像（在跑 Loki／Alertmanager 的那台伺服器上，於 repo 根目錄執行）：

   ```bash
   docker build -t victoria-gateway:latest .
   ```

2. 複製設定檔，填好所有 `REPLACE` 標記（Loki 位址、本地模型的 endpoint 和 model、Telegram bot token／chat_id）：

   ```bash
   mkdir -p ./victoria-gateway
   cp deploy/config.docker.yaml ./victoria-gateway/config.yaml
   ```

3. 把 [`deploy/docker-compose.snippet.yml`](../deploy/docker-compose.snippet.yml) 裡的服務貼進現有的 `docker-compose.yml`（`networks` 要和 Loki／Alertmanager 在同一個網路），然後啟動：

   ```bash
   docker compose up -d victoria-gateway
   docker compose exec victoria-gateway victoria-gateway doctor
   ```

   `doctor` 沒有 `FAIL` 就代表設定可用，`summary_language` 那一行會顯示 `zh-TW (default)`。

4. 在 Alertmanager 加一個 webhook receiver 指向 `http://victoria-gateway:8090/webhook/alertmanager`（範例見 [`deploy/alertmanager_receiver_example.md`](../deploy/alertmanager_receiver_example.md)）。webhook 不要暴露在公網，請設定 `webhook_auth`。

沒有 Loki 也可以：`log_source.type` 可以改成 `docker`（直接讀這台機器的容器 log，建議透過只放行讀取的 docker-socket-proxy，並放在只有 VG 連得到的內部網路，因為它也放行查看容器環境變數）、`elasticsearch`（Elasticsearch／OpenSearch）、`cloudwatch`、`gcp_logging`，或 `none`（不查 log，只看告警本身和指標）。設定範例在 `config.yaml` 的 `log_source` 註解裡，說明見英文 README 的「Log source」。

完整步驟見 [`DEPLOYMENT.md`](../DEPLOYMENT.md)（英文）。AI 的分析在人確認之前都只是未驗證的猜測；確認過的案例才會進入 RAG，成為下一次相似告警的參考。

> 這裡只有快速開始。其他功能（RAG、雲端升級、維護窗口、網頁確認等）見英文 [README](../README.md)，內容以英文版為準。
