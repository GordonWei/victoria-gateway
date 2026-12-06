package notify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/i18n"
)

func TestFormat_Languages(t *testing.T) {
	msg := Message{AlertName: "DiskFull", Host: "h1", Summary: "s", AnalyzedBy: "cloud", EscalatedTo: "bedrock",
		PendingURL: "http://gw/pending/1", Similar: []SimilarIncident{{Ref: "#1 x", Date: "2026-12-01"}}}
	cases := map[string][]string{
		"":        {"已升級至 cloud model（bedrock）深度分析", "✅ 確認這筆：", "📎 相似歷史事件："},
		i18n.ZhTW: {"已升級至 cloud model（bedrock）深度分析", "✅ 確認這筆：", "📎 相似歷史事件："},
		i18n.ZhCN: {"已升级至 cloud model（bedrock）深度分析", "✅ 确认这条：", "📎 相似历史事件："},
		i18n.EN:   {"Escalated to a cloud model (bedrock) for deeper analysis", "✅ Confirm this one:", "📎 Similar past incidents:"},
	}
	for lang, wants := range cases {
		m := msg
		m.Lang = lang
		for name, text := range map[string]string{"telegram": FormatTelegramText(m), "plain": FormatPlainText(m)} {
			for _, w := range wants {
				if !strings.Contains(text, w) {
					t.Errorf("%s %q: missing %q in\n%s", name, lang, w, text)
				}
			}
		}
	}
	// zh-TW and "" are the same message.
	zh := msg
	zh.Lang = i18n.ZhTW
	if FormatTelegramText(msg) != FormatTelegramText(zh) || FormatPlainText(msg) != FormatPlainText(zh) {
		t.Error(`"" and zh-TW render differently`)
	}
}

func TestFormatTelegramText_TruncationMarkerFollowsLanguage(t *testing.T) {
	long := strings.Repeat("a", 5000)
	for lang, marker := range map[string]string{
		"":        truncationMarker,
		i18n.ZhCN: "\n…（消息过长，已截断；完整内容见日志／issue）",
		i18n.EN:   "\n…(message too long, truncated; see the log / issue for the full text)",
	} {
		text := FormatTelegramText(Message{AlertName: "a", Host: "h", Summary: long, Lang: lang})
		if !strings.HasSuffix(text, marker) {
			t.Errorf("%q: does not end with its marker: ...%q", lang, text[len(text)-80:])
		}
		if n := len([]rune(text)); n > telegramMaxLen {
			t.Errorf("%q: %d runes, over the %d limit", lang, n, telegramMaxLen)
		}
	}
}

// A body_template's truncate ends in the message's language, and the
// channel's own template is left as parsed (zh-TW) for the next message.
func TestWebhookChannel_BodyTemplate_TruncateFollowsLanguage(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	ch := newTemplateChannel(t, srv.URL, `{"text": {{json (truncate 200 .Text)}}}`)
	long := strings.Repeat("x", 500)
	for _, lang := range []string{i18n.EN, "", i18n.ZhCN} {
		if err := ch.Send(Message{AlertName: "a", Host: "h", Summary: long, Lang: lang}); err != nil {
			t.Fatal(err)
		}
	}
	wants := []string{
		"\n…(message too long, truncated; see the log / issue for the full text)",
		truncationMarker,
		"\n…（消息过长，已截断；完整内容见日志／issue）",
	}
	for i, raw := range bodies {
		var got struct{ Text string }
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(got.Text, wants[i]) || len(got.Text) > 200 {
			t.Errorf("message %d: %q (len %d)", i, got.Text, len(got.Text))
		}
	}
}
