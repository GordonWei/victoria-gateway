package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSlackSecret = "slack-signing-secret-for-tests-0"

func slackChannelCfg() NotifyChannelConfig {
	return NotifyChannelConfig{Name: "slack-ops", Type: "slack", BotToken: "test-bot-token", Channel: "C0EXAMPLE1"}
}

func validSlackActionsConfig() *Config {
	c := ragOnConfig()
	c.Notifications = &NotificationsConfig{
		Channels: []NotifyChannelConfig{slackChannelCfg()},
		Routes:   []NotifyRouteConfig{{Default: true, Channels: []string{"slack-ops"}}},
	}
	c.SlackActions = &SlackActionsConfig{Enabled: true, SigningSecret: testSlackSecret, AllowedUserIDs: []string{"U0EXAMPLE1"}}
	return c
}

func TestSlackChannel_Validate(t *testing.T) {
	c := validConfig()
	c.Notifications = &NotificationsConfig{
		Channels: []NotifyChannelConfig{slackChannelCfg()},
		Routes:   []NotifyRouteConfig{{Default: true, Channels: []string{"slack-ops"}}},
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("slack channel without slack_actions: %v", err)
	}
	for _, tc := range []struct {
		mod  func(*NotifyChannelConfig)
		want string
	}{
		{func(ch *NotifyChannelConfig) { ch.BotToken = "" }, "VICTORIA_GATEWAY_NOTIFY_SLACK_OPS_BOT_TOKEN"},
		{func(ch *NotifyChannelConfig) { ch.Channel = "" }, "requires bot_token"},
		{func(ch *NotifyChannelConfig) { ch.Channel = "#alerts" }, "not a Slack conversation ID"},
		{func(ch *NotifyChannelConfig) { ch.URL = "https://hooks.slack.com/services/REPLACE" }, "takes no url"},
		{func(ch *NotifyChannelConfig) { ch.BodyTemplate = "{}" }, "body_template only applies"},
	} {
		ch := slackChannelCfg()
		tc.mod(&ch)
		c.Notifications.Channels = []NotifyChannelConfig{ch}
		wantErrContaining(t, c.Validate(), tc.want)
	}
	c.Notifications.Channels = []NotifyChannelConfig{{Name: "x", Type: "teams"}}
	wantErrContaining(t, c.Validate(), `"telegram", "webhook" or "slack"`)

	// Two names that map to the same env var.
	a, b := slackChannelCfg(), slackChannelCfg()
	a.Name, b.Name = "slack-ops", "slack_ops"
	c.Notifications.Channels = []NotifyChannelConfig{a, b}
	c.Notifications.Routes = []NotifyRouteConfig{{Default: true, Channels: []string{"slack-ops", "slack_ops"}}}
	wantErrContaining(t, c.Validate(), "both map to VICTORIA_GATEWAY_NOTIFY_SLACK_OPS_BOT_TOKEN")
}

