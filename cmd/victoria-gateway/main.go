// Command victoria-gateway is an HTTP server that receives Alertmanager
// webhooks, pulls the surrounding Loki logs for the alerting host, asks a
// local LLM to summarize what's going on, and pushes that summary to
// Telegram. See pkg/aiops and config.yaml.
//
// Four entry points share this binary: `victoria-gateway [flags]`
// (default) runs the server; `victoria-gateway note [flags]` records a
// confirmed incident resolution into the RAG store directly, or confirms
// an existing pending one by id — see note.go; `victoria-gateway sync`
// pulls resolutions back from closed Gitea issues linked to pending
// records — see sync.go; `victoria-gateway suppression-candidates` prints
// (never applies) candidate Alertmanager suppression rules derived from
// confirmed-incident history — see suppression.go; `victoria-gateway
// version` prints the build's version and commit; `victoria-gateway
// doctor` checks the config and probes every dependency — see doctor.go;
// `victoria-gateway mcp` serves read-only MCP tools over the RAG store —
// see mcpserver.go.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/alertmanager"
	"github.com/gordonwei/victoria-gateway/pkg/alertsource"
	"github.com/gordonwei/victoria-gateway/pkg/audit"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/judge"
	"github.com/gordonwei/victoria-gateway/pkg/maintenance"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
	"github.com/gordonwei/victoria-gateway/pkg/model"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/observe"
	"github.com/gordonwei/victoria-gateway/pkg/outbox"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
	"github.com/gordonwei/victoria-gateway/pkg/tracker"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// version and commit identify the build. They are set at link time,
//
//	go build -ldflags "-X main.version=v1.14.0 -X main.commit=$(git rev-parse --short HEAD)" ./cmd/victoria-gateway
//
// (the Dockerfile does this from its VERSION and COMMIT build args), and
// show up in `victoria-gateway version` and the
// victoria_gateway_build_info metric.
var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "doctor":
			runDoctorCmd(os.Args[2:])
			return
		case "mcp":
			runMCPCmd(os.Args[2:])
			return
		case "a2a":
			runA2ACmd(os.Args[2:])
			return
		case "version":
			fmt.Printf("victoria-gateway %s (commit %s)\n", version, commit)
			return
		case "note":
			runNote(os.Args[2:])
			return
		case "sync":
			runSync(os.Args[2:])
			return
		case "suppression-candidates":
			runSuppressionCandidates(os.Args[2:])
			return
		}
	}
	runServe(os.Args[1:])
}

