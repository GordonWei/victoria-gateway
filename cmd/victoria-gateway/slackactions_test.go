package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/alertmanager"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/slackactions"
)

// Every test here runs against a fake Slack on loopback: a fake Web API
// (chat.postMessage) and fake response_url endpoints. Nothing reaches
// Slack. The block_actions requests are built the way Slack builds them:
// the message blocks the gateway posted are echoed back, the body is
// form-encoded with the JSON in "payload", and it is signed with the
// signing secret over "v0:{timestamp}:{body}".

const (
	slackTestSecret  = "slack-signing-secret-for-tests-0"
	slackTestToken   = "test-slack-bot-token-not-real"
	slackTestChannel = "C0EXAMPLE1"
	slackTestUser    = "U0EXAMPLE1"
)

type fakeSlack struct {
	mu        sync.Mutex
	posts     []string // chat.postMessage bodies
	responses []string // response_url bodies
	srv       *httptest.Server
}

func newFakeSlack(t *testing.T) *fakeSlack {
	f := &fakeSlack{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/chat.postMessage":
			if r.Header.Get("Authorization") != "Bearer "+slackTestToken {
				_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
				return
			}
			f.posts = append(f.posts, string(b))
			_, _ = io.WriteString(w, `{"ok":true,"channel":"C0EXAMPLE1","ts":"1733561234.000100"}`)
		case strings.HasPrefix(r.URL.Path, "/actions/"):
			f.responses = append(f.responses, string(b))
			_, _ = io.WriteString(w, "ok")
		default:
			t.Errorf("unexpected request to fake Slack: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) snapshot() (posts, responses []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posts...), append([]string(nil), f.responses...)
}

type slackRig struct {
	h          *handler
	slack      *fakeSlack
	sil        *fakeSilencer
	audit      *syncAudit
	cloudCalls *int
	cloud      *httptest.Server
}

func newSlackRig(t *testing.T, maxPerHour int) *slackRig {
	t.Helper()
	calls := 0
	r := &slackRig{slack: newFakeSlack(t), sil: &fakeSilencer{}, audit: &syncAudit{}, cloudCalls: &calls}
	r.cloud = countingCloud(t, "cloud root cause analysis", http.StatusOK, r.cloudCalls)
	t.Cleanup(r.cloud.Close)
	cfg := &config.Config{
		Notifications: &config.NotificationsConfig{
			Channels: []config.NotifyChannelConfig{{Name: "slack-ops", Type: "slack", BotToken: slackTestToken, Channel: slackTestChannel}},
			Routes:   []config.NotifyRouteConfig{{Default: true, Channels: []string{"slack-ops"}}},
		},
		SlackActions: &config.SlackActionsConfig{Enabled: true, SigningSecret: slackTestSecret, AllowedUserIDs: []string{slackTestUser}, SilenceDurationSec: 1800},
	}
	r.h = &handler{
		audit:      r.audit,
		metrics:    &metrics.Counters{},
		escalation: config.EscalationConfig{MaxPerHour: maxPerHour},
	}
	notifier, err := buildNotifier(cfg, r.h.metrics)
	if err != nil {
		t.Fatal(err)
	}
	// buildNotifier made the real SlackChannel; point it at the fake.
	sc := notifierSlackChannel(t, notifier)
	sc.SetAPIBase(r.slack.srv.URL + "/api")
	r.h.notifier = notifier
	r.h.slackActions = newSlackActions(cfg, r.h, r.sil, r.slack.srv.URL+"/actions/")
	return r
}

// notifierSlackChannel returns the SlackChannel buildNotifier made for
// "slack-ops", checking that slack_actions turned its buttons on.
func notifierSlackChannel(t *testing.T, r *notify.Router) *notify.SlackChannel {
	t.Helper()
	ch, ok := r.Channel("slack-ops").(*notify.SlackChannel)
	if !ok || !ch.ActionsEnabled() {
		t.Fatalf("slack-ops is not an actions-enabled SlackChannel: %#v", ch)
	}
	return ch
}

func (r *slackRig) localResult() alertResult {
	return alertResult{
		AlertName: "cpu_high", Host: "test-host", Summary: "local says cpu", AnalyzedBy: "local",
		escInput: &escalationInput{
			alert: aiops.Alert{Labels: tgLabels, StartsAt: time.Now().Format(time.RFC3339)},
			logs:  []aiops.LogEntry{{Line: "cpu at 97%"}},
			steps: []escalationStep{{display: "anthropic", llm: anthropicAt(r.cloud.URL)}},
		},
	}
}

// postedMessage is a chat.postMessage body as the fake received it.
type postedMessage struct {
	Channel string           `json:"channel"`
	Text    string           `json:"text"`
	Blocks  []map[string]any `json:"blocks"`
}

func decodePost(t *testing.T, body string) postedMessage {
	t.Helper()
	var m postedMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// buttonValue returns the value of the button whose label starts with prefix.
func buttonValue(t *testing.T, m postedMessage, prefix string) string {
	t.Helper()
	for _, b := range m.Blocks {
		if b["block_id"] != notify.SlackActionsBlockID {
			continue
		}
		for _, e := range b["elements"].([]any) {
			el := e.(map[string]any)
			if strings.HasPrefix(el["text"].(map[string]any)["text"].(string), prefix) {
				return el["value"].(string)
			}
		}
	}
	t.Fatalf("no %q button in %+v", prefix, m.Blocks)
	return ""
}

// pressBody builds the form body Slack sends for a press of the button
// with value on message m.
func pressBody(t *testing.T, m postedMessage, user, channel, value, responsePath string, base string) []byte {
	t.Helper()
	payload := map[string]any{
		"type":       "block_actions",
		"user":       map[string]any{"id": user, "username": "oncall", "name": "oncall", "team_id": "T0EXAMPLE"},
		"api_app_id": "A0EXAMPLE",
		"token":      "REPLACE-deprecated-verification-token",
		"container":  map[string]any{"type": "message", "message_ts": "1733561234.000100", "channel_id": channel, "is_ephemeral": false},
		"trigger_id": "1733561240.1234567.0123456789abcdef0123456789abcdef",
		"team":       map[string]any{"id": "T0EXAMPLE", "domain": "example"},
		"enterprise": nil,
		"channel":    map[string]any{"id": channel, "name": "alerts"},
		"message": map[string]any{
			"bot_id": "B0EXAMPLE", "type": "message", "text": m.Text, "user": "U0BOTUSER",
			"ts": "1733561234.000100", "app_id": "A0EXAMPLE", "team": "T0EXAMPLE", "blocks": m.Blocks,
		},
		"state":        map[string]any{"values": map[string]any{}},
		"response_url": base + responsePath,
		"actions": []any{map[string]any{
			"action_id": "vg_action_0", "block_id": notify.SlackActionsBlockID, "type": "button", "value": value,
			"text": map[string]any{"type": "plain_text", "text": "x", "emoji": true}, "action_ts": "1733561240.123456",
		}},
	}
	pj, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(url.Values{"payload": {string(pj)}}.Encode())
}

// send POSTs body to the interactivity handler, signed at ts with secret
// (no headers at all when secret is empty), and returns the response.
func (r *slackRig) send(body []byte, ts time.Time, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, config.SlackInteractionsPath, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if secret != "" {
		s := strconv.FormatInt(ts.Unix(), 10)
		req.Header.Set("X-Slack-Request-Timestamp", s)
		req.Header.Set("X-Slack-Signature", slackactions.Sign(secret, s, body))
	}
	rec := httptest.NewRecorder()
	r.h.handleSlackInteraction(rec, req)
	return rec
}

// press sends a correctly signed press and waits for its background work.
func (r *slackRig) press(t *testing.T, body []byte) {
	t.Helper()
	rec := r.send(body, time.Now(), slackTestSecret)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("press answered %d %q", rec.Code, rec.Body.String())
	}
	r.h.inFlight.Wait()
}

func TestSlackButtons_DefaultOffSamePayload(t *testing.T) {
	// A slack channel without slack_actions: plain message, no buttons
	// issued, no endpoint.
	f := newFakeSlack(t)
	cfg := &config.Config{Notifications: &config.NotificationsConfig{
		Channels: []config.NotifyChannelConfig{{Name: "slack-ops", Type: "slack", BotToken: slackTestToken, Channel: slackTestChannel}},
		Routes:   []config.NotifyRouteConfig{{Default: true, Channels: []string{"slack-ops"}}},
	}}
	n, err := buildNotifier(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	sc := n.Channel("slack-ops").(*notify.SlackChannel)
	if sc.ActionsEnabled() {
		t.Fatal("actions on without slack_actions")
	}
	sc.SetAPIBase(f.srv.URL + "/api")
	h := &handler{notifier: n}
	h.notifyResult(alertResult{AlertName: "X", Host: "h", Summary: "s", AnalyzedBy: "local"}, tgLabels)
	posts, _ := f.snapshot()
	if len(posts) != 1 || posts[0] != `{"blocks":[{"text":{"text":"🚨 X (h)\n\ns","type":"mrkdwn","verbatim":true},"type":"section"}],"channel":"C0EXAMPLE1","text":"🚨 X (h)\n\ns","unfurl_links":false,"unfurl_media":false}` {
		t.Fatalf("posts = %v", posts)
	}
	rec := httptest.NewRecorder()
	h.handleSlackInteraction(rec, httptest.NewRequest(http.MethodPost, config.SlackInteractionsPath, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("endpoint answered %d with slack_actions off", rec.Code)
	}
	// And a webhook channel pointed at an incoming webhook is untouched
	// by slack_actions: same body as before, no buttons.
	wh := &fakeNotifyChannel{name: "test"}
	h2 := &handler{notifier: newTestRouter(t, wh), slackActions: newSlackRig(t, 5).h.slackActions}
	h2.notifyResult(alertResult{AlertName: "X", Host: "h", Summary: "s", AnalyzedBy: "local"}, tgLabels)
	if len(wh.sent) != 1 || wh.sent[0].Actions != nil || len(wh.sent[0].SlackActions) == 0 {
		t.Fatalf("message = %+v", wh.sent)
	}
}

func TestSlackActions_EndToEnd(t *testing.T) {
	r := newSlackRig(t, 5)
	base := r.slack.srv.URL
	r.h.notifyResult(r.localResult(), tgLabels)
	posts, _ := r.slack.snapshot()
	if len(posts) != 1 {
		t.Fatalf("chat.postMessage calls = %d", len(posts))
	}
	msg := decodePost(t, posts[0])
	if msg.Channel != slackTestChannel || len(msg.Blocks) != 2 {
		t.Fatalf("posted = %+v", msg)
	}
	ack, esc, sil := buttonValue(t, msg, "✅"), buttonValue(t, msg, "☁️"), buttonValue(t, msg, "🔕 靜默 30m")

	// Request-level refusals: nothing reaches the processor.
	good := pressBody(t, msg, slackTestUser, slackTestChannel, ack, "/actions/1", base)
	for _, tc := range []struct {
		name   string
		body   []byte
		ts     time.Time
		secret string
		want   int
	}{
		{"unsigned", good, time.Now(), "", http.StatusUnauthorized},
		{"wrong secret", good, time.Now(), "another-signing-secret-000000000", http.StatusUnauthorized},
		{"stale", good, time.Now().Add(-6 * time.Minute), slackTestSecret, http.StatusUnauthorized},
		{"from the future", good, time.Now().Add(6 * time.Minute), slackTestSecret, http.StatusUnauthorized},
		{"signed garbage", []byte("payload=%7Bnope"), time.Now(), slackTestSecret, http.StatusBadRequest},
		{"too large", []byte(strings.Repeat("a", maxWebhookBodyBytes+1)), time.Now(), slackTestSecret, http.StatusRequestEntityTooLarge},
	} {
		if rec := r.send(tc.body, tc.ts, tc.secret); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
	// A signature over one body doesn't cover another.
	req := httptest.NewRequest(http.MethodPost, config.SlackInteractionsPath, strings.NewReader(string(good)+"&x=1"))
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", slackactions.Sign(slackTestSecret, ts, good))
	rec := httptest.NewRecorder()
	r.h.handleSlackInteraction(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("tampered body: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r.h.handleSlackInteraction(rec, httptest.NewRequest(http.MethodGet, config.SlackInteractionsPath, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
	r.h.inFlight.Wait()
	if _, resp := r.slack.snapshot(); len(resp) != 0 || len(r.audit.actions()) != 0 {
		t.Fatalf("a refused request did something: responses=%v audit=%v", resp, r.audit.actions())
	}

	// Presses.
	r.press(t, pressBody(t, msg, "U0INTRUDER", slackTestChannel, ack, "/actions/2", base))
	r.press(t, pressBody(t, msg, slackTestUser, "C0OTHER", ack, "/actions/3", base))
	r.press(t, good) // ok
	r.press(t, good) // the same signed request again: a double click or a replay
	r.press(t, pressBody(t, msg, slackTestUser, slackTestChannel, esc, "/actions/4", base))
	r.press(t, pressBody(t, msg, slackTestUser, slackTestChannel, sil, "/actions/5", base))

	_, responses := r.slack.snapshot()
	if len(responses) != 6 {
		t.Fatalf("response_url posts = %d:\n%s", len(responses), strings.Join(responses, "\n"))
	}
	eph := func(text string) string {
		return `{"replace_original":false,"response_type":"ephemeral","text":"` + text + `"}`
	}
	if responses[0] != eph("你沒有權限使用這些按鈕。") || responses[1] != eph("這個按鈕不屬於本服務的通知群組。") || responses[3] != eph("這個按鈕已經處理過了。") {
		t.Errorf("refusals:\n%s\n%s\n%s", responses[0], responses[1], responses[3])
	}
	// The ack: the original message comes back with the outcome above the
	// buttons and without the ack button.
	section, _ := notify.MarshalSlackJSON(msg.Blocks[0])
	var actions map[string]any
	_ = json.Unmarshal(slackJSON(t, msg.Blocks[1]), &actions)
	actions["elements"] = actions["elements"].([]any)[1:]
	rest, _ := notify.MarshalSlackJSON(actions)
	wantAck := `{"blocks":[` + string(section) +
		`,{"elements":[{"emoji":true,"text":"✅ @oncall 已確認處理 cpu_high（test-host）","type":"plain_text"}],"type":"context"},` +
		string(rest) + `],"replace_original":true,"text":` + string(slackJSON(t, msg.Text)) + `}`
	if responses[2] != wantAck {
		t.Errorf("ack update:\n got %s\nwant %s", responses[2], wantAck)
	}
	if !strings.Contains(responses[4], `"replace_original":true`) || !strings.Contains(responses[4], "☁️ @oncall 要求立即升級 cpu_high（test-host），分析中…") ||
		strings.Contains(responses[4], esc) || !strings.Contains(responses[4], ack) {
		// The ack button is back: the update was made from the message as
		// it was when this press was sent (Slack echoes the message at
		// press time), which here is the original.
		t.Errorf("escalate update: %s", responses[4])
	}
	if !strings.Contains(responses[5], "🔕 @oncall 已靜默 cpu_high（test-host）30m，到期自動解除（silence sil-1）") {
		t.Errorf("silence update: %s", responses[5])
	}

	// The escalation ran once, in the background, and its result went out
	// as a new message without buttons.
	if *r.cloudCalls != 1 {
		t.Fatalf("cloud calls = %d", *r.cloudCalls)
	}
	posts, _ = r.slack.snapshot()
	if len(posts) != 2 || !strings.Contains(posts[1], "cloud root cause analysis") || strings.Contains(posts[1], notify.SlackActionsBlockID) {
		t.Fatalf("posts = %v", posts)
	}
	if len(r.sil.calls) != 1 || r.sil.calls[0].dur != 30*time.Minute || r.sil.calls[0].by != "victoria-gateway (slack user U0EXAMPLE1)" ||
		r.sil.calls[0].matchers[1] != alertmanager.NewExactMatcher("host", "test-host") {
		t.Fatalf("silence = %+v", r.sil.calls)
	}

	acts := strings.Join(r.audit.actions(), ",")
	for _, want := range []string{"slack.ack", "slack.escalate", "slack.silence", "escalation.trigger"} {
		if !strings.Contains(acts, want) {
			t.Errorf("audit missing %s: %s", want, acts)
		}
	}
	if n := strings.Count(acts, "slack.action_denied"); n != 3 {
		t.Errorf("denied presses audited %d times, want 3: %s", n, acts)
	}
	r.audit.mu.Lock()
	for _, e := range r.audit.entries {
		if strings.HasPrefix(e.Action, "slack.") && e.Actor != "slack:U0INTRUDER (oncall)" && e.Actor != "slack:U0EXAMPLE1 (oncall)" {
			t.Errorf("actor = %q", e.Actor)
		}
		if e.Action == "escalation.trigger" && !strings.Contains(e.Detail+e.Target, "slack button by user U0EXAMPLE1") {
			t.Errorf("escalation reason = %+v", e)
		}
	}
	r.audit.mu.Unlock()
	wantContains(t, "metrics", scrape(t, r.h.metrics),
		`victoria_gateway_slack_actions_total{action="ack",result="ok"} 1`,
		`victoria_gateway_slack_actions_total{action="escalate",result="ok"} 1`,
		`victoria_gateway_slack_actions_total{action="silence",result="ok"} 1`,
		`victoria_gateway_slack_actions_total{action="denied",result="already_used"} 1`,
		`victoria_gateway_slack_actions_total{action="denied",result="user_not_allowed"} 1`,
		`victoria_gateway_slack_actions_total{action="denied",result="wrong_channel"} 1`,
		`victoria_gateway_slack_actions_total{action="denied",result="request_signature"} 3`,
		`victoria_gateway_slack_actions_total{action="denied",result="request_stale"} 2`,
		`victoria_gateway_slack_actions_total{action="denied",result="bad_payload"} 1`,
		`victoria_gateway_slack_actions_total{action="denied",result="request_too_large"} 1`,
		`victoria_gateway_telegram_actions_total 0`)
}

func slackJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := notify.MarshalSlackJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// blockingSilencer holds CreateSilence until release is closed.
type blockingSilencer struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingSilencer) CreateSilence(ctx context.Context, _ []alertmanager.Matcher, _ time.Duration, _, _ string) (string, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return "sil-slow", nil
}

// Slack wants an answer within 3 seconds; a slow Alertmanager must not
// hold the HTTP response.
func TestSlackActions_AnswersBeforeSlowActionFinishes(t *testing.T) {
	r := newSlackRig(t, 5)
	bs := &blockingSilencer{started: make(chan struct{}), release: make(chan struct{})}
	r.h.slackActions.silencer = bs
	r.h.notifyResult(alertResult{AlertName: "cpu_high", Host: "test-host", Summary: "s", AnalyzedBy: "local"}, tgLabels)
	posts, _ := r.slack.snapshot()
	msg := decodePost(t, posts[0])
	body := pressBody(t, msg, slackTestUser, slackTestChannel, buttonValue(t, msg, "🔕"), "/actions/1", r.slack.srv.URL)

	start := time.Now()
	rec := r.send(body, time.Now(), slackTestSecret)
	if rec.Code != http.StatusOK || time.Since(start) > time.Second {
		t.Fatalf("answered %d after %s", rec.Code, time.Since(start))
	}
	<-bs.started // the silence is still being created
	if _, resp := r.slack.snapshot(); len(resp) != 0 {
		t.Fatal("responded before the action finished")
	}
	close(bs.release)
	r.h.inFlight.Wait()
	if _, resp := r.slack.snapshot(); len(resp) != 1 || !strings.Contains(resp[0], "sil-slow") {
		t.Fatalf("responses = %v", resp)
	}
}

func TestSlackActions_RateLimitedEscalateKeepsButton(t *testing.T) {
	r := newSlackRig(t, 1)
	if !r.h.allowEscalation() { // the hour's only slot is used
		t.Fatal("setup")
	}
	r.h.notifyResult(r.localResult(), tgLabels)
	posts, _ := r.slack.snapshot()
	msg := decodePost(t, posts[0])
	body := pressBody(t, msg, slackTestUser, slackTestChannel, buttonValue(t, msg, "☁️"), "/actions/1", r.slack.srv.URL)
	r.press(t, body)
	_, resp := r.slack.snapshot()
	if *r.cloudCalls != 0 || len(resp) != 1 || !strings.Contains(resp[0], `"response_type":"ephemeral"`) || !strings.Contains(resp[0], "max_per_hour") {
		t.Fatalf("cloud=%d responses=%v", *r.cloudCalls, resp)
	}
	r.h.escalationMu.Lock()
	r.h.escalationWindowStart = time.Now().Add(-2 * time.Hour)
	r.h.escalationMu.Unlock()
	r.press(t, body) // same button, next hour
	if *r.cloudCalls != 1 {
		t.Fatalf("cloud calls after the window reset = %d", *r.cloudCalls)
	}
}

func TestSlackActions_NonButtonPayloadIgnored(t *testing.T) {
	r := newSlackRig(t, 5)
	body := []byte(url.Values{"payload": {`{"type":"shortcut","user":{"id":"U0EXAMPLE1"},"callback_id":"x","trigger_id":"1.2.3"}`}}.Encode())
	r.press(t, body)
	if _, resp := r.slack.snapshot(); len(resp) != 0 || len(r.audit.actions()) != 0 {
		t.Fatal("a shortcut payload did something")
	}
}

func TestSecurityWarnings_SlackActionsUnlimitedEscalation(t *testing.T) {
	cfg := &config.Config{Cloud: &config.CloudConfig{Provider: "anthropic"}, SlackActions: &config.SlackActionsConfig{Enabled: true}}
	found := false
	for _, w := range securityWarnings(cfg) {
		if strings.Contains(w, "slack_actions is on with escalation.max_per_hour 0") {
			found = true
		}
	}
	if !found {
		t.Fatal("no warning for an unlimited escalate button")
	}
}
