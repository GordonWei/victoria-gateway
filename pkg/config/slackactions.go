package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Slack action limits. Button lifetime and silence length share the
// Telegram buttons' bounds: the same actions, the same caps.
const (
	// SlackActionsMinSecretLen is the shortest signing_secret accepted.
	// Slack's signing secrets are 32 hex characters; anything much
	// shorter is a paste mistake (often the verification token or the
	// app ID).
	SlackActionsMinSecretLen = 16
	// SlackInteractionsPath is the Interactivity Request URL path the
	// gateway serves when slack_actions is on.
	SlackInteractionsPath = "/slack/interactions"
)

// slackChannelID matches a Slack conversation ID: public (C), private or
// multi-person (G), or direct message (D).
var slackChannelID = regexp.MustCompile(`^[CGD][A-Z0-9]{2,}$`)

// slackUserID matches a Slack user ID: U, or W for Enterprise Grid.
var slackUserID = regexp.MustCompile(`^[UW][A-Z0-9]{2,}$`)

// SlackActionsConfig adds the Telegram buttons' actions (acknowledge,
// escalate now, silence) to every type slack notification channel, and
// serves SlackInteractionsPath for Slack to POST presses to. Nil or
// Enabled false: slack channels post plain messages and no endpoint is
// registered. See cmd/victoria-gateway/slackactions.go and
// pkg/slackactions.
type SlackActionsConfig struct {
	Enabled bool `yaml:"enabled"`
	// SigningSecret is the Slack app's signing secret (Basic Information
	// → App Credentials). Every request to the Request URL must carry a
	// valid signature made with it. Can come from
	// VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET.
	SigningSecret string `yaml:"signing_secret"`
	// AllowedUserIDs lists the Slack user IDs (U0123ABCD, not display
	// names) whose presses are acted on. Required and non-empty: being in
	// the channel is not enough.
	AllowedUserIDs []string `yaml:"allowed_user_ids"`
	// ButtonTTLSec is how long a notification's buttons stay usable. 0
	// means 3600; at most 86400.
	ButtonTTLSec int `yaml:"button_ttl_sec"`
	// SilenceDurationSec is how long the silence button silences the
	// alert in Alertmanager. 0 means 3600; at most 7200.
	SilenceDurationSec int `yaml:"silence_duration_sec"`
}

// SlackActionsEnabled reports whether the slack_actions block is present
// and switched on.
func (c *Config) SlackActionsEnabled() bool {
	return c.SlackActions != nil && c.SlackActions.Enabled
}

// EffectiveButtonTTLSec returns ButtonTTLSec with its default applied.
func (s *SlackActionsConfig) EffectiveButtonTTLSec() int {
	if s.ButtonTTLSec == 0 {
		return TelegramActionsDefaultButtonTTLSec
	}
	return s.ButtonTTLSec
}

// EffectiveSilenceDurationSec returns SilenceDurationSec with its default applied.
func (s *SlackActionsConfig) EffectiveSilenceDurationSec() int {
	if s.SilenceDurationSec == 0 {
		return TelegramActionsDefaultSilenceSec
	}
	return s.SilenceDurationSec
}

// SlackChannels returns the notifications channels of type slack: the
// ones buttons go on, and the only conversations presses are accepted
// from.
func (c *Config) SlackChannels() []NotifyChannelConfig {
	if c.Notifications == nil {
		return nil
	}
	var out []NotifyChannelConfig
	for _, ch := range c.Notifications.Channels {
		if ch.Type == "slack" {
			out = append(out, ch)
		}
	}
	return out
}

// IsSlackIncomingWebhook reports whether ch is a type webhook channel
// pointed at a Slack incoming webhook (hooks.slack.com/services/...),
// which can post but never carry working buttons.
func IsSlackIncomingWebhook(ch NotifyChannelConfig) bool {
	if ch.Type != "webhook" {
		return false
	}
	u, err := url.Parse(ch.URL)
	return err == nil && strings.EqualFold(u.Hostname(), "hooks.slack.com")
}

func validateSlackChannel(label string, ch NotifyChannelConfig) error {
	if ch.URL != "" {
		return fmt.Errorf("%s: type slack posts with a bot token (chat.postMessage) and takes no url — for a Slack incoming webhook use type webhook with a body_template", label)
	}
	if ch.BotToken == "" || ch.Channel == "" {
		return fmt.Errorf("%s: type slack requires bot_token (or VICTORIA_GATEWAY_NOTIFY_%s_BOT_TOKEN) and channel", label, EnvName(ch.Name))
	}
	if !slackChannelID.MatchString(ch.Channel) {
		return fmt.Errorf("%s: channel %q is not a Slack conversation ID — use the ID (C0123456789, shown under the channel's details), not its name", label, ch.Channel)
	}
	if ch.BodyTemplate != "" {
		return fmt.Errorf("%s: body_template only applies to type webhook", label)
	}
	return nil
}

