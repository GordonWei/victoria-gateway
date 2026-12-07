package slackactions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// Nothing here talks to Slack: response URLs point at httptest servers.

// TestVerifyRequest_SlackDocumentedExample checks the implementation
// against the worked example in Slack's "Verifying requests from Slack"
// guide (a slash command body, but the signature scheme is the same for
// every request Slack signs). The values are Slack's published example,
// not credentials.
func TestVerifyRequest_SlackDocumentedExample(t *testing.T) {
	const secret = "8f742231b10e8888abcd99yyyzzz85a5" // leakcheck:allow (Slack's published example)
	const ts = "1531420618"
	body := "token=xyzz0WbapA4vBCDEFasx0q6G&team_id=T1DC2JH3J&team_domain=testteamnow&channel_id=G8PSS9T3V&channel_name=foobar&user_id=U2CERLKJA&user_name=roadrunner&command=%2Fwebhook-collect&text=&response_url=https%3A%2F%2Fhooks.slack.com%2Fcommands%2FT1DC2JH3J%2F397700885554%2F96rGlfmibIGlgcZRskXaIFfN&trigger_id=398738663015.47445629121.803a0bc887a14d10d2c447fce8b6703c" // leakcheck:allow
	const want = "v0=a2114d57b48eac39b9ad189dd8316235a7b4a8d21a10bd27519666489c69b503"
	if got := Sign(secret, ts, []byte(body)); got != want {
		t.Fatalf("Sign = %s, want Slack's %s", got, want)
	}
	h := http.Header{}
	h.Set("X-Slack-Request-Timestamp", ts)
	h.Set("X-Slack-Signature", want)
	if err := VerifyRequest(secret, h, []byte(body), time.Unix(1531420618+30, 0)); err != nil {
		t.Fatalf("VerifyRequest: %v", err)
	}
}

const testSecret = "test-signing-secret-0123456789ab"

func signedHeader(ts int64, body []byte) http.Header {
	h := http.Header{}
	s := strconv.FormatInt(ts, 10)
	h.Set("X-Slack-Request-Timestamp", s)
	h.Set("X-Slack-Signature", Sign(testSecret, s, body))
	return h
}

