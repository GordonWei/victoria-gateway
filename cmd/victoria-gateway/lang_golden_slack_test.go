package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/i18n"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/slackactions"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// The Slack counterpart of TestLanguageGolden, kept in its own files
// (testdata/slack_<lang>.golden) so the existing goldens stay byte for
// byte what they were: every fixed string a Slack user sees — the posted
// message with its buttons, the outcome lines, the refusals — rendered
// in each language. Regenerate with -update-lang-golden.

func renderSlackSurfaces(t *testing.T, lang string) string {
	t.Helper()
	var b strings.Builder
	section := func(name, body string) {
		fmt.Fprintf(&b, "===== %s =====\n%s\n", name, body)
	}
	jsonOf := func(v any) string {
		out, err := notify.MarshalSlackJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	h := langHandler(lang)
	h.slackActions = &slackActions{
		store:      tgactions.NewStore(time.Hour, 10, nil),
		signer:     tgactions.NewSigner("golden"),
		silencer:   &fakeSilencer{},
		silenceFor: time.Hour,
	}
	res := alertResult{AlertName: "DiskFull", Host: "192.0.2.6", AnalyzedBy: "local", Summary: "磁碟 <90%> & 成長中"}
	res.escInput = &escalationInput{}
	buttons := h.slackButtons(res, map[string]string{"alertname": "DiskFull"})
	for i := range buttons {
		buttons[i].Data = fmt.Sprintf("value-%d", i) // nonces are random
	}
	msg := notify.Message{AlertName: res.AlertName, Host: res.Host, Summary: res.Summary, AnalyzedBy: "local", PendingURL: "https://vg.example.com/pending/7", Lang: lang}
	text, blocks := notify.SlackMessage(msg, buttons)
	section("slack/post-text", text)
	section("slack/post-blocks", jsonOf(blocks))

	user := slackactions.User{ID: "U0EXAMPLE1", Username: "oncall"}
	p := &actionPayload{alertName: "DiskFull", host: "192.0.2.6", labels: map[string]string{}}
	pl := &actionPayload{alertName: "DiskFull", host: "192.0.2.6", labels: map[string]string{"alertname": "DiskFull"}}
	outcome := func(o tgactions.Outcome) string { return "toast=" + o.Toast + "\nreply=" + o.Reply }
	ctx := context.Background()
	section("slack/ack", outcome(h.execSlackAction(ctx, tgactions.KindAck, p, user)))
	section("slack/escalate-no-target", outcome(h.execSlackAction(ctx, tgactions.KindEscalate, p, user)))
	section("slack/silence-no-alertname", outcome(h.execSlackAction(ctx, tgactions.KindSilence, p, user)))
	section("slack/silence", outcome(h.execSlackAction(ctx, tgactions.KindSilence, pl, user)))
	ack := h.execSlackAction(ctx, tgactions.KindAck, p, user)
	raw := make([]json.RawMessage, len(blocks))
	for i, bl := range blocks {
		raw[i] = json.RawMessage(jsonOf(bl))
	}
	section("slack/ack-update", jsonOf(slackactions.RewriteBlocks(raw, "value-0", ack.Reply)))

	// Refusals, as posted to the response_url.
	var mu sync.Mutex
	var posted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		posted = append(posted, string(body))
		mu.Unlock()
	}))
	defer srv.Close()
	store := tgactions.NewStore(time.Hour, 10, nil)
	proc := &slackactions.Processor{
		Signer: tgactions.NewSigner("golden"), Store: store,
		Responder: &slackactions.Responder{AllowedPrefix: srv.URL},
		Channels:  map[string]bool{"C0EXAMPLE1": true}, Allowed: map[string]bool{"U0EXAMPLE1": true},
		Exec: h.execSlackAction, Lang: lang,
	}
	nonces, _ := store.Issue([]tgactions.Kind{tgactions.KindAck}, p)
	good := proc.Signer.Sign(nonces[tgactions.KindAck])
	press := func(userID, channel, value string) {
		var pay slackactions.Payload
		pay.Type, pay.User, pay.ResponseURL = "block_actions", slackactions.User{ID: userID}, srv.URL+"/r"
		pay.Channel.ID = channel
		pay.Actions = []slackactions.Action{{Value: value}}
		proc.Handle(ctx, &pay)
	}
	press("U0EXAMPLE1", "C0OTHER", good)
	press("U0OTHER", "C0EXAMPLE1", good)
	press("U0EXAMPLE1", "C0EXAMPLE1", "v1:bad")
	press("U0EXAMPLE1", "C0EXAMPLE1", good)
	press("U0EXAMPLE1", "C0EXAMPLE1", good)
	press("U0EXAMPLE1", "C0EXAMPLE1", proc.Signer.Sign("AAAAAAAAAAAA"))
	mu.Lock()
	section("slack/responses", strings.Join(posted, "\n"))
	mu.Unlock()
	return b.String()
}

func TestSlackLanguageGolden(t *testing.T) {
	for _, lang := range i18n.Supported {
		t.Run(lang, func(t *testing.T) {
			got := renderSlackSurfaces(t, lang)
			path := filepath.Join("testdata", "slack_"+lang+".golden")
			if *updateLangGolden {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("%s output differs from %s (rerun with -update-lang-golden only if the change is intended)", lang, path)
			}
		})
	}
}

// Same check as TestLanguageOutputsAreInTheirLanguage, for Slack.
func TestSlackOutputsAreInTheirLanguage(t *testing.T) {
	strip := func(s string) string {
		for _, d := range []string{"磁碟 &lt;90%&gt; &amp; 成長中", "磁碟 <90%> & 成長中"} {
			s = strings.ReplaceAll(s, d, "")
		}
		return s
	}
	for i, line := range strings.Split(strip(renderSlackSurfaces(t, i18n.EN)), "\n") {
		if i18n.HasHan(line) {
			t.Errorf("en Slack output line %d still has Chinese: %q", i+1, line)
		}
	}
	const traditionalOnly = "這個確認處筆紀錄過時間對動內檢視議發歷訊斷產無據觸並應條結論資庫點擊頁單選輸錯誤權設靜狀態網誰後還與關閉將會為來於經驗證詳細數線"
	for i, line := range strings.Split(strip(renderSlackSurfaces(t, i18n.ZhCN)), "\n") {
		if strings.ContainsAny(line, traditionalOnly) {
			t.Errorf("zh-CN Slack output line %d still has Traditional characters: %q", i+1, line)
		}
	}
}
