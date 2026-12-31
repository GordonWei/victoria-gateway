package notify

import (
	"strings"
	"testing"
)

func TestSendErrorsCarryNoURL(t *testing.T) {
	const secret = "SECRET-TOKEN"
	tg := NewTelegramChannel("tg", secret, 1)
	tg.apiBase = "http://127.0.0.1:1"
	_, tgErr := tg.post("x", nil)
	hook := &WebhookChannel{url: "http://127.0.0.1:1/services/" + secret, method: "POST", client: tg.client}
	_, hookErr := hook.post([]byte("{}"))
	hook.url = "http://[::1]:namedport/" + secret
	_, buildErr := hook.post([]byte("{}"))
	for _, err := range []error{tgErr, hookErr, buildErr} {
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("error leaks the URL or is nil: %v", err)
		}
	}
}