func (c *Config) validateSlackActions() error {
	if err := c.validateSlackEnvNames(); err != nil {
		return err
	}
	s := c.SlackActions
	if s == nil || !s.Enabled {
		return nil
	}
	if len(c.SlackChannels()) == 0 {
		msg := "slack_actions.enabled is true but notifications.channels has no channel of type slack — buttons need a Slack app posting with a bot token (type: slack, bot_token, channel)"
		if c.Notifications != nil {
			for _, ch := range c.Notifications.Channels {
				if IsSlackIncomingWebhook(ch) {
					msg += fmt.Sprintf("; channel %q is a Slack incoming webhook, which can't carry interactive buttons (Slack only sends presses for messages an app posted)", ch.Name)
					break
				}
			}
		}
		return fmt.Errorf("%s", msg)
	}
	if !c.RAG.AuditEnabled() {
		return fmt.Errorf("slack_actions.enabled is true but the audit log is off — every button press is audited, so it needs rag.enabled with rag.audit_log on (its default)")
	}
	if len(s.AllowedUserIDs) == 0 {
		return fmt.Errorf("slack_actions.allowed_user_ids is empty — list the Slack user IDs (U0123ABCD) allowed to press the buttons")
	}
	for _, id := range s.AllowedUserIDs {
		if !slackUserID.MatchString(id) {
			return fmt.Errorf("slack_actions.allowed_user_ids contains %q — use Slack member IDs (U0123ABCD, from a profile's ⋮ → Copy member ID), not names", id)
		}
	}
	if len(s.SigningSecret) < SlackActionsMinSecretLen {
		return fmt.Errorf("slack_actions.signing_secret must be set (at least %d characters; or VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET) — it is the app's Signing Secret, not its verification token", SlackActionsMinSecretLen)
	}
	if s.ButtonTTLSec != 0 && (s.ButtonTTLSec < 60 || s.ButtonTTLSec > TelegramActionsMaxButtonTTLSec) {
		return fmt.Errorf("slack_actions.button_ttl_sec must be 0 (%d) or between 60 and %d", TelegramActionsDefaultButtonTTLSec, TelegramActionsMaxButtonTTLSec)
	}
	if s.SilenceDurationSec != 0 && (s.SilenceDurationSec < 60 || s.SilenceDurationSec > TelegramActionsMaxSilenceSec) {
		return fmt.Errorf("slack_actions.silence_duration_sec must be 0 (%d) or between 60 and %d (two hours)", TelegramActionsDefaultSilenceSec, TelegramActionsMaxSilenceSec)
	}
	return nil
}

// validateSlackEnvNames refuses two slack channels whose names map to the
// same VICTORIA_GATEWAY_NOTIFY_<NAME>_BOT_TOKEN.
func (c *Config) validateSlackEnvNames() error {
	seen := map[string]string{}
	for _, ch := range c.SlackChannels() {
		env := EnvName(ch.Name)
		if other, dup := seen[env]; dup {
			return fmt.Errorf("notifications channels %q and %q both map to VICTORIA_GATEWAY_NOTIFY_%s_BOT_TOKEN — rename one", other, ch.Name, env)
		}
		seen[env] = ch.Name
	}
	return nil
}

// applySlackEnvOverrides fills in Slack credentials from the environment:
// the signing secret, and each type slack channel's bot token. Like the
// other overrides, a variable only fills in a block config.yaml already
// has.
func applySlackEnvOverrides(cfg *Config) {
	if cfg.SlackActions != nil {
		if v := os.Getenv("VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET"); v != "" {
			cfg.SlackActions.SigningSecret = v
		}
	}
	if cfg.Notifications == nil {
		return
	}
	for i := range cfg.Notifications.Channels {
		ch := &cfg.Notifications.Channels[i]
		if ch.Type != "slack" {
			continue
		}
		if v := os.Getenv("VICTORIA_GATEWAY_NOTIFY_" + EnvName(ch.Name) + "_BOT_TOKEN"); v != "" {
			ch.BotToken = v
		}
	}
}
