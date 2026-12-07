package notify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// A fake Slack Web API: records chat.postMessage requests and answers
// with the queued responses (ok by default).
type fakeSlackAPI struct {
	mu       sync.Mutex
	bodies   []string
	auth     []string
	statuses []int
	answers  []string
	srv      *httptest.Server
}

const slackTestToken = "test-slack-bot-token-not-real"

func newFakeSlackAPI(t *testing.T) *fakeSlackAPI {
	f := &fakeSlackAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat.postMessage" {
			t.Errorf("unexpected Slack method %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.bodies = append(f.bodies, string(b))
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		status, answer := http.StatusOK, `{"ok":true,"channel":"C0EXAMPLE1","ts":"1733561234.000100"}`
		if len(f.statuses) > 0 {
			status, answer = f.statuses[0], f.answers[0]
			f.statuses, f.answers = f.statuses[1:], f.answers[1:]
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlackAPI) channel(actions bool) *SlackChannel {
	c := NewSlackChannel("slack-ops", slackTestToken, "C0EXAMPLE1")
	c.SetAPIBase(f.srv.URL)
	c.sleep = func(time.Duration) {}
	if actions {
		c.EnableActions()
	}
	return c
}

var slackTestMsg = Message{
	AlertName: "DiskFull", Host: "192.0.2.6", Summary: "disk <90%> & growing", AnalyzedBy: "local",
	PendingURL:   "https://vg.example.com/pending/7",
	Actions:      []Action{{Label: "tg", Data: "tg-data"}},
	SlackActions: []Action{{Label: "✅ Ack", Data: "v1:nonce:mac"}, {Label: "🔕 Silence 1h", Data: "v1:nonce2:mac2"}},
}

func TestSlackChannel_SendExactPayload(t *testing.T) {
	f := newFakeSlackAPI(t)
	if err := f.channel(false).Send(slackTestMsg); err != nil {
		t.Fatal(err)
	}
	if err := f.channel(true).Send(slackTestMsg); err != nil {
		t.Fatal(err)
	}
	text := `🚨 DiskFull (192.0.2.6)\n\ndisk &lt;90%&gt; &amp; growing\n\n✅ 確認這筆：\nhttps://vg.example.com/pending/7`
	section := `{"text":{"text":"` + text + `","type":"mrkdwn","verbatim":true},"type":"section"}`
	wantPlain := `{"blocks":[` + section + `],"channel":"C0EXAMPLE1","text":"` + text + `","unfurl_links":false,"unfurl_media":false}`
	wantButtons := `{"blocks":[` + section + `,{"block_id":"vg_actions","elements":[` +
		`{"action_id":"vg_action_0","text":{"emoji":true,"text":"✅ Ack","type":"plain_text"},"type":"button","value":"v1:nonce:mac"},` +
		`{"action_id":"vg_action_1","text":{"emoji":true,"text":"🔕 Silence 1h","type":"plain_text"},"type":"button","value":"v1:nonce2:mac2"}` +
		`],"type":"actions"}],"channel":"C0EXAMPLE1","text":"` + text + `","unfurl_links":false,"unfurl_media":false}`
	if len(f.bodies) != 2 {
		t.Fatalf("requests = %d", len(f.bodies))
	}
	if f.bodies[0] != wantPlain {
		t.Errorf("without actions:\n got %s\nwant %s", f.bodies[0], wantPlain)
	}
	if f.bodies[1] != wantButtons {
		t.Errorf("with actions:\n got %s\nwant %s", f.bodies[1], wantButtons)
	}
	for _, a := range f.auth {
		if a != "Bearer "+slackTestToken {
			t.Errorf("Authorization = %q", a)
		}
	}
}

func TestSlackChannel_Errors(t *testing.T) {
	f := newFakeSlackAPI(t)
	// ok:false is a permanent error (bad channel, missing scope): one try.
	f.statuses, f.answers = []int{200}, []string{`{"ok":false,"error":"not_in_channel"}`}
	err := f.channel(false).Send(slackTestMsg)
	if err == nil || !strings.Contains(err.Error(), "not_in_channel") || len(f.bodies) != 1 {
		t.Fatalf("err=%v requests=%d", err, len(f.bodies))
	}
	if strings.Contains(err.Error(), slackTestToken) {
		t.Fatal("token in error")
	}
	// 429 and 5xx are retried.
	f.bodies = nil
	f.statuses, f.answers = []int{429, 503}, []string{`{"ok":false,"error":"ratelimited"}`, `oops`}
	if err := f.channel(false).Send(slackTestMsg); err != nil || len(f.bodies) != 3 {
		t.Fatalf("err=%v requests=%d, want success on the third", err, len(f.bodies))
	}
}

func TestSlackMessage_LongAndEscapedText(t *testing.T) {
	msg := Message{AlertName: "A", Host: "h", Summary: strings.Repeat("&", 3000) + strings.Repeat("長", 20000), AnalyzedBy: "local", Lang: "en"}
	text, blocks := SlackMessage(msg, nil)
	if n := utf8.RuneCountInString(text); n > slackFallbackMax {
		t.Errorf("fallback text %d runes", n)
	}
	total := 0
	for _, b := range blocks {
		s := b["text"].(map[string]any)["text"].(string)
		n := utf8.RuneCountInString(s)
		if n > slackSectionMax || n == 0 {
			t.Errorf("section of %d runes", n)
		}
		total += n
		// No section starts or ends inside an entity.
		if i := strings.LastIndex(s, "&"); i >= 0 && !strings.HasPrefix(s[i:], "&amp;") {
			t.Errorf("section ends mid-entity: %q", s[i:])
		}
		if strings.HasPrefix(s, "amp;") {
			t.Error("section starts mid-entity")
		}
	}
	if total > slackBodyMax || !strings.HasSuffix(blocks[len(blocks)-1]["text"].(map[string]any)["text"].(string), "see the log / issue for the full text)") {
		t.Errorf("total %d runes, last block %v", total, blocks[len(blocks)-1])
	}
	if _, err := json.Marshal(blocks); err != nil {
		t.Fatal(err)
	}
	// Short text: one section, no marker.
	if _, b := SlackMessage(Message{AlertName: "A", Host: "h", Summary: "s"}, nil); len(b) != 1 {
		t.Errorf("short message in %d sections", len(b))
	}
}