func runServe(args []string) {
	fs := flag.NewFlagSet("victoria-gateway", flag.ExitOnError)
	configPath := os.Getenv("VICTORIA_GATEWAY_CONFIG")
	if configPath == "" {
		configPath = "/etc/victoria-gateway/config.yaml"
	}
	fs.StringVar(&configPath, "config", configPath, "path to config.yaml")
	port := fs.String("port", "", "override listen port, e.g. 8090 (defaults to config's listen_addr)")
	_ = fs.Parse(args) // flag.ExitOnError already exits the process on a parse error

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}
	if err := cfg.ValidateForServe(); err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}
	if cfg.LogFormat == "json" {
		observe.UseJSONLogs(os.Stderr)
	}
	tracerProvider, shutdownTracing, err := observe.StartTracing(context.Background(), cfg.Tracing, version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}

	addr := cfg.ListenAddr
	if addr == "" {
		addr = ":8090"
	}
	if *port != "" {
		addr = ":" + *port
	}
	if cfg.MetricsListenAddr != "" && config.SameListenAddr(cfg.MetricsListenAddr, addr) {
		fmt.Fprintf(os.Stderr, "❌ metrics_listen_addr %q is the same address the server listens on (%s)\n", cfg.MetricsListenAddr, addr)
		os.Exit(1)
	}

	lookback := time.Duration(cfg.Loki.LookbackSec) * time.Second
	if lookback <= 0 {
		lookback = 5 * time.Minute
	}
	limit := cfg.Loki.Limit
	if limit <= 0 {
		limit = 200
	}

	// cfg.Validate already confirmed whichever block this selects has its
	// required fields, so an error here would mean Validate itself has a
	// gap — worth failing loudly on rather than silently, but not a path
	// a correctly-validated config can reach.
	var (
		logs   aiops.LogSource
		router *hybridRouter
	)
	if len(cfg.HybridRoutes) > 0 {
		router, err = buildHybridRouter(cfg)
	} else {
		logs, err = buildLogSource(cfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}
	counters := &metrics.Counters{}
	counters.SetBuildInfo(version, commit)
	// A config without summarizer.endpoint is cloud-only (Validate has
	// already checked there's a cloud target): summarizer stays nil and
	// summarizeOne sends every alert to the escalation target.
	var summarizer *aiops.Summarizer
	if cfg.Summarizer.Endpoint != "" {
		summarizer = buildSummarizer(cfg.Summarizer)
		summarizer.SetLanguage(cfg.SummaryLanguage)
		summarizer.SetObserver(counters)
	}

	var cloud model.LLM
	if cfg.Cloud != nil {
		cloud, err = buildCloud("cloud", cfg.Cloud)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}
	}
	legacyEscalations, err := buildLegacyEscalations(cfg, cloud)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}

	h := &handler{
		logs:              logs,
		router:            router,
		summarizer:        summarizer,
		cloud:             cloud,
		legacyEscalations: legacyEscalations,
		legacyLogSource:   logSourceType(cfg),
		escalation:        cfg.Escalation,
		cloudOnlyLanguage: cloudOnlyLanguage(cfg),
		lookback:          lookback,
		limit:             limit,
		webhookAuth:       cfg.WebhookAuth,
		webUIAuth:         cfg.WebUIAuth,
		trustedProxy:      newTrustedProxy(cfg.WebUITrustedProxy),
		metrics:           counters,
		async:             cfg.WebhookAsync,
		audit:             audit.NoopLogger{}, // overridden below if rag.audit_log is set
		metricsCtx:        buildMetricsContext(cfg.MetricsSource),
		tracer:            observe.Tracer(tracerProvider),
	}
	if tracerProvider != nil {
		log.Printf("tracing: OpenTelemetry spans exported over OTLP/HTTP (%s)", tracingEndpointDesc(cfg.Tracing))
	}

	if cfg.Judge.Enabled() {
		h.judgeClient = judge.NewClientFor(cfg.Judge.APIKey, cfg.Judge.Endpoint, cfg.Judge.Model)
		h.judgeClient.SetTimeout(time.Duration(cfg.Judge.TimeoutSec) * time.Second)
		h.judgeEscalateThreshold = cfg.Judge.EscalateThreshold
		if h.judgeEscalateThreshold == 0 {
			h.judgeEscalateThreshold = 0.70
		}
		h.judgeTimeout = 10 * time.Second
		if cfg.Judge.TimeoutSec > 0 {
			h.judgeTimeout = time.Duration(cfg.Judge.TimeoutSec) * time.Second
		}
		h.judgeAlwaysEscalate = cfg.Judge.AlwaysEscalate()
		log.Printf("judge: enabled, endpoint=%s model=%q escalate_threshold=%.2f timeout=%s always_escalate=%v (additive only — see pkg/judge's package doc)", h.judgeClient.Endpoint(), h.judgeClient.Model(), h.judgeEscalateThreshold, h.judgeTimeout, h.judgeAlwaysEscalate)
	}

	notifier, err := buildNotifier(cfg, h.metrics)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}
	h.notifier = notifier

	if cfg.TelegramActionsEnabled() || cfg.SlackActionsEnabled() {
		var sil silencer
		if cfg.Alertmanager != nil {
			sil = alertmanager.NewClient(alertmanager.Config{Endpoint: cfg.Alertmanager.Endpoint, Username: cfg.Alertmanager.Username, Password: cfg.Alertmanager.Password})
		}
		if cfg.TelegramActionsEnabled() {
			h.tgActions = newTelegramActions(cfg, h, "", sil)
		}
		if cfg.SlackActionsEnabled() {
			h.slackActions = newSlackActions(cfg, h, sil, "")
		}
	}

	if len(cfg.MaintenanceWindows) > 0 {
		mw, err := maintenance.ParseWindows(cfg.MaintenanceWindows)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}
		h.maintenanceWindows = mw
		h.maintenanceWindowDefs = cfg.MaintenanceWindows
	}

	ragEnabled := cfg.RAG != nil && cfg.RAG.Enabled
	if ragEnabled {
		store, err := rag.OpenPostgres(cfg.RAG.PostgresDSN)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ rag: %v\n", err)
			os.Exit(1)
		}
		defer func() { _ = store.Close() }()
		h.rag = store
		h.ragEmbedder = rag.NewEmbedder(cfg.RAG.EmbeddingEndpoint, cfg.RAG.EmbeddingModel, cfg.RAG.EmbeddingAPIKey)
		// Warn (don't fail startup — an operator mid-migration may already
		// know) if existing rows were embedded with a different model than
		// what's configured now. pgvector enforces vector dimension, not
		// which model produced a vector, so this drift is otherwise
		// invisible: Search keeps returning results, they're just
		// increasingly meaningless. See rag.CheckEmbeddingModelDrift.
		if models, err := store.DistinctEmbeddingModels(context.Background()); err != nil {
			log.Printf("rag: could not check embedding model drift: %v", err)
		} else if warning, ok := rag.CheckEmbeddingModelDrift(cfg.RAG.EmbeddingModel, models); !ok {
			log.Printf("⚠️  %s", warning)
		}
		// Batch confirm needs dup_of (migrate_0003_dup_of.sql). Probe once
		// here instead of failing later: an operator who upgraded the
		// binary without running the migration keeps a working pending
		// list, the page just says batch confirm is off and how to enable
		// it. See pkg/rag/dupgroup.go.
		if has, err := store.HasDupOf(context.Background()); err != nil {
			log.Printf("rag: could not check for the dup_of column, batch confirm stays off: %v", err)
		} else if has {
			h.batchConfirm = true
		} else {
			log.Printf("rag: incidents has no dup_of column — batch confirm is off. " +
				"Run pkg/rag/migrate_0003_dup_of.sql and restart to enable it.")
		}
		h.enableJudgments(store)
		h.ragTopK = cfg.RAG.TopK
		if h.ragTopK <= 0 {
			h.ragTopK = 3
		}
		h.ragShowSimilar = cfg.RAG.ShowSimilarInNotification == nil || *cfg.RAG.ShowSimilarInNotification
		h.ragSimThreshold = cfg.RAG.SimilarityThreshold
		if h.ragSimThreshold == 0 {
			h.ragSimThreshold = 0.75
		}
		h.maskLogExcerpt = cfg.RAG.MaskLogExcerpt
		h.publicBaseURL = strings.TrimRight(cfg.RAG.PublicBaseURL, "/")
		h.issueURL = issueURLBuilder(cfg.RAG)
		t, err := buildTracker(cfg.RAG)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}
		h.tracker = t
		h.closeIssueOnWebConfirm = cfg.RAG.CloseIssueOnWebConfirm
		if cfg.RAG.Gitea != nil {
			h.giteaWebhookSecret = cfg.RAG.Gitea.WebhookSecret
		}
		if cfg.RAG.GitHub != nil {
			h.githubWebhookSecret = cfg.RAG.GitHub.WebhookSecret
		}
		if cfg.RAG.AuditEnabled() {
			auditLogger, err := audit.OpenPostgres(cfg.RAG.PostgresDSN)
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ audit: %v\n", err)
				os.Exit(1)
			}
			defer func() { _ = auditLogger.Close() }()
			h.audit = auditLogger
			log.Printf("audit: enabled, recording to the RAG Postgres database (see GET /audit)")
		}
		if cfg.WebhookOutbox {
			ob, err := outbox.OpenPostgres(cfg.RAG.PostgresDSN)
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ outbox: %v\n", err)
				os.Exit(1)
			}
			defer func() { _ = ob.Close() }()
			// Same idea as the dup_of probe above: a binary upgraded
			// without re-running schema.sql keeps working, just without
			// restart protection, and says how to turn it on.
			if has, err := ob.HasTable(context.Background()); err != nil {
				log.Printf("outbox: could not check for the analysis_outbox table, outbox stays off: %v", err)
			} else if !has {
				log.Printf("outbox: table analysis_outbox does not exist — webhook_outbox is off. Re-run pkg/rag/schema.sql and restart to enable it.")
			} else {
				h.outbox = ob
				log.Printf("outbox: enabled, unfinished async analyses survive a restart")
			}
		}
	}

	if cfg.HAEnabled() {
		if err := h.setupHA(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "❌ ha: %v\n", err)
			os.Exit(1)
		}
	}

	// webUI wraps a web-page handler with cfg.WebUIAuth's check — nil
	// (the default) makes that part a no-op — and with sameOriginOnly,
	// which refuses browser writes coming from another site whether or
	// not auth is on. See auth.go.
	webUI := webUIChain(webUIAuthMiddleware(cfg.WebUIAuth), h.publicBaseURL)

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook/alertmanager", h.handleAlertmanagerWebhook)
	registerAlertSources(mux, h, cfg.AlertSources)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	if h.slackActions != nil {
		// Authenticated by Slack's request signature alone (Slack can't
		// send webhook_auth's Basic Auth); see slackactions.go.
		mux.HandleFunc(config.SlackInteractionsPath, h.handleSlackInteraction)
	}
	metricsSrv := registerMetrics(cfg, mux, h.metrics)
	if ragEnabled {
		mux.Handle("/incidents", webUI(http.HandlerFunc(h.handleIncidentsList)))
		mux.Handle("/incidents/", webUI(http.HandlerFunc(h.handleIncidentDetail)))
		mux.Handle("/pending", webUI(http.HandlerFunc(h.handlePendingList)))
		// Registered before the "/pending/" subtree: Go's ServeMux picks the
		// longest matching pattern, so this exact path wins over the prefix
		// and handlePendingDetail never sees "batch" as an id.
		mux.Handle("/pending/batch", webUI(http.HandlerFunc(h.handlePendingBatch)))
		mux.Handle("/pending/", webUI(http.HandlerFunc(h.handlePendingDetail)))
		// Tracker webhooks are their own auth (HMAC signature against
		// WebhookSecret), never webUI's basic auth — Gitea/GitHub can't
		// supply that. handleGiteaIssueWebhook/handleGitHubIssueWebhook
		// each refuse every request when their secret is unset, so
		// registering both unconditionally is safe even if only one
		// tracker (or neither) is actually configured.
		mux.HandleFunc("/webhook/gitea-issues", h.handleGiteaIssueWebhook)
		mux.HandleFunc("/webhook/github-issues", h.handleGitHubIssueWebhook)
		if h.judgments != nil {
			mux.Handle("/judgment/", webUI(http.HandlerFunc(h.handleJudgment)))
			mux.Handle("/quality", webUI(http.HandlerFunc(h.handleQuality)))
		}
		if cfg.RAG.AuditEnabled() {
			mux.Handle("/audit", webUI(http.HandlerFunc(h.handleAuditLog)))
		}
	}
	mux.Handle("/maintenance-windows", webUI(http.HandlerFunc(h.handleMaintenanceWindows)))

	srv := newHTTPServer(addr, mux)

	fmt.Printf("🚀 victoria-gateway listening on %s (POST /webhook/alertmanager, async=%v)\n", addr, cfg.WebhookAsync)
	if router != nil {
		fmt.Printf("   %s | summarizer: %s | notify: %v | rag: %v\n",
			hybridSummary(cfg), summarizerBanner(cfg), h.notifier.Enabled(), ragEnabled)
	} else {
		srcType := logSourceType(cfg)
		logSourceDesc := logSourceBanner(cfg, srcType)
		fmt.Printf("   log source (%s): %s | summarizer: %s | notify: %v | cloud: %v | rag: %v\n",
			srcType, logSourceDesc, summarizerBanner(cfg), h.notifier.Enabled(), cloud != nil, ragEnabled)
	}
	if cfg.SummaryLanguage != "" {
		fmt.Printf("   summary_language: %s (summaries, notifications, Telegram buttons and web pages)\n", cfg.SummaryLanguage)
	}
	for _, line := range startupNotes(cfg) {
		fmt.Printf("   %s\n", line)
	}
	for _, line := range securityWarnings(cfg) {
		fmt.Printf("   %s\n", line)
	}
	if metricsSrv != nil {
		fmt.Printf("   /metrics on %s (not on the main port)\n", metricsSrv.Addr)
	}

	// Graceful shutdown: SIGTERM/SIGINT stops accepting new requests,
	// then waits (bounded) for in-flight analyses — which may be running
	// as background goroutines in async mode, invisible to
	// http.Server.Shutdown — before exiting. Without this, a redeploy's
	// SIGTERM killed analyses mid-flight: a wasted LLM/cloud call, and
	// possibly a RAG capture or issue half-done.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Re-run analyses a previous process accepted but didn't finish.
	// After the listener is up on purpose: replay goes through the same
	// background path as a fresh delivery and must not hold up startup.
	// With ha.enabled both of these are leader-only work instead, started
	// and stopped by the lease (see startHA).
	if h.outbox != nil && h.ha == nil {
		go h.replayOutbox(ctx)
	}
	h.startHA(ctx)

	if h.tgActions != nil && h.ha == nil {
		// Stops with ctx: no new presses are taken once shutdown starts.
		go h.tgActions.run(ctx)
		fmt.Printf("   telegram_actions: buttons on, polling getUpdates for presses from %d allowed user(s)\n", len(cfg.TelegramActions.AllowedUserIDs))
	}
	if h.slackActions != nil {
		fmt.Printf("   slack_actions: buttons on %d slack channel(s), presses from %d allowed user(s) at POST %s (signed requests only)\n",
			len(cfg.SlackChannels()), len(cfg.SlackActions.AllowedUserIDs), config.SlackInteractionsPath)
	}

	serveErr := make(chan error, 2)
	go func() { serveErr <- srv.ListenAndServe() }()
	if metricsSrv != nil {
		go func() { serveErr <- fmt.Errorf("metrics listener: %w", metricsSrv.ListenAndServe()) }()
	}

	select {
	case err := <-serveErr:
		fmt.Fprintf(os.Stderr, "❌ serve: %v\n", err)
		os.Exit(1)
	case <-ctx.Done():
	}

	grace := shutdownGrace(cfg)
	log.Printf("shutdown: signal received, draining (grace %s)", grace)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: server close: %v", err)
	}
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: metrics server close: %v", err)
		}
	}

	done := make(chan struct{})
	go func() { h.inFlight.Wait(); close(done) }()
	select {
	case <-done:
		log.Printf("shutdown: all in-flight analyses finished")
	case <-time.After(grace):
		log.Printf("shutdown: grace period expired with analyses still in flight, exiting anyway")
	}
	h.stopHA()
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFlush()
	if err := shutdownTracing(flushCtx); err != nil {
		log.Printf("shutdown: tracing flush: %v", err)
	}
}