func TestSlackActions_Validate(t *testing.T) {
	if validConfig().SlackActionsEnabled() {
		t.Fatal("enabled with no block")
	}
	c := validConfig()
	c.SlackActions = &SlackActionsConfig{} // present, not enabled: nothing checked
	if err := c.Validate(); err != nil {
		t.Fatalf("disabled block: %v", err)
	}
	if err := validSlackActionsConfig().Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}

	// Incoming webhook only: refused, and the message says why.
	c = validSlackActionsConfig()
	c.Notifications.Channels = []NotifyChannelConfig{{Name: "hook", Type: "webhook", URL: "https://hooks.slack.com/services/REPLACE/REPLACE/REPLACE", BodyTemplate: `{"text": {{json .Text}}}`}}
	c.Notifications.Routes = []NotifyRouteConfig{{Default: true, Channels: []string{"hook"}}}
	err := c.Validate()
	wantErrContaining(t, err, "no channel of type slack")
	wantErrContaining(t, err, `"hook" is a Slack incoming webhook, which can't carry interactive buttons`)
	c.Notifications = nil
	wantErrContaining(t, c.Validate(), "no channel of type slack")

	for _, tc := range []struct {
		mod  func(*Config)
		want string
	}{
		{func(c *Config) { off := false; c.RAG.AuditLog = &off }, "audit log is off"},
		{func(c *Config) { c.SlackActions.AllowedUserIDs = nil }, "allowed_user_ids is empty"},
		{func(c *Config) { c.SlackActions.AllowedUserIDs = []string{"@alice"} }, `contains "@alice"`},
		{func(c *Config) { c.SlackActions.AllowedUserIDs = []string{"C0EXAMPLE1"} }, "member IDs"},
		{func(c *Config) { c.SlackActions.SigningSecret = "" }, "signing_secret must be set"},
		{func(c *Config) { c.SlackActions.SigningSecret = "short" }, "signing_secret must be set"},
		{func(c *Config) { c.SlackActions.ButtonTTLSec = 30 }, "button_ttl_sec"},
		{func(c *Config) { c.SlackActions.SilenceDurationSec = 7201 }, "silence_duration_sec"},
	} {
		c := validSlackActionsConfig()
		tc.mod(c)
		wantErrContaining(t, c.Validate(), tc.want)
	}
	c = validSlackActionsConfig()
	c.SlackActions.AllowedUserIDs = []string{"U0EXAMPLE1", "W0EXAMPLE2"}
	c.SlackActions.SilenceDurationSec = 7200
	if err := c.Validate(); err != nil {
		t.Fatalf("Enterprise Grid W id and a two-hour silence: %v", err)
	}
	if c.SlackActions.EffectiveButtonTTLSec() != 3600 || c.SlackActions.EffectiveSilenceDurationSec() != 7200 {
		t.Fatal("effective values")
	}
}

func TestIsSlackIncomingWebhook(t *testing.T) {
	for _, tc := range []struct {
		ch   NotifyChannelConfig
		want bool
	}{
		{NotifyChannelConfig{Type: "webhook", URL: "https://hooks.slack.com/services/REPLACE"}, true},
		{NotifyChannelConfig{Type: "webhook", URL: "https://HOOKS.SLACK.COM/services/REPLACE"}, true},
		{NotifyChannelConfig{Type: "webhook", URL: "https://example.com/hooks.slack.com"}, false},
		{NotifyChannelConfig{Type: "slack", URL: "https://hooks.slack.com/services/REPLACE"}, false},
	} {
		if got := IsSlackIncomingWebhook(tc.ch); got != tc.want {
			t.Errorf("%+v: %v", tc.ch, got)
		}
	}
}

func TestSlackEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	yaml := strings.Join([]string{
		"notifications:",
		"  channels:",
		"    - name: slack-ops", "      type: slack", "      channel: C0EXAMPLE1",
		"    - name: tg", "      type: telegram", "      chat_id: 1",
		"  routes:", "    - default: true", "      channels: [slack-ops]",
		"slack_actions:", "  enabled: false",
	}, "\n")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET", "secret-from-env")
	t.Setenv("VICTORIA_GATEWAY_NOTIFY_SLACK_OPS_BOT_TOKEN", "token-from-env")
	t.Setenv("VICTORIA_GATEWAY_NOTIFY_TG_BOT_TOKEN", "must-not-apply-to-telegram")
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.SlackActions.SigningSecret != "secret-from-env" || c.Notifications.Channels[0].BotToken != "token-from-env" {
		t.Fatalf("env not applied: %+v %+v", c.SlackActions, c.Notifications.Channels[0])
	}
	if c.Notifications.Channels[1].BotToken != "" {
		t.Fatal("slack env var applied to a telegram channel")
	}

	p2 := filepath.Join(dir, "c2.yaml")
	if err := os.WriteFile(p2, []byte("listen_addr: \":8090\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(p2)
	if err != nil {
		t.Fatal(err)
	}
	if c2.SlackActions != nil || c2.Notifications != nil {
		t.Fatal("env var created a config block")
	}
}