func TestVerifyRequest_Refusals(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte("payload=%7B%7D")
	if err := VerifyRequest(testSecret, signedHeader(now.Unix(), body), body, now); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	cases := []struct {
		name string
		h    http.Header
		body []byte
		want error
	}{
		{"no headers", http.Header{}, body, ErrUnsigned},
		{"timestamp not a number", func() http.Header {
			h := signedHeader(now.Unix(), body)
			h.Set("X-Slack-Request-Timestamp", "soon")
			return h
		}(), body, ErrUnsigned},
		{"5m01s old", signedHeader(now.Add(-MaxSkew-time.Second).Unix(), body), body, ErrStale},
		{"5m01s in the future", signedHeader(now.Add(MaxSkew+time.Second).Unix(), body), body, ErrStale},
		{"body changed after signing", signedHeader(now.Unix(), body), []byte("payload=%7B%7D "), ErrBadSignature},
		{"other secret", func() http.Header {
			h := signedHeader(now.Unix(), body)
			h.Set("X-Slack-Signature", Sign("another-secret-entirely-000000", strconv.FormatInt(now.Unix(), 10), body))
			return h
		}(), body, ErrBadSignature},
		{"signature without v0= prefix", func() http.Header {
			h := signedHeader(now.Unix(), body)
			h.Set("X-Slack-Signature", strings.TrimPrefix(h.Get("X-Slack-Signature"), "v0="))
			return h
		}(), body, ErrBadSignature},
		{"timestamp swapped after signing", func() http.Header {
			h := signedHeader(now.Unix(), body)
			h.Set("X-Slack-Request-Timestamp", strconv.FormatInt(now.Unix()-1, 10))
			return h
		}(), body, ErrBadSignature},
	}
	for _, c := range cases {
		if err := VerifyRequest(testSecret, c.h, c.body, now); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if err := VerifyRequest("", signedHeader(now.Unix(), body), body, now); !errors.Is(err, ErrUnsigned) {
		t.Errorf("empty secret accepted: %v", err)
	}
	// Exactly five minutes is still fine.
	if err := VerifyRequest(testSecret, signedHeader(now.Add(-MaxSkew).Unix(), body), body, now); err != nil {
		t.Errorf("request exactly %s old refused: %v", MaxSkew, err)
	}
}

// blockActionsFixture is a block_actions payload in the shape Slack's
// reference documents ("block_actions payload"), for a button on a
// message the app posted. message.blocks is what the app sent, echoed
// back; value is the button's value.
func blockActionsFixture(t *testing.T, user, channel, value string, blocks []map[string]any, responseURL string) string {
	t.Helper()
	bj, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	vj, _ := json.Marshal(value)
	return `{
  "type": "block_actions",
  "user": {"id": "` + user + `", "username": "oncall", "name": "oncall", "team_id": "T0EXAMPLE"},
  "api_app_id": "A0EXAMPLE",
  "token": "REPLACE-deprecated-verification-token",
  "container": {"type": "message", "message_ts": "1733561234.000100", "channel_id": "` + channel + `", "is_ephemeral": false},
  "trigger_id": "1733561240.1234567.0123456789abcdef0123456789abcdef",
  "team": {"id": "T0EXAMPLE", "domain": "example"},
  "enterprise": null,
  "is_enterprise_install": false,
  "channel": {"id": "` + channel + `", "name": "alerts"},
  "message": {
    "bot_id": "B0EXAMPLE", "type": "message", "text": "🚨 DiskFull (192.0.2.6)", "user": "U0BOTUSER", "ts": "1733561234.000100",
    "app_id": "A0EXAMPLE", "team": "T0EXAMPLE",
    "blocks": ` + string(bj) + `
  },
  "state": {"values": {}},
  "response_url": "` + responseURL + `",
  "actions": [{
    "action_id": "vg_action_0", "block_id": "vg_actions",
    "text": {"type": "plain_text", "text": "✅ Ack", "emoji": true},
    "value": ` + string(vj) + `, "type": "button", "action_ts": "1733561240.123456"
  }]
}`
}

func formBody(payload string) []byte {
	return []byte(url.Values{"payload": {payload}}.Encode())
}

func TestParsePayload(t *testing.T) {
	_, blocks := notify.SlackMessage(notify.Message{AlertName: "DiskFull", Host: "192.0.2.6", Summary: "s", AnalyzedBy: "local"},
		[]notify.Action{{Label: "✅ Ack", Data: "v1:x:y"}})
	p, err := ParsePayload(formBody(blockActionsFixture(t, "U0EXAMPLE1", "C0EXAMPLE1", "v1:x:y", blocks, "https://hooks.slack.com/actions/T0EXAMPLE/1/REPLACE")))
	if err != nil {
		t.Fatal(err)
	}
	if p.Type != "block_actions" || p.User.ID != "U0EXAMPLE1" || p.User.Username != "oncall" || p.ChannelID() != "C0EXAMPLE1" ||
		p.Container.MessageTS != "1733561234.000100" || len(p.Actions) != 1 || p.Actions[0].Value != "v1:x:y" ||
		p.Actions[0].BlockID != notify.SlackActionsBlockID || p.Message == nil || len(p.Message.Blocks) != 2 ||
		p.ResponseURL != "https://hooks.slack.com/actions/T0EXAMPLE/1/REPLACE" {
		t.Fatalf("parsed = %+v", p)
	}
	for _, bad := range []string{"", "payload=", "payload=%7Bnot-json", "payload=%7B%7D", "%zz"} {
		if _, err := ParsePayload([]byte(bad)); err == nil {
			t.Errorf("ParsePayload(%q) accepted", bad)
		}
	}
}

func TestValidResponseURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://hooks.slack.com/actions/T0/1/x": true,
		"http://hooks.slack.com/actions/T0/1/x":  false,
		"https://hooks.slack.com.example.com/x":  false,
		"https://example.com/actions":            false,
		"https://user@hooks.slack.com/actions":   false,
		"":                                       false,
	} {
		if got := ValidResponseURL(u, ""); got != want {
			t.Errorf("ValidResponseURL(%q) = %v", u, got)
		}
	}
}