// buildNotifier assembles the notification router from config, honoring
// the backward-compat contract in the design doc: no `notifications`
// block means the top-level `telegram` block behaves exactly as before
// (every alert to one chat); with both, the top-level telegram becomes
// the implicit default route unless an explicit default exists, in which
// case it's ignored with a warning.
func buildNotifier(cfg *config.Config, m *metrics.Counters) (*notify.Router, error) {
	onResult := func(channel string, err error) {
		m.IncNotifyPush(channel, err != nil)
		if err != nil && channel == implicitTelegramChannel {
			// Keep the legacy counter moving for dashboards built before
			// per-channel metrics existed.
			m.IncTelegramPushFailuresTotal()
		}
	}

	var channels []notify.Channel
	var routes []notify.Route

	if cfg.Notifications != nil {
		for _, ch := range cfg.Notifications.Channels {
			switch ch.Type {
			case "telegram":
				channels = append(channels, notify.NewTelegramChannel(ch.Name, ch.BotToken, ch.ChatID))
			case "webhook":
				wh := notify.NewWebhookChannel(ch.Name, ch.URL, ch.Method, ch.Headers)
				if ch.BodyTemplate != "" {
					tmpl, err := notify.ParseBodyTemplate(ch.BodyTemplate)
					if err != nil {
						// config.Validate parses it too; this is the belt to that brace.
						return nil, fmt.Errorf("notifications channel %q: body_template: %w", ch.Name, err)
					}
					wh.SetBodyTemplate(tmpl)
				}
				channels = append(channels, wh)
			case "slack":
				sc := notify.NewSlackChannel(ch.Name, ch.BotToken, ch.Channel)
				if cfg.SlackActionsEnabled() {
					sc.EnableActions()
				}
				channels = append(channels, sc)
			default:
				// config.Validate already rejected anything else.
				return nil, fmt.Errorf("notifications: unknown channel type %q", ch.Type)
			}
		}
		hasExplicitDefault := false
		for _, rt := range cfg.Notifications.Routes {
			routes = append(routes, notify.Route{Matchers: rt.Matchers, Channels: rt.Channels, Default: rt.Default})
			if rt.Default {
				hasExplicitDefault = true
			}
		}
		if cfg.Telegram.BotToken != "" {
			if hasExplicitDefault {
				log.Printf("notify: top-level telegram block ignored — notifications.routes already has a default route")
				if cfg.TelegramActionsEnabled() {
					log.Printf("⚠️  telegram_actions: buttons only go on the top-level telegram chat, which is ignored here — no buttons will be shown")
				}
			} else {
				channels = append(channels, implicitTelegram(cfg))
				routes = append(routes, notify.Route{Default: true, Channels: []string{implicitTelegramChannel}})
			}
		}
	} else if cfg.Telegram.BotToken != "" {
		channels = append(channels, implicitTelegram(cfg))
		routes = append(routes, notify.Route{Default: true, Channels: []string{implicitTelegramChannel}})
	}

	return notify.NewRouter(channels, routes, onResult)
}

// implicitTelegram builds the channel for the top-level telegram block —
// the only one telegram_actions puts buttons on, since its bot is the one
// polled for presses.
func implicitTelegram(cfg *config.Config) *notify.TelegramChannel {
	ch := notify.NewTelegramChannel(implicitTelegramChannel, cfg.Telegram.BotToken, cfg.Telegram.ChatID)
	if cfg.TelegramActionsEnabled() {
		ch.EnableActions()
	}
	return ch
}

// implicitTelegramChannel names the channel synthesized from the
// top-level `telegram` config block. Underscore-prefixed so it can't
// collide with an operator-defined channel name (config validation
// requires those to be non-empty, but doesn't reserve names).
const implicitTelegramChannel = "_telegram"

// issueURLBuilder returns a function mapping a tracker issue number to a
// browsable URL, or nil when no tracker (or no URL scheme we can trust)
// is configured. Gitea's browse URL is derivable from its endpoint;
// github.com's is fixed; a GitHub Enterprise API endpoint is not
// reliably mappable to its web UI, so that case yields no URL rather
// than a guessed-wrong one.
func issueURLBuilder(ragCfg *config.RAGConfig) func(int64) string {
	switch {
	case ragCfg.Gitea != nil:
		base := strings.TrimRight(ragCfg.Gitea.Endpoint, "/")
		owner, repo := ragCfg.Gitea.Owner, ragCfg.Gitea.Repo
		return func(n int64) string {
			return fmt.Sprintf("%s/%s/%s/issues/%d", base, owner, repo, n)
		}
	case ragCfg.GitHub != nil && ragCfg.GitHub.Endpoint == "":
		owner, repo := ragCfg.GitHub.Owner, ragCfg.GitHub.Repo
		return func(n int64) string {
			return fmt.Sprintf("https://github.com/%s/%s/issues/%d", owner, repo, n)
		}
	default:
		return nil
	}
}

