package notify

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNote_RenderedInTelegramPlainAndWebhook(t *testing.T) {
	m := Message{AlertName: "A", Host: "h", Summary: "s", AnalyzedBy: "local", Note: "kept <local>", MitigationNote: "plan", PendingURL: "https://vg.example/pending/1"}
	tg := FormatTelegramText(m)
	if !strings.Contains(tg, "\n\nℹ️ kept &lt;local&gt;") {
		t.Errorf("telegram text missing the escaped note:\n%s", tg)
	}
	if strings.Index(tg, "ℹ️") > strings.Index(tg, "🛠") {
		t.Errorf("note should come right after the summary:\n%s", tg)
	}
	if !strings.Contains(FormatPlainText(m), "\n\nℹ️ kept <local>") {
		t.Errorf("plain text missing the note:\n%s", FormatPlainText(m))
	}
	for _, out := range []string{FormatTelegramText(Message{AlertName: "a", Summary: "s"}), FormatPlainText(Message{AlertName: "a", Summary: "s"})} {
		if strings.Contains(out, "ℹ️") {
			t.Errorf("note line rendered without a Note: %s", out)
		}
	}

	var raw map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&raw)
	}))
	defer srv.Close()
	ch := NewWebhookChannel("itsm", srv.URL, "", nil)
	if err := ch.Send(m); err != nil {
		t.Fatal(err)
	}
	if raw["note"] != "kept <local>" {
		t.Errorf("webhook body = %v", raw)
	}
	raw = nil
	if err := ch.Send(Message{AlertName: "A"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["note"]; ok {
		t.Errorf("note present without one: %v", raw)
	}

	tch := newTemplateChannel(t, srv.URL, `{"n": {{json .Note}}}`)
	raw = nil
	if err := tch.Send(m); err != nil {
		t.Fatal(err)
	}
	if raw["n"] != "kept <local>" {
		t.Errorf("template body = %v", raw)
	}
}
