package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/internal/pgtest"
	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/hastate"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
	"github.com/gordonwei/victoria-gateway/pkg/model"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/outbox"
)

// These run two gateway "replicas" — two handlers, each with its own
// connection pools, as two pods would have — against one real Postgres
// (VG_TEST_POSTGRES_DSN, see internal/pgtest). Skipped without it.

// countingLLM is a local model that counts calls and takes a moment to
// answer, so concurrent deliveries really overlap.
func delayedCountingLLM(t *testing.T, reply string, delay time.Duration, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": reply}}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

type haReplica struct {
	h  *handler
	ch *syncChannel
}

func (r *haReplica) sent() []notify.Message {
	r.ch.mu.Lock()
	defer r.ch.mu.Unlock()
	return append([]notify.Message(nil), r.ch.sent...)
}

func newHAReplica(t *testing.T, dsn, lokiURL, llmURL, cloudURL string, haCfg *config.HAConfig) *haReplica {
	t.Helper()
	ch := &syncChannel{}
	router, err := notify.NewRouter([]notify.Channel{ch}, []notify.Route{{Default: true, Channels: []string{"test"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, lokiURL, llmURL)
	h.notifier = router
	h.metrics = &metrics.Counters{}
	h.cloud = model.NewAnthropicClient(model.AnthropicClientConfig{Endpoint: cloudURL, APIKey: "k", Model: "m"})
	h.escalation = config.EscalationConfig{MaxPerHour: 5}
	cfg := &config.Config{
		RAG: &config.RAGConfig{Enabled: true, PostgresDSN: dsn},
		HA:  haCfg,
	}
	if err := h.setupHA(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.ha.db.Close() })
	return &haReplica{h: h, ch: ch}
}

// The key property: the same alert delivered to both replicas at once —
// Alertmanager retrying onto the other pod, or two Alertmanagers in a
// cluster each sending — is analyzed, escalated, charged against
// max_per_hour and notified exactly once.
func TestHA_TwoReplicasSameAlertExactlyOnce(t *testing.T) {
	dsn := pgtest.Schema(t)
	loki := newFakeLoki(t)
	defer loki.Close()
	var llmCalls atomic.Int32
	llm := delayedCountingLLM(t, `{"summary":"local guess","confidence":"low","escalate":true,"reason":"not sure"}`, 300*time.Millisecond, &llmCalls)
	cloudCalls := 0
	cloud := countingCloud(t, "cloud analysis", http.StatusOK, &cloudCalls)
	ha := &config.HAConfig{Enabled: true, LeaseSec: 3}
	a := newHAReplica(t, dsn, loki.URL, llm.URL, cloud.URL, ha)
	b := newHAReplica(t, dsn, loki.URL, llm.URL, cloud.URL, ha)

	body := alertmanagerPayloadWithFingerprint("firing", "fp-race")
	const deliveries = 10
	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make([]int, deliveries)
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rep := []*haReplica{a, b}[i%2]
			<-start
			rec := httptest.NewRecorder()
			rep.h.handleAlertmanagerWebhook(rec, httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", bytes.NewReader(body)))
			codes[i] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()
	a.h.inFlight.Wait()
	b.h.inFlight.Wait()

	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("delivery %d: status %d", i, c)
		}
	}
	if n := llmCalls.Load(); n != 1 {
		t.Errorf("local model called %d times across replicas, want 1", n)
	}
	if cloudCalls != 1 {
		t.Errorf("cloud called %d times across replicas, want 1", cloudCalls)
	}
	sent := append(a.sent(), b.sent()...)
	if len(sent) != 1 || sent[0].AnalyzedBy != "cloud" {
		t.Errorf("notifications = %+v, want exactly one cloud result", sent)
	}
	used, err := (&hastate.RateWindow{DB: a.h.ha.db, Name: "escalation"}).Used(context.Background(), time.Hour)
	if err != nil || used != 1 {
		t.Errorf("shared max_per_hour used = %d (%v), want 1", used, err)
	}
	t.Logf("%d deliveries over 2 replicas: %d local call(s), %d cloud call(s), %d notification(s), %d max_per_hour slot(s) used",
		deliveries, llmCalls.Load(), cloudCalls, len(sent), used)

	// Resolved on one replica clears it for both: the next firing on the
	// other one is a new episode.
	rec := httptest.NewRecorder()
	a.h.handleAlertmanagerWebhook(rec, httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", bytes.NewReader(alertmanagerPayloadWithFingerprint("resolved", "fp-race"))))
	rec = httptest.NewRecorder()
	b.h.handleAlertmanagerWebhook(rec, httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", bytes.NewReader(body)))
	if n := llmCalls.Load(); n != 2 {
		t.Errorf("refiring after resolve: local model called %d times in total, want 2", n)
	}
}

// max_per_hour is one budget across replicas, not one per replica.
func TestHA_EscalationBudgetAcrossReplicas(t *testing.T) {
	dsn := pgtest.Schema(t)
	loki := newFakeLoki(t)
	defer loki.Close()
	var llmCalls atomic.Int32
	llm := delayedCountingLLM(t, `{"summary":"local guess","confidence":"low","escalate":true,"reason":"not sure"}`, 0, &llmCalls)
	cloudCalls := 0
	cloud := countingCloud(t, "cloud analysis", http.StatusOK, &cloudCalls)
	ha := &config.HAConfig{Enabled: true}
	a := newHAReplica(t, dsn, loki.URL, llm.URL, cloud.URL, ha)
	b := newHAReplica(t, dsn, loki.URL, llm.URL, cloud.URL, ha)
	a.h.escalation.MaxPerHour, b.h.escalation.MaxPerHour = 3, 3

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rep := []*haReplica{a, b}[i%2]
			rec := httptest.NewRecorder()
			fp := "fp-" + string(rune('a'+i))
			rep.h.handleAlertmanagerWebhook(rec, httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", bytes.NewReader(alertmanagerPayloadWithFingerprint("firing", fp))))
		}(i)
	}
	wg.Wait()
	if llmCalls.Load() != 8 {
		t.Fatalf("local calls = %d, want 8 distinct alerts analyzed", llmCalls.Load())
	}
	if cloudCalls != 3 {
		t.Errorf("cloud calls = %d across two replicas, want max_per_hour = 3 in total", cloudCalls)
	}
}

// A replica that dies with an accepted-but-unfinished analysis: the
// leader re-runs it once the dead replica's heartbeat is older than the
// lease — and never touches a live replica's in-flight row.
func TestHA_DeadReplicasOutboxIsTakenOver(t *testing.T) {
	dsn := pgtest.Schema(t)
	loki := newFakeLoki(t)
	defer loki.Close()
	release := make(chan struct{})
	stuck := newBlockingLLM(t, "never", make(chan struct{}, 1), release)
	// Cleanups run last-in first-out: unblock the stuck handler before
	// closing its server (Close waits for it).
	t.Cleanup(stuck.Close)
	t.Cleanup(func() { close(release) })
	var llmCalls atomic.Int32
	fast := delayedCountingLLM(t, "survivor's analysis", 0, &llmCalls)
	cloud := httptest.NewServer(http.NotFoundHandler())
	defer cloud.Close()
	ha := &config.HAConfig{Enabled: true, LeaseSec: 3}

	withOutbox := func(r *haReplica) *outbox.PGStore {
		ob, err := outbox.OpenPostgres(dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ob.Close() })
		ob.SetOwner(r.h.ha.id)
		r.h.outbox = ob
		r.h.async = true
		return ob
	}
	dying := newHAReplica(t, dsn, loki.URL, stuck.URL, cloud.URL, ha)
	withOutbox(dying)
	survivor := newHAReplica(t, dsn, loki.URL, fast.URL, cloud.URL, ha)
	ob := withOutbox(survivor)

	// The dying replica accepts an alert; its analysis hangs. It never
	// starts its heartbeat loop: from here on it is "dead" once its one
	// start-up heartbeat ages past the lease.
	rec := httptest.NewRecorder()
	dying.h.handleAlertmanagerWebhook(rec, httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", bytes.NewReader(alertmanagerPayloadWithFingerprint("firing", "fp-orphan"))))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d", rec.Code)
	}
	if n := pendingCount(t, ob); n != 1 {
		t.Fatalf("outbox rows = %d, want 1", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	survivor.h.startHA(ctx)
	defer func() { cancel(); survivor.h.inFlight.Wait(); survivor.h.stopHA() }()

	deadline := time.Now().Add(4 * 3 * time.Second)
	for len(survivor.sent()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the dead replica's analysis was not taken over (leader=%v)", survivor.h.ha.elector.IsLeader())
		}
		time.Sleep(50 * time.Millisecond)
	}
	survivor.h.inFlight.Wait()
	if got := survivor.sent(); len(got) != 1 || got[0].Summary != "survivor's analysis" {
		t.Fatalf("notifications = %+v", got)
	}
	if n := pendingCount(t, ob); n != 0 {
		t.Errorf("outbox rows after the take-over = %d, want 0", n)
	}
	if !strings.Contains(scrape(t, survivor.h.metrics), "victoria_gateway_ha_leader 1") {
		t.Error("survivor's /metrics doesn't show it as leader")
	}
}

// Telegram: a button sent by one replica is pressed while the other one
// is the leader doing the polling; the press is handled exactly once.
func TestHA_TelegramButtonAcrossReplicas(t *testing.T) {
	dsn := pgtest.Schema(t)
	tg := newFakeTelegram(t)
	cloudCalls := 0
	cloud := countingCloud(t, "cloud root cause analysis", http.StatusOK, &cloudCalls)
	tgCfg := &config.TelegramActionsConfig{Enabled: true, AllowedUserIDs: []int64{tgTestUser}, HMACSecret: tgTestSecret, PollTimeoutSec: 1}
	mk := func() *haReplica {
		ch := &syncChannel{}
		router, _ := notify.NewRouter([]notify.Channel{ch}, []notify.Route{{Default: true, Channels: []string{"test"}}}, nil)
		h := &handler{notifier: router, audit: &syncAudit{}, metrics: &metrics.Counters{}, escalation: config.EscalationConfig{MaxPerHour: 5},
			cloud: anthropicAt(cloud.URL)}
		cfg := &config.Config{
			Telegram:        config.TelegramConfig{BotToken: tgTestToken, ChatID: tgTestChat},
			TelegramActions: tgCfg,
			RAG:             &config.RAGConfig{Enabled: true, PostgresDSN: dsn},
			HA:              &config.HAConfig{Enabled: true, LeaseSec: 3},
		}
		h.tgActions = newTelegramActions(cfg, h, tg.srv.URL, nil)
		if err := h.setupHA(cfg); err != nil {
			t.Fatal(err)
		}
		return &haReplica{h: h, ch: ch}
	}
	sender, poller := mk(), mk()

	ctx, cancel := context.WithCancel(context.Background())
	poller.h.startHA(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !poller.h.ha.elector.IsLeader() {
		if time.Now().After(deadline) {
			t.Fatal("poller never became leader")
		}
		time.Sleep(20 * time.Millisecond)
	}

	res := alertResult{
		AlertName: "cpu_high", Host: "test-host", Summary: "local says cpu", AnalyzedBy: "local",
		escInput: &escalationInput{
			alert: aiops.Alert{Labels: tgLabels, StartsAt: time.Now().Format(time.RFC3339)},
			logs:  []aiops.LogEntry{{Line: "cpu at 97%"}},
			steps: sender.h.route(tgLabels).escalations,
		},
	}
	buttons := sender.h.telegramButtons(res, tgLabels)
	esc := buttonData(t, buttons, "☁️")
	tg.push(tgTestUser, tgTestChat, esc)
	tg.push(tgTestUser, tgTestChat, esc) // double press

	deadline = time.Now().Add(10 * time.Second)
	for {
		answers, _ := tg.snapshot()
		if len(answers) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("answers = %v", answers)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	poller.h.inFlight.Wait()
	poller.h.stopHA()
	_ = sender.h.ha.db.Close()

	if cloudCalls != 1 {
		t.Errorf("cloud called %d times, want 1", cloudCalls)
	}
	if got := poller.sent(); len(got) != 1 || got[0].Summary != "cloud root cause analysis" {
		t.Errorf("escalation result on the polling replica = %+v", got)
	}
	answers, _ := tg.snapshot()
	if !strings.Contains(strings.Join(answers, "|"), "已經處理過") {
		t.Errorf("second press not refused as already used: %v", answers)
	}
}

// Under ha, Slack buttons live in Postgres like Telegram's: a button one
// replica sent can be pressed through the other (Slack's request lands
// on whichever pod the load balancer picks), and only once in total.
func TestHA_SlackButtonAcrossReplicas(t *testing.T) {
	dsn := pgtest.Schema(t)
	mk := func() *slackRig {
		r := newSlackRig(t, 5)
		cfg := &config.Config{
			SlackActions: &config.SlackActionsConfig{Enabled: true, SigningSecret: slackTestSecret, AllowedUserIDs: []string{slackTestUser}},
			RAG:          &config.RAGConfig{Enabled: true, PostgresDSN: dsn},
			HA:           &config.HAConfig{Enabled: true, LeaseSec: 3},
		}
		if err := r.h.setupHA(cfg); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.h.ha.db.Close() })
		return r
	}
	sender, other := mk(), mk()

	sender.h.notifyResult(sender.localResult(), tgLabels)
	posts, _ := sender.slack.snapshot()
	if len(posts) != 1 {
		t.Fatalf("chat.postMessage calls = %d", len(posts))
	}
	msg := decodePost(t, posts[0])
	ack := buttonValue(t, msg, "✅")
	// Each rig only posts to its own fake response_url, so the same press
	// is built once per replica.
	other.press(t, pressBody(t, msg, slackTestUser, slackTestChannel, ack, "/actions/1", other.slack.srv.URL))   // through the replica that didn't send it
	sender.press(t, pressBody(t, msg, slackTestUser, slackTestChannel, ack, "/actions/1", sender.slack.srv.URL)) // and again through the one that did

	_, first := other.slack.snapshot()
	if len(first) != 1 || strings.Contains(first[0], "已經處理過") {
		t.Fatalf("press via the other replica: responses = %v", first)
	}
	_, second := sender.slack.snapshot()
	if len(second) != 1 || !strings.Contains(second[0], "已經處理過") {
		t.Fatalf("second press must be refused as already handled: %v", second)
	}
	if got := strings.Join(other.audit.actions(), ","); !strings.Contains(got, "slack.ack") {
		t.Errorf("other replica audit = %s", got)
	}
}