type handler struct {
	// logs/cloud are the single log source and escalation target of a
	// legacy (non-hybrid) config. router is non-nil exactly when
	// hybrid_routes is configured, in which case logs/cloud are unused
	// and every alert is routed by its labels instead — see route().
	logs       aiops.LogSource
	router     *hybridRouter
	summarizer *aiops.Summarizer // nil when no summarizer.endpoint is configured (cloud-only)
	// cloudOnlyLanguage is summary_language for a cloud-only gateway,
	// where there's no Summarizer to carry it; see summaryLanguage.
	cloudOnlyLanguage string
	notifier          *notify.Router // nil-safe; nil or channel-less means "no pushes"
	cloud             model.LLM      // nil if no cloud escalation target configured
	// legacyEscalations is cloud followed by cloud_fallbacks, built once
	// at startup. Nil means "derive a one-step chain from cloud", which
	// is what the many test-constructed handlers that only set cloud get.
	legacyEscalations []escalationStep
	// legacyLogSource labels the legacy log source in metrics: its type
	// ("loki", "cloudwatch", "gcp_logging", "docker", "elasticsearch", "none").
	legacyLogSource string
	escalation      config.EscalationConfig
	lookback        time.Duration
	limit           int
	webhookAuth     *config.WebhookAuthConfig // nil if the webhook endpoint requires no auth
	// webUIAuth is non-nil exactly when webUIAuthMiddleware actually
	// verifies Basic Auth on the web routes — see actorFromRequest's doc
	// comment for why this has to be checked before trusting an
	// Authorization header as an audit actor, not just whether one was
	// sent.
	webUIAuth *config.WebhookAuthConfig
	// trustedProxy is webui_trusted_proxy; nil when unset. See
	// trustedProxy.identity for why only its source ranges count.
	trustedProxy *trustedProxy
	async        bool // respond 202 and analyze in the background (config.webhook_async)

	rag rag.Store // nil if RAG is disabled
	// judgments is nil when RAG is off or incident_judgments is missing.
	judgments judgmentStore
	// batchConfirm is true only when the store supports grouping *and*
	// the incidents table actually has dup_of (migrate_0003). Checked
	// once at startup rather than per request: a missing column is a
	// deployment state, not something that changes under us, and probing
	// information_schema on every page load would be silly.
	//
	// False keeps the pending list working without batch confirm, so an
	// operator who upgraded the binary but hasn't run the migration isn't
	// left with a broken page over an optional feature.
	batchConfirm    bool
	ragEmbedder     *rag.Embedder // nil if RAG is disabled
	ragTopK         int
	ragShowSimilar  bool
	ragSimThreshold float64
	maskLogExcerpt  bool               // config.RAGConfig.MaskLogExcerpt — see pkg/mask
	metricsCtx      *metricsContext    // metrics_source; nil = off
	tracer          trace.Tracer       // no-op unless tracing.enabled; nil in tests = no-op
	publicBaseURL   string             // prefix for /incidents links in notifications; "" renders bare paths
	issueURL        func(int64) string // issue number → browse URL; nil if not derivable
	tracker         tracker.Tracker    // nil if no issue tracker (Gitea/GitHub) is configured

	closeIssueOnWebConfirm bool   // config.RAGConfig.CloseIssueOnWebConfirm
	giteaWebhookSecret     string // "" disables POST /webhook/gitea-issues entirely
	githubWebhookSecret    string // "" disables POST /webhook/github-issues entirely

	metrics *metrics.Counters // nil-safe; see pkg/metrics

	// audit is always non-nil (audit.NoopLogger{} when rag.audit_log isn't
	// set) so every call site can record unconditionally — see pkg/audit.
	audit audit.Logger

	// judgeClient is nil unless config.yaml's judge.api_key is set. When
	// set, every alert that the existing self-report/always_cloud signal
	// (aiops.ShouldEscalate) did NOT already decide to escalate also gets
	// an independent Jev (TypeSafe AI) read — see applyJudge and
	// pkg/judge's package doc. Jev is additive only: it can turn a
	// non-escalating alert into an escalating one, never the reverse.
	judgeClient            *judge.Client
	judgeEscalateThreshold float64       // config.JudgeConfig.EscalateThreshold, defaulted to 0.70 if unset
	judgeTimeout           time.Duration // config.JudgeConfig.TimeoutSec, defaulted to 10s; bounds applyJudge's context
	judgeAlwaysEscalate    []string      // config.JudgeConfig.AlwaysEscalate(): alertnames that escalate whatever the judge says

	// maintenanceMu guards maintenanceWindows and maintenanceWindowDefs.
	// Both were write-once-at-startup, read-only-after fields until PUT
	// /maintenance-windows (maintenance_api.go) made them mutable at
	// runtime from a different goroutine than the many concurrent
	// summarizeOne calls reading them — hence the lock, where before
	// there was none.
	maintenanceMu      sync.RWMutex
	maintenanceWindows []maintenance.Window
	// maintenanceWindowDefs mirrors maintenanceWindows in its original,
	// GET-able form: maintenance.Window's schedule/start/end fields are
	// unexported (parsed, not serializable), so this is what GET
	// /maintenance-windows actually returns.
	maintenanceWindowDefs []config.MaintenanceWindow

	// inFlight counts running analyses (sync or async) so shutdown can
	// drain them — http.Server.Shutdown only waits for open requests,
	// which in async mode have long since returned 202.
	inFlight sync.WaitGroup

	dedupMu  sync.Mutex
	recentFP map[string]time.Time // fingerprint -> last-processed time, see claimFingerprint

	escalationMu          sync.Mutex
	escalationWindowStart time.Time
	escalationCount       int

	// tgActions is nil unless telegram_actions.enabled — see tgactions.go.
	tgActions *telegramActions
	// slackActions is nil unless slack_actions.enabled — see slackactions.go.
	slackActions *slackActions

	// outbox is nil unless webhook_outbox is on and its table exists —
	// see outbox.go.
	outbox outbox.Store

	// ha is nil unless ha.enabled: then dedup, max_per_hour, maintenance
	// windows and Telegram buttons are shared through Postgres and a
	// leader lease decides who polls Telegram — see ha.go.
	ha *haState
}

// recordAudit is a nil-safe wrapper around h.audit.Record — the same
// nil-tolerant idiom pkg/metrics uses for h.metrics (see Counters' doc
// comment), so the many test-constructed `&handler{}` literals across this
// package that don't set audit don't all need to remember
// audit.NoopLogger{} just to avoid a nil-interface panic. Errors are
// logged, never returned — see pkg/audit.Logger.Record's doc comment on
// why an audit write must never block or fail the operation it records.
func (h *handler) recordAudit(ctx context.Context, e audit.Entry) {
	if h.audit == nil {
		return
	}
	if err := h.audit.Record(ctx, e); err != nil {
		log.Printf("audit: record %s: %v", e.Action, err)
	}
}

// currentMaintenanceWindows returns the currently-active maintenance
// windows under a read lock. Always call this instead of reading
// h.maintenanceWindows directly — see maintenanceMu's doc comment.
func (h *handler) currentMaintenanceWindows() []maintenance.Window {
	h.maintenanceMu.RLock()
	defer h.maintenanceMu.RUnlock()
	return h.maintenanceWindows
}

// allowEscalation reports whether an escalation to Cloud is still within
// escalation.max_per_hour, claiming a slot if so. escalation.MaxPerHour
// <= 0 means unlimited. The window is fixed (not sliding): it resets to a
// fresh hour the first time an escalation is attempted after the previous
// window expired, rather than tracking each escalation's own expiry —
// simpler, and "at most N per rolling-ish hour" is all this needs to be a
// useful spend guardrail, not a precise rate limiter.
func (h *handler) allowEscalation() bool {
	if h.escalation.MaxPerHour <= 0 {
		return true
	}
	if ok, shared := h.haAllowEscalation(); shared {
		return ok
	}
	h.escalationMu.Lock()
	defer h.escalationMu.Unlock()
	now := time.Now()
	if now.Sub(h.escalationWindowStart) >= time.Hour {
		h.escalationWindowStart = now
		h.escalationCount = 0
	}
	if h.escalationCount >= h.escalation.MaxPerHour {
		return false
	}
	h.escalationCount++
	return true
}

// checkWebhookAuth reports whether the request is authorized to hit the
// webhook — always true when webhookAuth isn't configured (the default;
// see WebhookAuthConfig's doc comment on why that's not itself a
// contradiction). Uses constant-time comparison so a timing side-channel
// can't be used to guess the password one byte at a time.
func (h *handler) checkWebhookAuth(r *http.Request) bool {
	if h.webhookAuth == nil {
		return true
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(h.webhookAuth.Username)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(h.webhookAuth.Password)) == 1
	return userOK && passOK
}

// dedupWindow bounds how long a fingerprint is considered "already
// handled" after being claimed. It only needs to be longer than
// Alertmanager's own retry cadence for one notification attempt (its
// webhook timeout times a couple of retries, plus group_interval) — not
// how long the alert might stay firing. A still-firing alert that
// genuinely persists past this window and gets redelivered (e.g. a
// repeat_interval re-notification) is treated as a fresh episode and
// re-analyzed; that's an acceptable tradeoff for not needing an "is this
// alert still active" signal from Alertmanager, which the webhook
// payload alone doesn't reliably give.
//
// recentFP lives only in process memory (see the handler struct below) —
// a restart clears it. In the narrow window right after a restart, a
// retry that lands inside what would have been the old dedup window can
// reprocess and re-file an issue. Not persisted on purpose: the fix would
// mean every deployment needs a durable store just for this, when RAG
// (the one store this service already has) is itself optional. A rare,
// harmless-worst-case duplicate on restart is the accepted tradeoff.
// (ha.enabled is the exception: there the claim lives in Postgres, shared
// by every replica — see ha.go.)
const dedupWindow = 10 * time.Minute

// claimFingerprint reports whether this is the first time this alert
// fingerprint has been seen within dedupWindow (and records it as seen
// now) — false means the caller should skip it as a duplicate delivery
// of an episode already being handled. An empty fingerprint always
// claims true (defensive: real Alertmanager payloads always carry one,
// but nothing here should silently drop an alert just because a
// synthetic/test payload omitted it).
func (h *handler) claimFingerprint(fp string) bool {
	if fp == "" {
		return true
	}
	if ok, shared := h.haClaimFingerprint(fp); shared {
		return ok
	}
	h.dedupMu.Lock()
	defer h.dedupMu.Unlock()
	if h.recentFP == nil {
		h.recentFP = make(map[string]time.Time)
	}
	now := time.Now()
	if seenAt, ok := h.recentFP[fp]; ok && now.Sub(seenAt) < dedupWindow {
		return false
	}
	h.recentFP[fp] = now
	for k, t := range h.recentFP {
		if now.Sub(t) >= dedupWindow {
			delete(h.recentFP, k)
		}
	}
	return true
}

// clearFingerprint drops the dedup entry for a fingerprint whose alert
// just resolved, so if the same alert fires again later as a genuinely
// new episode it isn't mistaken for a duplicate of the old one.
func (h *handler) clearFingerprint(fp string) {
	h.haClearFingerprint(fp)
	h.dedupMu.Lock()
	defer h.dedupMu.Unlock()
	delete(h.recentFP, fp)
}

