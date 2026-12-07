package metrics

import (
	"strings"
	"testing"
)

func TestCounters_SlackActionsTotal(t *testing.T) {
	if body := scrapeBody(nil); !strings.Contains(body, "# TYPE victoria_gateway_slack_actions_total counter\nvictoria_gateway_slack_actions_total 0\n") {
		t.Errorf("nil counters should expose an unlabeled 0; got:\n%s", body)
	}
	c := &Counters{}
	c.IncSlackActionsTotal("silence", "ok")
	c.IncSlackActionsTotal("denied", "request_signature")
	c.IncSlackActionsTotal("denied", "request_signature")
	body := scrapeBody(c)
	for _, want := range []string{
		`victoria_gateway_slack_actions_total{action="silence",result="ok"} 1`,
		`victoria_gateway_slack_actions_total{action="denied",result="request_signature"} 2`,
		"victoria_gateway_telegram_actions_total 0\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("exposition missing %q; got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "victoria_gateway_slack_actions_total 0") {
		t.Error("unlabeled 0 sample kept alongside labeled ones")
	}
}
