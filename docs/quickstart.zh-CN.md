# Victoria Gateway 快速开始

[English](../README.md) ｜ [繁體中文](quickstart.zh-TW.md) ｜ **简体中文**

> 想先在一台电脑上看完整流程？[`deploy/quickstart/local`](../deploy/quickstart/local) 只要 Docker：示例程序出错、Prometheus 发告警、VG 直接读容器日志并交给本地模型分析，不需要 Loki 或任何云账号。说明为英文，摘要默认也是英文；要简体中文摘要，在该目录的 `.env` 加 `VG_SUMMARY_LANGUAGE=zh-CN`。在 Kubernetes 上可看 [`deploy/quickstart/eks`](../deploy/quickstart/eks)（升级到 Bedrock 上的 Claude）或 [`deploy/quickstart/gke`](../deploy/quickstart/gke)（升级到 Vertex AI 上的 Gemini）。

Victoria Gateway 收到 Alertmanager 告警后，先捞同一台主机、同一时间窗口的日志，交给本地模型整理成摘要，再推送到 Telegram。设置 `summary_language: "zh-CN"` 之后，摘要、通知、Telegram 按钮、Issue 内容和 `/pending`、`/incidents`、`/audit` 页面都会用简体中文。

1. 构建镜像（在跑 Loki／Alertmanager 的那台服务器上，于 repo 根目录执行）：

   ```bash
   docker build -t victoria-gateway:latest .
   ```

2. 复制配置文件，填好所有 `REPLACE` 标记（Loki 地址、本地模型的 endpoint 和 model、Telegram bot token／chat_id），并打开简体中文：

   ```bash
   mkdir -p ./victoria-gateway
   cp deploy/config.docker.yaml ./victoria-gateway/config.yaml
   ```

   ```yaml
   summary_language: "zh-CN"
   ```

3. 把 [`deploy/docker-compose.snippet.yml`](../deploy/docker-compose.snippet.yml) 里的服务贴进现有的 `docker-compose.yml`（`networks` 要和 Loki／Alertmanager 在同一个网络），然后启动：

   ```bash
   docker compose up -d victoria-gateway
   docker compose exec victoria-gateway victoria-gateway doctor
   ```

   `doctor` 没有 `FAIL` 就代表配置可用，`summary_language` 那一行会显示 `zh-CN`。

4. 在 Alertmanager 加一个 webhook receiver 指向 `http://victoria-gateway:8090/webhook/alertmanager`（范例见 [`deploy/alertmanager_receiver_example.md`](../deploy/alertmanager_receiver_example.md)）。webhook 不要暴露在公网，请设置 `webhook_auth`。

没有 Loki 也可以：`log_source.type` 可以改成 `docker`（直接读这台机器的容器日志，建议通过只放行读取的 docker-socket-proxy，并放在只有 VG 连得到的内部网络，因为它也放行查看容器环境变量）、`elasticsearch`（Elasticsearch／OpenSearch）、`cloudwatch`、`gcp_logging`，或 `none`（不查日志，只看告警本身和指标）。配置示例在 `config.yaml` 的 `log_source` 注释里，说明见英文 README 的「Log source」。

完整步骤见 [`DEPLOYMENT.md`](../DEPLOYMENT.md)（英文）。AI 的分析在人确认之前都只是未验证的猜测；确认过的案例才会进入 RAG，成为下一次相似告警的参考。

> 这里只有快速开始。其他功能（RAG、云端升级、维护窗口、网页确认等）见英文 [README](../README.md)，内容以英文版为准。