// alertResult is one entry in the JSON array returned by
// handleAlertmanagerWebhook — one per alert in the incoming payload.
// Exactly one of Summary/Error is set.
type alertResult struct {
	AlertName  string `json:"alert_name"`
	Host       string `json:"host,omitempty"`
	Summary    string `json:"summary,omitempty"`
	AnalyzedBy string `json:"analyzed_by,omitempty"` // "local" or "cloud" or "suppressed"
	// EscalatedTo names which escalation target answered when AnalyzedBy
	// is "cloud": the escalation_targets name in hybrid mode, the provider
	// in legacy mode. Separate from AnalyzedBy so that field's existing
	// values (which RAG records and dashboards key on) never change.
	EscalatedTo string `json:"escalated_to,omitempty"`
	Error       string `json:"error,omitempty"`

	muted     bool                     // not exported to JSON; controls whether notification is skipped
	similar   []notify.SimilarIncident // past confirmed incidents above the similarity threshold, for notifications
	pendingID int64                    // this alert's own captured record id, 0 if RAG/capture is off or failed
	// mitigationNote is the one-line pointer to an escalation's
	// mitigation plan for notifications (see mitigationNote()).
	mitigationNote string
	// note is a one-line explanation for the notification when an
	// escalation guard kept this alert local (see escalation_guard.go).
	note string
	// escInput is set only when telegram_actions is on and this alert
	// stayed on a local result with somewhere to escalate to: what the
	// escalate button reruns.
	escInput *escalationInput
}

func (h *handler) handleAlertmanagerWebhook(w http.ResponseWriter, r *http.Request) {
	h.handleAlertWebhook(w, r, "alertmanager", aiops.ParseWebhook)
}