func TestRewriteBlocks(t *testing.T) {
	_, blocks := notify.SlackMessage(notify.Message{AlertName: "DiskFull", Host: "192.0.2.6", Summary: "s", AnalyzedBy: "local"},
		[]notify.Action{{Label: "a", Data: "v-a"}, {Label: "b", Data: "v-b"}})
	raw := make([]json.RawMessage, len(blocks))
	for i, b := range blocks {
		raw[i], _ = json.Marshal(b)
	}
	got := RewriteBlocks(raw, "v-a", "✅ @oncall acknowledged")
	if len(got) != 3 || string(got[0]) != string(raw[0]) {
		t.Fatalf("blocks = %s", got)
	}
	if string(got[1]) != `{"elements":[{"emoji":true,"text":"✅ @oncall acknowledged","type":"plain_text"}],"type":"context"}` {
		t.Errorf("outcome block = %s", got[1])
	}
	if strings.Contains(string(got[2]), "v-a") || !strings.Contains(string(got[2]), "v-b") {
		t.Errorf("actions block = %s", got[2])
	}
	// The last button: the actions block goes, the outcome lines stay.
	got = RewriteBlocks(got, "v-b", "🔕 silenced")
	if len(got) != 3 || strings.Contains(string(got[2]), "actions") || !strings.Contains(string(got[2]), "silenced") {
		t.Fatalf("after the last button: %s", got)
	}
}

// fakeResponse records what is posted to a response_url.
type fakeResponse struct {
	mu     sync.Mutex
	bodies []string
	status int
	srv    *httptest.Server
}

func newFakeResponse(t *testing.T) *fakeResponse {
	f := &fakeResponse{status: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			t.Errorf("content-type %q", r.Header.Get("Content-Type"))
		}
		f.bodies = append(f.bodies, string(b))
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeResponse) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

type rec struct {
	mu      sync.Mutex
	audits  []string
	counts  []string
	presses []string
}

func newProcessor(t *testing.T, resp *fakeResponse, out tgactions.Outcome) (*Processor, *tgactions.Store, *rec) {
	r := &rec{}
	store := tgactions.NewStore(time.Hour, 10, nil)
	p := &Processor{
		Signer:    tgactions.NewSigner("button-key"),
		Store:     store,
		Responder: &Responder{AllowedPrefix: resp.srv.URL + "/", sleep: func(time.Duration) {}},
		Channels:  map[string]bool{"C0EXAMPLE1": true},
		Allowed:   map[string]bool{"U0EXAMPLE1": true},
		Exec: func(_ context.Context, k tgactions.Kind, payload any, u User) tgactions.Outcome {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.presses = append(r.presses, string(k)+" "+payload.(string)+" "+u.ID)
			return out
		},
		Audit: func(_ context.Context, actor, action, target, detail string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.audits = append(r.audits, actor+"|"+action+"|"+target+"|"+detail)
		},
		Count: func(a, res string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.counts = append(r.counts, a+"/"+res)
		},
		Lang: "en",
	}
	return p, store, r
}

