package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// A fake Slack Web API for doctor: answers auth.test and records every
// method called, so a test can assert nothing was posted.
func fakeSlackForDoctor(t *testing.T) (*httptest.Server, func() []string) {
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/auth.test" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+slackTestToken {
			_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"url":"https://example.slack.com/","team":"Example","user":"victoria-gateway","team_id":"T0EXAMPLE","user_id":"U0BOTUSER","bot_id":"B0EXAMPLE"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

func TestDoctor_SlackChannelAndActions(t *testing.T) {
	r := newDoctorRig(t)
	srv, methods := fakeSlackForDoctor(t)
	r.env.slackAPI = srv.URL
	r.cfg.RAG.PublicBaseURL = "https://vg.example.com/"
	r.cfg.Notifications = &config.NotificationsConfig{
		Channels: []config.NotifyChannelConfig{
			{Name: "slack-ops", Type: "slack", BotToken: slackTestToken, Channel: slackTestChannel},
			{Name: "slack-hook", Type: "webhook", URL: "https://hooks.slack.com/services/REPLACE/REPLACE/REPLACE", BodyTemplate: `{"text": {{json .Text}}}`},
		},
		Routes: []config.NotifyRouteConfig{{Default: true, Channels: []string{"slack-ops", "slack-hook"}}},
	}
	r.cfg.SlackActions = &config.SlackActionsConfig{Enabled: true, SigningSecret: slackTestSecret, AllowedUserIDs: []string{slackTestUser}}
	results := runDoctorChecks(r.cfg, quick, r.env)
	var slackCh, actions, hookWarn *checkResult
	for i := range results {
		switch results[i].Name {
		case "slack-ops (slack)":
			slackCh = &results[i]
		case "slack_actions":
			actions = &results[i]
		case "slack_actions slack-hook":
			hookWarn = &results[i]
		}
	}
	if slackCh == nil || slackCh.Status != statusOK || !strings.Contains(slackCh.Detail, `bot "victoria-gateway" in workspace "Example"`) {
		t.Fatalf("slack channel check = %+v", slackCh)
	}
	if actions == nil || actions.Status != statusOK ||
		!strings.Contains(actions.Detail, "https://vg.example.com/slack/interactions") ||
		!strings.Contains(actions.Detail, "slack-ops → C0EXAMPLE1") || !strings.Contains(actions.Detail, "1 allowed user") {
		t.Fatalf("slack_actions check = %+v", actions)
	}
	if hookWarn == nil || hookWarn.Status != statusWarn || !strings.Contains(hookWarn.Detail, "incoming webhook: its messages get no buttons") {
		t.Fatalf("incoming webhook warning = %+v", hookWarn)
	}
	if got := strings.Join(methods(), ","); got != "/auth.test" {
		t.Fatalf("doctor called Slack methods %s, want only auth.test", got)
	}
	if r.chanN.Load() != 0 {
		t.Fatal("doctor built a channel to send with, without --send-test")
	}

	// A bad token fails, and neither token nor signing secret is printed.
	r.cfg.Notifications.Channels[0].BotToken = "another-bot-token-not-real"
	results = runDoctorChecks(r.cfg, quick, r.env)
	for _, c := range results {
		if c.Name == "slack-ops (slack)" && (c.Status != statusFail || !strings.Contains(c.Detail, "invalid_auth")) {
			t.Fatalf("bad token = %+v", c)
		}
	}
	var out strings.Builder
	printResults(&out, results, newRedactor(r.cfg))
	if strings.Contains(out.String(), slackTestSecret) || strings.Contains(out.String(), "another-bot-token-not-real") {
		t.Fatal("secret in doctor output")
	}
	if red := newRedactor(r.cfg).redact("x " + slackTestSecret + " y"); strings.Contains(red, slackTestSecret) {
		t.Fatalf("signing secret not redacted: %s", red)
	}

	// Without public_base_url the path alone is shown.
	r.cfg.RAG.PublicBaseURL = ""
	for _, c := range slackActionsChecks(r.cfg) {
		if c.Name == "slack_actions" && !strings.Contains(c.Detail, "Interactivity Request URL path /slack/interactions") {
			t.Fatalf("slack_actions without base URL = %+v", c)
		}
	}
	// Off: no slack_actions lines at all, so other reports are unchanged.
	r.cfg.SlackActions = nil
	if got := slackActionsChecks(r.cfg); got != nil {
		t.Fatalf("slack_actions lines with the block absent: %+v", got)
	}
}