// handleAlertWebhook is the shared body of every alert webhook endpoint:
// auth, body cap, parse, then the dedup/fan-out below. parse is the only
// thing that differs per source (see pkg/alertsource); source names it in
// the log line a rejected non-Alertmanager payload gets, since those come
// from a field mapping an operator wrote and a 400 alone gives the sender
// little to go on.
func (h *handler) handleAlertWebhook(w http.ResponseWriter, r *http.Request, source string, parse func([]byte) (*aiops.WebhookPayload, error)) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.checkWebhookAuth(r) {
		h.metrics.IncWebhookAuthRejectedTotal()
		w.Header().Set("WWW-Authenticate", `Basic realm="victoria-gateway"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// An Alertmanager payload is a few KB even for a large group; the cap
	// only exists so a misbehaving or hostile client can't make the
	// process buffer an arbitrarily large body in memory.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		http.Error(w, fmt.Sprintf("read body: %v", err), http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()
	if len(body) > maxWebhookBodyBytes {
		http.Error(w, fmt.Sprintf("request body exceeds %d bytes", maxWebhookBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}

	payload, err := parse(body)
	if err != nil {
		if source != "alertmanager" {
			log.Printf("webhook/%s: rejected payload: %v", source, err)
		}
		http.Error(w, err.Error(), alertsource.HTTPStatus(err)) // 400 unless a source says otherwise (403 bad signature, 502 provider unreachable)
		return
	}

	// Filter first (cheap, and must stay a plain sequential loop —
	// claimFingerprint/clearFingerprint mutate shared dedup state and
	// deciding what to skip has to happen before any concurrent work
	// starts, not interleaved with it), then fan the surviving alerts out
	// concurrently. A single payload can carry several alerts, and each
	// one blocks on Loki + a local LLM call + possibly a cloud escalation
	// + RAG/tracker calls — running them one at a time meant a payload of
	// N alerts took roughly N times as long to answer Alertmanager, which
	// is exactly the kind of latency that made Alertmanager's own webhook
	// timeout matter in the first place.
	var toProcess []aiops.Alert
	for _, alert := range payload.Alerts {
		// A "resolved" delivery means the problem stopped, not that
		// there's something new to diagnose — analyzing it would just
		// waste an LLM call and file a second Gitea issue for the same
		// episode. Alertmanager's own telegram_configs (in
		// alertmanager.yml, separate from this webhook) already tells
		// the human it resolved; this only clears the dedup entry so a
		// later, genuinely new firing of the same alert isn't treated as
		// a duplicate of the old episode.
		if alert.Status == "resolved" {
			h.clearFingerprint(alert.Fingerprint)
			h.metrics.IncResolvedSkippedTotal()
			continue
		}

		// Alertmanager retries a notification attempt it considers
		// failed (its own webhook timeout, or its dispatch loop
		// superseding a still-in-flight attempt) by POSTing the same
		// still-firing alert again — without this, each retry runs the
		// full analysis again and files another Gitea issue for what is
		// the same episode. claimFingerprint is a short-window dedup (see
		// its doc comment), not permanent — the same alertname firing
		// again as a genuinely new episode later still gets analyzed.
		if !h.claimFingerprint(alert.Fingerprint) {
			log.Printf("aiops: alert %q (fingerprint=%s) already processed recently, skipping duplicate delivery", alert.Labels["alertname"], alert.Fingerprint)
			h.metrics.IncDedupSkippedTotal()
			continue
		}

		// Always overwritten: a body that set this field itself must not
		// get to claim another source's allowed_sources.
		alert.Source = alertSourceID(source)
		toProcess = append(toProcess, alert)
	}

	// Async mode: the filtering/dedup above already decided what will be
	// processed, so Alertmanager gets its answer now — a 202 with counts —
	// instead of waiting out the slowest analysis (minutes, on a cloud
	// escalation) and timing out. The analyses run as tracked background
	// goroutines; their results reach humans via notification channels,
	// which was always the real delivery path (the sync response body is
	// read by nothing but curl).
	if h.async {
		for _, alert := range toProcess {
			h.dispatchAsync(alert, h.outboxAdd(r.Context(), alert))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		if err := json.NewEncoder(w).Encode(struct {
			Status   string `json:"status"`
			Accepted int    `json:"accepted"`
		}{Status: "accepted", Accepted: len(toProcess)}); err != nil {
			log.Printf("aiops: encode response: %v", err)
		}
		return
	}

	// Each goroutine only ever writes its own index, so results needs no
	// mutex — index isolation, not locking, is what makes this safe.
	results := make([]alertResult, len(toProcess))
	var wg sync.WaitGroup
	for i, alert := range toProcess {
		wg.Add(1)
		h.inFlight.Add(1)
		go func(i int, alert aiops.Alert) {
			defer wg.Done()
			defer h.inFlight.Done()
			results[i] = h.processAlert(alert)
		}(i, alert)
	}
	wg.Wait()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Results []alertResult `json:"results"`
	}{Results: results}); err != nil {
		log.Printf("aiops: encode response: %v", err)
	}
}

// maxWebhookBodyBytes caps POST /webhook/alertmanager's body; larger
// requests get 413. 4 MiB is roughly a thousand times a typical grouped
// Alertmanager payload.
const maxWebhookBodyBytes = 4 << 20

// processAlert analyzes one alert and pushes the result. A failed
// analysis is logged here in both sync and async mode: in async mode
// there is no response body to carry res.Error, so without this line a
// failure only surfaced as a notification (if any channel is set up)
// and a metrics tick.
func (h *handler) processAlert(alert aiops.Alert) alertResult {
	ctx, span := h.tr().Start(context.Background(), "alert", trace.WithAttributes(
		attribute.String("alert.name", alert.Labels["alertname"]),
		attribute.String("alert.source", alert.Source),
		attribute.String("alert.status", alert.Status),
		attribute.String("alert.fingerprint", alert.Fingerprint),
	))
	res := h.summarizeOneCtx(ctx, alert)
	if res.Error != "" {
		log.Printf("aiops: alert %q failed: %s", res.AlertName, res.Error)
	}
	_, nspan := h.tr().Start(ctx, "notify")
	h.notifyResult(res, alert.Labels)
	nspan.End()
	observe.End(span, res.Error,
		attribute.String("alert.host", res.Host),
		attribute.String("vg.analyzed_by", res.AnalyzedBy),
		attribute.String("vg.escalated_to", res.EscalatedTo),
	)
	return res
}

// summarizeOne handles a single alert end to end. Failures for one alert
// (bad host label, Loki unreachable, LLM error) are captured in the result
// rather than aborting the whole webhook request — a payload can carry
// multiple alerts, and one bad one shouldn't blank out the rest.
func (h *handler) summarizeOne(alert aiops.Alert) alertResult {
	return h.summarizeOneCtx(context.Background(), alert)
}

// summarizeOneCtx is summarizeOne with the trace context processAlert
// opened; each step below gets a child span (no-op unless tracing is on).
func (h *handler) summarizeOneCtx(ctx context.Context, alert aiops.Alert) (res alertResult) {
	route := h.route(alert.Labels)
	h.metrics.IncAlertsTotal(route.metricLabel())
	analysisStart := time.Now()
	defer func() {
		h.metrics.ObserveAnalysisDuration(time.Since(analysisStart))
		if res.Error != "" {
			h.metrics.IncAlertsErrorTotal(route.metricLabel())
		}
	}()

	res.AlertName = alert.Labels["alertname"]

	// Maintenance window check: before doing any Loki/LLM work, see if
	// this alert is suppressed (skip entirely) or muted (analyze but
	// don't push). Check uses the alert's full label set so matchers can
	// reference any label, not just host/alertname.
	if windows := h.currentMaintenanceWindows(); len(windows) > 0 {
		action, windowName := maintenance.CheckAll(windows, time.Now(), alert.Labels)
		switch action {
		case maintenance.ActionSuppress:
			log.Printf("aiops: alert %q suppressed by maintenance window %q", res.AlertName, windowName)
			h.metrics.IncMaintenanceSuppressedTotal()
			res.Summary = fmt.Sprintf("suppressed by maintenance window %q", windowName)
			res.AnalyzedBy = "suppressed"
			return
		case maintenance.ActionMute:
			log.Printf("aiops: alert %q muted by maintenance window %q (will analyze but not push)", res.AlertName, windowName)
			h.metrics.IncMaintenanceMutedTotal()
			res.muted = true
		}
	}

	display, identity, ok := alert.LogIdentity()
	if !ok {
		res.Error = fmt.Sprintf("alert has neither \"host\"/\"instance\" nor \"namespace\"+\"pod\" labels (fingerprint=%s)", alert.Fingerprint)
		return
	}
	res.Host = display

	start, err := alert.StartTime()
	if err != nil {
		res.Error = fmt.Sprintf("parse startsAt: %v", err)
		return
	}

	if route.logs == nil {
		// Unreachable for a validated config (hybrid_routes must end in a
		// default route); reported per-alert rather than panicking.
		res.Error = "no log source matched this alert (hybrid_routes has no default route?)"
		return
	}
	if route.name != "" {
		log.Printf("aiops: alert %q routed via %s → log source %q, escalation %q", res.AlertName, route.name, route.logSourceName, route.escalationNames())
	}

	queryIdentity := identity.ForLogQuery()
	if queryIdentity.Host != identity.Host {
		log.Printf("aiops: alert %q log search host %q is a URL, searching for its hostname %q instead", res.AlertName, identity.Host, queryIdentity.Host)
	}
	// The window starts lookback before startsAt (the alert's vg_lookback
	// annotation, else loki.lookback_sec), and error lines are kept ahead
	// of newer info lines when the window holds more than limit — see
	// logwindow.go.
	lookback := alertLookback(alert, h.lookback)
	if lookback != h.lookback {
		log.Printf("aiops: alert %q uses its %s annotation: logs from %s before startsAt", res.AlertName, lookbackAnnotation, lookback)
	}
	logs, _, err := h.queryAlertLogs(ctx, res.AlertName, route, queryIdentity, start.Add(-lookback), time.Now())
	if err != nil {
		res.Error = fmt.Sprintf("log query: %v", err)
		return
	}

	// metrics_source: the numbers behind the alert ride along as an
	// annotation, added before masking so they get the same redaction.
	_, mspan := h.tr().Start(ctx, "metrics.attach")
	alert = h.attachMetrics(alert, start)
	mspan.End()

	// From here on alert and logs are what leaves the process (both model
	// prompts, the embedder, Jev, the stored record), so they are the
	// redacted copies when rag.mask_log_excerpt is on — see masking.go.
	alert, logs = h.maskInputs(alert, logs)

	_, rspan := h.tr().Start(ctx, "rag.retrieve")
	ragContext, similar := h.retrieveRAGContext(alert, logs)
	observe.End(rspan, "", attribute.Int("rag.similar", len(similar)))
	ragContext = h.maskText(ragContext)
	res.similar = similar

	// Cloud first: an always_cloud alert, or every alert when no local
	// summarizer is configured, goes straight to the route's escalation
	// target — running the local model first would only add its latency
	// to an answer that's already decided. The local model (if there is
	// one) becomes the fallback: it runs only when the cloud call can't
	// be made (max_per_hour used up) or fails. Jev is skipped on this
	// path, as on the local-unavailable one below: it judges a local
	// summary, and the escalation decision is already made.
	//
	// gate applies allowed_sources and escalation.skip_if_recently_confirmed
	// at each point below where an escalation would happen; with neither
	// configured it hands back route.escalations unchanged.
	gate := h.newEscalationGate(alert, route)
	cloudTried := false
	if first, reason := h.cloudFirst(res.AlertName, route); first {
		cloudTried = true
		steps, allowed, why := gate.check(reason)
		if !allowed {
			res.note = gate.note
			if h.summarizer == nil {
				log.Printf("aiops: alert %q not analyzed: %s, and there is no local summarizer to fall back to (cloud-only)", res.AlertName, why)
				res.Error = fmt.Sprintf("cloud analysis skipped: %s, and no local summarizer is configured to fall back to", why)
				return
			}
		} else if !h.allowEscalation() {
			h.metrics.IncEscalationRateLimitedTotal(steps[0].display)
			h.auditEscalationRateLimited(alert, reason)
			if h.summarizer == nil {
				log.Printf("aiops: alert %q not analyzed: escalation.max_per_hour is already reached this hour, and there is no local summarizer to fall back to (cloud-only)", res.AlertName)
				res.Error = "cloud analysis skipped: escalation.max_per_hour reached, and no local summarizer is configured to fall back to"
				return
			}
			log.Printf("aiops: alert %q would go to the cloud (%s) but escalation.max_per_hour is already reached this hour; analyzing with the local model instead", res.AlertName, reason)
		} else {
			cloudResult, step, cloudErr := h.runEscalationTraced(ctx, steps, alert, logs, ragContext, reason)
			cloudResult = h.maskResult(cloudResult)
			if cloudErr == nil {
				res.AnalyzedBy = "cloud"
				res.EscalatedTo = step.display
				res.Summary = cloudResult.Summary
				var issue int64
				res.pendingID, issue = h.captureIncident(alert, logs, cloudResult, res.AnalyzedBy, res.EscalatedTo)
				res.mitigationNote = h.mitigationNote(res.AlertName, cloudResult.Mitigation, issue)
				return
			}
			if h.summarizer == nil {
				res.Error = fmt.Sprintf("cloud analysis failed, and there is no local summarizer to fall back to (cloud-only): %v", cloudErr)
				return
			}
			log.Printf("aiops: cloud analysis failed for alert %q (%s); falling back to the local model: %v", res.AlertName, reason, cloudErr)
		}
	}

	localStart := time.Now()
	_, lspan := h.tr().Start(ctx, "llm.local")
	local, err := h.summarizer.Summarize(alert, logs, ragContext)
	observe.End(lspan, observe.ErrText(err), attribute.Bool("llm.escalate_requested", err == nil && local.Escalate))
	h.metrics.ObserveLocalLLMDuration(time.Since(localStart))
	local = h.maskResult(local)
	if err != nil {
		if cloudTried {
			res.Error = fmt.Sprintf("summarize: %v (the cloud was tried first and couldn't answer either)", err)
			return
		}
		if !aiops.IsLLMUnavailable(err) || len(route.escalations) == 0 {
			res.Error = fmt.Sprintf("summarize: %v", err)
			return
		}
		// Every local model is down, but this route has somewhere to
		// escalate to: hand the alert over instead of failing it. Jev is
		// skipped — it judges the local summary, and there isn't one.
		log.Printf("aiops: local summarizer unavailable for alert %q, escalating instead: %v", res.AlertName, err)
		steps, allowed, why := gate.check(reasonLocalUnavailable)
		if !allowed {
			res.note = gate.note
			res.Error = fmt.Sprintf("summarize: %v; cloud escalation skipped: %s", err, why)
			return
		}
		if !h.allowEscalation() {
			log.Printf("aiops: alert %q would escalate (%s) but escalation.max_per_hour is already reached this hour", res.AlertName, reasonLocalUnavailable)
			h.metrics.IncEscalationRateLimitedTotal(steps[0].display)
			h.auditEscalationRateLimited(alert, reasonLocalUnavailable)
			res.Error = fmt.Sprintf("summarize: %v; cloud escalation skipped: escalation.max_per_hour reached", err)
			return
		}
		cloudResult, step, cloudErr := h.runEscalationTraced(ctx, steps, alert, logs, ragContext, reasonLocalUnavailable)
		cloudResult = h.maskResult(cloudResult)
		if cloudErr != nil {
			res.Error = fmt.Sprintf("summarize: %v; cloud escalation (%s) also failed: %v", err, reasonLocalUnavailable, cloudErr)
			return
		}
		res.AnalyzedBy = "cloud"
		res.EscalatedTo = step.display
		res.Summary = cloudResult.Summary
		var issue int64
		res.pendingID, issue = h.captureIncident(alert, logs, cloudResult, res.AnalyzedBy, res.EscalatedTo)
		res.mitigationNote = h.mitigationNote(res.AlertName, cloudResult.Mitigation, issue)
		return
	}
	if local.ParseFailed {
		log.Printf("aiops: local model reply for alert %q was not valid structured JSON; showing raw reply", res.AlertName)
	}

	result := local
	res.AnalyzedBy = "local"

	// cloudTried: this alert already had its cloud attempt above (or was
	// refused one by max_per_hour), so the local answer is final — no
	// second escalation, no second max_per_hour charge.
	escalate, reason := false, ""
	if !cloudTried {
		escalate, reason = aiops.ShouldEscalate(res.AlertName, local, h.escalation.AlwaysCloud)
		escalate, reason = h.applyJudge(res.AlertName, local, escalate, reason)
	}

	if escalate && len(route.escalations) == 0 {
		if route.name != "" {
			log.Printf("aiops: alert %q would escalate (%s) but route %q has no escalation target", res.AlertName, reason, route.name)
		} else {
			log.Printf("aiops: alert %q would escalate (%s) but no cloud is configured", res.AlertName, reason)
		}
		h.metrics.IncEscalationNoTargetTotal(route.metricLabel())
		escalate = false
	}
	var steps []escalationStep
	if escalate {
		var allowed bool
		if steps, allowed, _ = gate.check(reason); !allowed {
			res.note = gate.note
			escalate = false
		}
	}
	if escalate && !h.allowEscalation() {
		log.Printf("aiops: alert %q would escalate (%s) but escalation.max_per_hour is already reached this hour; staying on the local result", res.AlertName, reason)
		h.metrics.IncEscalationRateLimitedTotal(steps[0].display)
		h.auditEscalationRateLimited(alert, reason)
		escalate = false
	}
	if escalate {
		// Escalation failing isn't fatal to the alert — the local
		// summary is still a real (if less confident) answer, and an
		// operator seeing it plus runEscalation's log lines knows to
		// double-check it themselves rather than getting nothing.
		if cloudResult, step, cloudErr := h.runEscalationTraced(ctx, steps, alert, logs, ragContext, reason); cloudErr == nil {
			result = h.maskResult(cloudResult)
			res.AnalyzedBy = "cloud"
			res.EscalatedTo = step.display
		}
	}

	res.Summary = result.Summary
	var issue int64
	res.pendingID, issue = h.captureIncident(alert, logs, result, res.AnalyzedBy, res.EscalatedTo)
	res.mitigationNote = h.mitigationNote(res.AlertName, result.Mitigation, issue)
	// The escalate button reruns on the targets this alert's source may
	// use (allowed_sources applies to a button press like any other
	// escalation); no such target, no button. skip_if_recently_confirmed
	// doesn't remove it: pressing it is a person deciding to escalate.
	if (h.tgActions != nil || h.slackActions != nil) && res.AnalyzedBy == "local" && len(gate.allowed) > 0 {
		res.escInput = &escalationInput{alert: alert, logs: logs, ragContext: ragContext, steps: gate.allowed}
	}
	return
}

// queryAlertLogs runs one alert's log query on route's log source: error
// lines first (see logwindow.go), an unsafe search term treated as "no
// logs" rather than a failure, and a host-wide retry when a container
// filter found nothing. It has no side effects beyond metrics, spans and
// log lines, so the webhook pipeline and the A2A triage path share it.
func (h *handler) queryAlertLogs(ctx context.Context, alertName string, route alertRoute, queryIdentity aiops.LogIdentity, start, end time.Time) ([]aiops.LogEntry, int, error) {
	logQueryStart := time.Now()
	qctx, qspan := h.tr().Start(ctx, "logs.query", trace.WithAttributes(attribute.String("vg.route", route.name)))
	logs, errLines, err := queryLogsErrorsFirst(qctx, route.logs, queryIdentity, start, end, h.limit)
	observe.End(qspan, observe.ErrText(err), attribute.Int("logs.count", len(logs)), attribute.Int("logs.error_lines", errLines))
	h.metrics.ObserveLokiQueryDuration(route.logSourceName, time.Since(logQueryStart))
	if errors.Is(err, aiops.ErrUnsafeSearchTerm) {
		// The query was never sent: the alert's identity can't be
		// searched for safely, even after ForLogQuery reduced a URL to
		// its hostname. Carry on without logs, the same as a query that
		// found nothing.
		log.Printf("aiops: alert %q log query skipped on log source %q, summarizing without logs: %v", alertName, route.logSourceName, err)
		h.metrics.IncLogQueryRefusedTotal(route.logSourceName)
		logs, err = nil, nil
	}
	if err == nil && len(logs) == 0 && queryIdentity.Container != "" {
		// The container label may not match how the log stream is
		// labeled (cAdvisor and Loki can name the same container
		// differently). A host-wide search is what v1.19 did, so fall
		// back to it rather than summarizing with no logs at all.
		log.Printf("aiops: alert %q found no logs for container %q on host %q, searching the whole host instead", alertName, queryIdentity.Container, queryIdentity.Host)
		hostOnly := queryIdentity
		hostOnly.Container = ""
		qctx, qspan := h.tr().Start(ctx, "logs.query", trace.WithAttributes(attribute.Bool("logs.host_fallback", true)))
		logs, errLines, err = queryLogsErrorsFirst(qctx, route.logs, hostOnly, start, end, h.limit)
		observe.End(qspan, observe.ErrText(err), attribute.Int("logs.count", len(logs)), attribute.Int("logs.error_lines", errLines))
	}
	return logs, errLines, err
}

// route resolves which log source and escalation target an alert uses:
// the hybrid router's pick when hybrid_routes is configured, otherwise the
// single legacy logs/cloud pair (with an empty name, so summarizeOne logs
// nothing extra and legacy deployments' output is unchanged).
func (h *handler) route(labels map[string]string) alertRoute {
	if h.router != nil {
		return h.router.pick(labels)
	}
	r := alertRoute{logs: h.logs, logSourceName: h.legacyLogSource, escalations: h.legacyEscalations}
	if r.escalations == nil && h.cloud != nil {
		r.escalations = []escalationStep{{display: h.cloud.Backend(), llm: h.cloud}}
	}
	return r
}

// applyJudge asks Jev (pkg/judge) for an independent escalation read and
// OR-merges it with the existing signal (existing/existingReason, from
// aiops.ShouldEscalate): existing already true always wins unchanged —
// Jev only ever has the power to turn a non-escalating alert into an
// escalating one, never the reverse, so this call can only widen
// escalation coverage, not narrow it. No-op (returns existing/
// existingReason unchanged) if judgeClient is nil (config.yaml's
// judge.api_key unset — the default). Runs synchronously with its own
// short timeout so a slow/unreachable Jev API can't materially delay
// alert processing; a failed call is logged and treated as "no
// additional signal," identical to Jev being disabled — it can never
// itself cause an alert that should escalate to get stuck on local.
func (h *handler) applyJudge(alertName string, local aiops.SummarizeResult, existing bool, existingReason string) (bool, string) {
	if h.judgeClient == nil {
		return existing, existingReason
	}
	// The context used to be a fixed 8s, which silently cut off a
	// self-hosted model configured with timeout_sec: 30 (Nemotron on a Mac
	// Studio needs ~9s for a long summary). Follow the configured timeout
	// instead, with a second of slack so the HTTP client's own timeout
	// fires first and reports the clearer error.
	timeout := h.judgeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Second)
	defer cancel()

	always, _ := aiops.MatchAlwaysCloud(alertName, h.judgeAlwaysEscalate)
	judgment, err := h.judgeClient.JudgeEscalation(ctx, alertName, local.Summary)
	if err != nil {
		log.Printf("judge: evaluation failed for alert %q, falling back to the existing escalation signal: %v", alertName, err)
	} else {
		log.Printf("judge: alert=%q severity=%.2f/3(conf=%.2f) escalate_probability=%.2f threshold=%.2f local_model_escalate=%v always_escalate=%v",
			alertName, judgment.Severity, judgment.SeverityConfidence, judgment.EscalateProbability, h.judgeEscalateThreshold, local.Escalate, always)
	}
	return combineEscalation(existing, existingReason, always, judgment, err, h.judgeEscalateThreshold)
}

// combineEscalation is applyJudge's pure decision logic, split out so the
// three required scenarios (Jev says escalate but existing doesn't; Jev
// says no but existing does; Jev call fails outright) are unit-testable
// without an HTTP mock. existing/existingReason always wins when true —
// Jev is additive, never able to downgrade an escalation the existing
// self-report/always_cloud logic already decided on. judgeErr non-nil
// (any failure: timeout, non-2xx, malformed response) is treated
// identically to Jev being disabled — falls back to existing unchanged,
// never blocks it.
//
// alwaysEscalate (the alertname is in judge.always_escalate_alerts) wins
// over the judge's number and over a failed judge call: the reason says
// reason=always_escalate and carries the probability when there is one,
// so the judge's miss stays visible for calibration.
func combineEscalation(existing bool, existingReason string, alwaysEscalate bool, judgment judge.EscalationJudgment, judgeErr error, threshold float64) (bool, string) {
	if existing {
		return existing, existingReason
	}
	if alwaysEscalate {
		if judgeErr != nil {
			return true, "reason=always_escalate: alertname is in judge.always_escalate_alerts (judge call failed)"
		}
		return true, fmt.Sprintf("reason=always_escalate: alertname is in judge.always_escalate_alerts (judge escalate_probability %.2f, threshold %.2f)", judgment.EscalateProbability, threshold)
	}
	if judgeErr != nil {
		return false, ""
	}
	if judgment.EscalateProbability >= threshold {
		return true, fmt.Sprintf("Jev escalate_probability %.2f >= threshold %.2f", judgment.EscalateProbability, threshold)
	}
	return false, ""
}

// captureIncident records what was just analyzed as a Pending RAG record
// — not retrievable by Search until someone confirms it (via `note
// --id` directly, or `sync`/a tracker webhook reading a linked issue's
// closing comment). This runs on every successfully analyzed alert when
// RAG is enabled, whether or not Gitea is configured: capture always
// happens, filing an issue is just one (optional) way to eventually get
// a resolution back. Best-effort like retrieveRAGContext — failures are
// logged, never fail the alert itself. Returns the new record's id (0 on
// any failure/no-op path) so the caller can put a direct confirm link in
// the alert's own notification — see notifyResult/notify.Message.PendingURL
// — and the tracker issue it filed (0 if none), which is where a
// mitigation plan ends up.
// maxLogExcerpt keeps the stored row a reasonable size; the full log is in Loki anyway.
const maxLogExcerpt = 4000

// tailExcerpt keeps the last max bytes of s as text Postgres will accept: a
// cut inside a multi-byte character, or a log line that was never valid UTF-8,
// would otherwise make the whole incident fail to insert.
func tailExcerpt(s string, max int) string {
	if len(s) > max {
		s = s[len(s)-max:]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
}

func (h *handler) captureIncident(alert aiops.Alert, logs []aiops.LogEntry, result aiops.SummarizeResult, analyzedBy, escalatedTo string) (id, issueNumber int64) {
	if h.rag == nil || h.ragEmbedder == nil {
		return 0, 0
	}

	host, _, _ := alert.AffectedIdentity()
	logLines := make([]string, len(logs))
	for i, l := range logs {
		logLines[i] = l.Line
	}
	// Embedded on the final analysis result rather than the raw
	// pre-analysis alert text retrieveRAGContext uses for its query — the
	// summary is a richer description of what this incident actually was,
	// which is what a future similar incident should match against.
	embedding, err := h.ragEmbedder.Embed(rag.BuildQueryText(alert.Labels["alertname"], host, result.Summary, logLines))
	if err != nil {
		log.Printf("aiops: rag capture embed failed, incident not recorded: %v", err)
		h.metrics.IncRAGCaptureFailuresTotal()
		return 0, 0
	}

	if h.tracker != nil {
		title := fmt.Sprintf("[%s] %s", alert.Labels["alertname"], host)
		analyzedLabel := analyzedBy
		if escalatedTo != "" {
			analyzedLabel = fmt.Sprintf("%s → %s", analyzedBy, escalatedTo)
		}
		n, err := h.tracker.CreateIssue(context.Background(), title, issueBody(h.summaryLanguage(), analyzedLabel, result))
		if err != nil {
			log.Printf("aiops: create issue failed, capturing without a linked issue: %v", err)
			h.metrics.IncTrackerCreateIssueFailuresTotal()
		} else {
			issueNumber = n
		}
	}

	logExcerpt := tailExcerpt(strings.Join(logLines, "\n"), maxLogExcerpt)
	// Opt-in only (rag.mask_log_excerpt) — off by default because the
	// actual content of a log line is usually the root-cause signal, not
	// noise. summarizeOne already hands this function redacted logs (see
	// masking.go), so this second pass is a no-op for that caller (the
	// redaction is idempotent); it stays so a future caller that passes
	// raw logs still can't store them. See pkg/mask's package doc and the
	// README's "What data this stores, and where it goes" section.
	logExcerpt = h.maskText(logExcerpt)

	rec := rag.Record{
		AlertName:        alert.Labels["alertname"],
		Host:             host,
		LogExcerpt:       logExcerpt,
		Summary:          result.Summary,
		GiteaIssueNumber: issueNumber,
		EmbeddingModel:   h.ragEmbedder.Model(),
	}
	id, err = h.rag.InsertPending(context.Background(), rec, embedding)
	if err != nil {
		log.Printf("aiops: rag insert pending failed: %v", err)
		h.metrics.IncRAGCaptureFailuresTotal()
		return 0, issueNumber
	}
	h.metrics.IncRAGCaptureTotal()
	h.recordAnalysis(id, escalatedTo != "")
	if issueNumber != 0 {
		log.Printf("aiops: captured pending incident id=%d, filed gitea issue #%d", id, issueNumber)
	} else {
		log.Printf("aiops: captured pending incident id=%d (no gitea issue)", id)
	}
	return id, issueNumber
}

// retrieveRAGContext looks up past incidents similar to this alert, if
// RAG is enabled. It returns two views of one search: the formatted
// prompt context (all top-K hits — a weak match is still context for the
// model) and the similar-incident references worth showing a human
// (filtered by the similarity threshold, since a notification link is a
// claim, not a hint). It's best-effort: any failure (embedding endpoint
// down, Postgres unreachable) is logged and treated as "nothing found"
// rather than failing the alert — a broken RAG store shouldn't take down
// the summarizer's core job.
func (h *handler) retrieveRAGContext(alert aiops.Alert, logs []aiops.LogEntry) (string, []notify.SimilarIncident) {
	if h.rag == nil || h.ragEmbedder == nil {
		return "", nil
	}

	host, _, _ := alert.AffectedIdentity()
	description := alert.Annotations["description"]
	if description == "" {
		description = alert.Annotations["summary"]
	}
	logLines := make([]string, len(logs))
	for i, l := range logs {
		logLines[i] = l.Line
	}
	queryText := rag.BuildQueryText(alert.Labels["alertname"], host, description, logLines)

	searchStart := time.Now()
	defer func() { h.metrics.ObserveRAGSearchDuration(time.Since(searchStart)) }()

	embedding, err := h.ragEmbedder.Embed(queryText)
	if err != nil {
		log.Printf("aiops: rag embed failed, continuing without past-incident context: %v", err)
		h.metrics.IncRAGSearchFailuresTotal()
		return "", nil
	}

	records, err := h.rag.Search(context.Background(), embedding, h.ragTopK)
	if err != nil {
		log.Printf("aiops: rag search failed, continuing without past-incident context: %v", err)
		h.metrics.IncRAGSearchFailuresTotal()
		return "", nil
	}
	return rag.FormatContextInLanguage(h.summaryLanguage(), records), h.similarIncidents(records)
}

// similarIncidents converts search hits above the similarity threshold
// into notification references — issue URL when the record has one,
// /incidents/{id} (prefixed with public_base_url if configured)
// otherwise, so every confirmed record is reachable one way or the
// other.
func (h *handler) similarIncidents(records []rag.Record) []notify.SimilarIncident {
	if !h.ragShowSimilar {
		return nil
	}
	var out []notify.SimilarIncident
	for _, r := range records {
		if r.Similarity < h.ragSimThreshold {
			continue
		}
		s := notify.SimilarIncident{Date: r.CreatedAt.Format("2006-01-02")}
		if r.GiteaIssueNumber != 0 && h.issueURL != nil {
			s.Ref = fmt.Sprintf("#%d %s (%s)", r.GiteaIssueNumber, r.AlertName, r.Host)
			s.URL = h.issueURL(r.GiteaIssueNumber)
		} else {
			s.Ref = fmt.Sprintf("incident/%d — %s (%s)", r.ID, r.AlertName, r.Host)
			s.URL = fmt.Sprintf("%s/incidents/%d", h.publicBaseURL, r.ID)
		}
		out = append(out, s)
	}
	return out
}

// notifyResult pushes one alert's outcome through the notification
// router. This is the only place the summary actually reaches a human —
// the webhook's HTTP response body is read by nothing (Alertmanager
// discards it), so without this push the LLM's answer would be computed
// and then thrown away. Failures inside channels are logged and counted,
// never returned: a broken push shouldn't change the webhook's HTTP
// response to Alertmanager, which would just make Alertmanager retry
// pointlessly.
func (h *handler) notifyResult(res alertResult, labels map[string]string) {
	if !h.notifier.Enabled() {
		return
	}
	if res.muted {
		return
	}
	var pendingURL string
	if res.pendingID != 0 {
		pendingURL = fmt.Sprintf("%s/pending/%d", h.publicBaseURL, res.pendingID)
	}
	h.notifier.Dispatch(notify.Message{
		AlertName:   res.AlertName,
		Host:        res.Host,
		Summary:     res.Summary,
		AnalyzedBy:  res.AnalyzedBy,
		EscalatedTo: res.EscalatedTo,
		Error:       res.Error,
		Similar:     res.similar,
		PendingURL:  pendingURL,

		MitigationNote: res.mitigationNote,
		Note:           res.note,
		Lang:           h.summaryLanguage(),
		Actions:        h.telegramButtons(res, labels),
		SlackActions:   h.slackButtons(res, labels),
	}, labels)
}