func TestProcessor_ChecksAndResponses(t *testing.T) {
	resp := newFakeResponse(t)
	p, store, r := newProcessor(t, resp, tgactions.Outcome{Result: "ok", Toast: "Acknowledged.", Reply: "✅ @oncall acknowledged DiskFull (192.0.2.6)", Detail: "alertname=DiskFull"})
	nonces, _ := store.Issue([]tgactions.Kind{tgactions.KindAck}, "alert-1")
	value := p.Signer.Sign(nonces[tgactions.KindAck])
	_, blocks := notify.SlackMessage(notify.Message{AlertName: "DiskFull", Host: "192.0.2.6", Summary: "s", AnalyzedBy: "local"},
		[]notify.Action{{Label: "✅ Ack", Data: value}})
	ru := resp.srv.URL + "/actions/T0EXAMPLE/1/REPLACE"
	press := func(user, channel, v string) {
		pl, err := ParsePayload(formBody(blockActionsFixture(t, user, channel, v, blocks, ru)))
		if err != nil {
			t.Fatal(err)
		}
		p.Handle(context.Background(), pl)
	}
	parts := strings.Split(value, ":")
	forged := parts[0] + ":" + parts[1] + ":" + strings.Repeat("A", len(parts[2]))

	press("U0EXAMPLE1", "C0OTHER", value)    // another channel
	press("U0INTRUDER", "C0EXAMPLE1", value) // not allowed
	press("U0EXAMPLE1", "C0EXAMPLE1", forged)
	press("U0EXAMPLE1", "C0EXAMPLE1", value) // ok
	press("U0EXAMPLE1", "C0EXAMPLE1", value) // double click

	got := resp.all()
	eph := func(text string) string {
		return `{"replace_original":false,"response_type":"ephemeral","text":"` + text + `"}`
	}
	wantUpdate := `{"blocks":[` +
		`{"text":{"text":"🚨 DiskFull (192.0.2.6)\n\ns","type":"mrkdwn","verbatim":true},"type":"section"},` +
		`{"elements":[{"emoji":true,"text":"✅ @oncall acknowledged DiskFull (192.0.2.6)","type":"plain_text"}],"type":"context"}` +
		`],"replace_original":true,"text":"🚨 DiskFull (192.0.2.6)"}`
	want := []string{
		eph("This button doesn't belong to this service's notification chat."),
		eph("You're not allowed to use these buttons."),
		eph("Invalid button data."),
		wantUpdate,
		eph("This button was already handled."),
	}
	if len(got) != len(want) {
		t.Fatalf("response_url posts = %d:\n%s", len(got), strings.Join(got, "\n"))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("post %d:\n got %s\nwant %s", i, got[i], want[i])
		}
	}
	if len(r.presses) != 1 || r.presses[0] != "ack alert-1 U0EXAMPLE1" {
		t.Errorf("executor saw %v", r.presses)
	}
	wantAudit := []string{
		"slack:U0EXAMPLE1 (oncall)|slack.action_denied|channel=C0OTHER message=1733561234.000100|reason=wrong_channel",
		"slack:U0INTRUDER (oncall)|slack.action_denied|channel=C0EXAMPLE1 message=1733561234.000100|reason=user_not_allowed",
		"slack:U0EXAMPLE1 (oncall)|slack.action_denied|channel=C0EXAMPLE1 message=1733561234.000100|reason=bad_signature",
		"slack:U0EXAMPLE1 (oncall)|slack.ack|channel=C0EXAMPLE1 message=1733561234.000100|result=ok alertname=DiskFull",
		"slack:U0EXAMPLE1 (oncall)|slack.action_denied|channel=C0EXAMPLE1 message=1733561234.000100|reason=already_used",
	}
	if strings.Join(r.audits, "\n") != strings.Join(wantAudit, "\n") {
		t.Errorf("audit:\n%s", strings.Join(r.audits, "\n"))
	}
	if strings.Join(r.counts, ",") != "denied/wrong_channel,denied/user_not_allowed,denied/bad_signature,ack/ok,denied/already_used" {
		t.Errorf("counts = %v", r.counts)
	}
}

func TestProcessor_ReleasedOutcomeKeepsButton(t *testing.T) {
	resp := newFakeResponse(t)
	p, store, r := newProcessor(t, resp, tgactions.Outcome{Result: "rate_limited", Toast: "later", Release: true})
	nonces, _ := store.Issue([]tgactions.Kind{tgactions.KindEscalate}, "alert-1")
	value := p.Signer.Sign(nonces[tgactions.KindEscalate])
	for i := 0; i < 2; i++ {
		pl, _ := ParsePayload(formBody(blockActionsFixture(t, "U0EXAMPLE1", "C0EXAMPLE1", value, nil, resp.srv.URL+"/a")))
		p.Handle(context.Background(), pl)
	}
	got := resp.all()
	want := `{"replace_original":false,"response_type":"ephemeral","text":"later"}`
	if len(got) != 2 || got[0] != want || got[1] != want {
		t.Fatalf("posts = %v", got)
	}
	if len(r.presses) != 2 {
		t.Errorf("a released button should be pressable again: %v", r.presses)
	}
}

func TestProcessor_ExpiredAndNoMessage(t *testing.T) {
	resp := newFakeResponse(t)
	now := time.Now()
	clock := func() time.Time { return now }
	p, _, _ := newProcessor(t, resp, tgactions.Outcome{Result: "ok", Reply: "done"})
	store := tgactions.NewStore(time.Minute, 10, clock)
	p.Store = store
	nonces, _ := store.Issue([]tgactions.Kind{tgactions.KindAck, tgactions.KindSilence}, "x")
	now = now.Add(2 * time.Minute)
	pl, _ := ParsePayload(formBody(blockActionsFixture(t, "U0EXAMPLE1", "C0EXAMPLE1", p.Signer.Sign(nonces[tgactions.KindAck]), nil, resp.srv.URL+"/a")))
	p.Handle(context.Background(), pl)
	// A fresh button on a payload without message blocks: said in channel.
	now = now.Add(-2 * time.Minute)
	pl, _ = ParsePayload(formBody(blockActionsFixture(t, "U0EXAMPLE1", "C0EXAMPLE1", p.Signer.Sign(nonces[tgactions.KindSilence]), nil, resp.srv.URL+"/a")))
	p.Handle(context.Background(), pl)
	got := resp.all()
	if len(got) != 2 ||
		got[0] != `{"replace_original":false,"response_type":"ephemeral","text":"This button has expired (or the service restarted); use the /pending page instead."}` ||
		got[1] != `{"replace_original":false,"response_type":"in_channel","text":"done"}` {
		t.Fatalf("posts = %v", got)
	}
}

func TestResponder_RefusesForeignURLAndRetries(t *testing.T) {
	resp := newFakeResponse(t)
	r := &Responder{sleep: func(time.Duration) {}}
	if err := r.Post(context.Background(), resp.srv.URL+"/x", map[string]any{}); err == nil || len(resp.all()) != 0 {
		t.Fatal("posted to a non-Slack URL without an AllowedPrefix")
	}
	r.AllowedPrefix = resp.srv.URL + "/"
	resp.mu.Lock()
	resp.status = http.StatusInternalServerError
	resp.mu.Unlock()
	if err := r.Post(context.Background(), resp.srv.URL+"/x", map[string]any{"a": 1}); err == nil || len(resp.all()) != 3 {
		t.Fatalf("5xx: err=%v posts=%d, want 3 attempts", err, len(resp.all()))
	}
	resp.mu.Lock()
	resp.status, resp.bodies = http.StatusNotFound, nil
	resp.mu.Unlock()
	if err := r.Post(context.Background(), resp.srv.URL+"/x", map[string]any{"a": 1}); err == nil || len(resp.all()) != 1 {
		t.Fatalf("404 (expired_url) should not be retried: %d posts", len(resp.all()))
	}
}

func TestActorAndDisplay(t *testing.T) {
	if Actor(User{ID: "U1"}) != "slack:U1" || Actor(User{ID: "U1", Name: "n"}) != "slack:U1 (n)" || Actor(User{ID: "U1", Username: "u", Name: "n"}) != "slack:U1 (u)" {
		t.Error("Actor")
	}
	if (User{ID: "U1"}).Display() != "user U1" || (User{ID: "U1", Username: "u"}).Display() != "@u" {
		t.Error("Display")
	}
}
