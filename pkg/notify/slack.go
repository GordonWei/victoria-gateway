package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gordonwei/victoria-gateway/pkg/i18n"
)

// DefaultSlackAPIBase is the Slack Web API root. Tests point a
// SlackChannel at a fake.
const DefaultSlackAPIBase = "https://slack.com/api"

// SlackActionsBlockID is the block_id of the actions block that carries
// the buttons. pkg/slackactions looks for it when it rewrites a message
// after a press.
const SlackActionsBlockID = "vg_actions"

// Slack Block Kit limits this channel stays under: a section's text is at
// most 3000 characters, and a message's top-level text is truncated by
// Slack past 40000 (we keep the notification fallback far shorter).
const (
	slackSectionMax  = 3000
	slackBodyMax     = 12000 // total escaped text spread over sections
	slackFallbackMax = 3000  // top-level "text": the notification preview
)

// SlackChannel posts messages with a Slack app's bot token
// (chat.postMessage) to one conversation. Unlike an incoming webhook
// (type webhook + body_template), a bot message can carry interactive
// buttons, because presses go to the app's Interactivity Request URL —
// see pkg/slackactions.
type SlackChannel struct {
	name    string
	token   string
	channel string
	apiBase string
	client  *http.Client
	sleep   func(time.Duration)

	// withActions makes Send render Message.SlackActions as buttons. Off
	// unless EnableActions is called (slack_actions.enabled), so no dead
	// buttons are posted when nothing is listening for presses.
	withActions bool
}

// NewSlackChannel builds a bot-token Slack channel posting to channel (a
// conversation ID such as C0123456789).
func NewSlackChannel(name, botToken, channel string) *SlackChannel {
	return &SlackChannel{
		name:    name,
		token:   botToken,
		channel: channel,
		apiBase: DefaultSlackAPIBase,
		client:  &http.Client{Timeout: 15 * time.Second},
	}
}

// SetAPIBase points the channel at another Web API root (tests).
func (s *SlackChannel) SetAPIBase(base string) { s.apiBase = strings.TrimRight(base, "/") }

// EnableActions makes Send attach Message.SlackActions as buttons.
func (s *SlackChannel) EnableActions() { s.withActions = true }

// ActionsEnabled reports whether EnableActions was called.
func (s *SlackChannel) ActionsEnabled() bool { return s.withActions }

// Name implements Channel.
func (s *SlackChannel) Name() string { return s.name }

// Send posts msg with chat.postMessage, retrying transient failures like
// the other channels do.
func (s *SlackChannel) Send(msg Message) error {
	var actions []Action
	if s.withActions {
		actions = msg.SlackActions
	}
	text, blocks := SlackMessage(msg, actions)
	body, err := MarshalSlackJSON(map[string]any{
		"channel":      s.channel,
		"text":         text,
		"blocks":       blocks,
		"unfurl_links": false,
		"unfurl_media": false,
	})
	if err != nil {
		return fmt.Errorf("marshal slack payload: %w", err)
	}
	return withRetry(3, []time.Duration{1 * time.Second, 3 * time.Second}, s.sleep, func() (bool, error) {
		return s.post(body)
	})
}

// MarshalSlackJSON is json.Marshal without HTML escaping: the text is
// already escaped the way Slack wants (&amp; &lt; &gt;), and encoding/json
// would otherwise turn those ampersands into & — valid JSON, but not
// what anyone reading a captured request expects to see.
func MarshalSlackJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// post does one chat.postMessage attempt. The bot token goes in the
// Authorization header, never the URL, so no error text can carry it.
func (s *SlackChannel) post(body []byte) (retryable bool, err error) {
	req, err := http.NewRequest(http.MethodPost, s.apiBase+"/chat.postMessage", bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("build slack request failed")
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := s.client.Do(req)
	if err != nil {
		return true, fmt.Errorf("slack chat.postMessage request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return true, fmt.Errorf("slack chat.postMessage: status %d", resp.StatusCode)
	}
	// Slack answers API errors with HTTP 200 and ok:false.
	var r struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return false, fmt.Errorf("slack chat.postMessage: decode response (status %d): %w", resp.StatusCode, err)
	}
	if !r.OK {
		return false, fmt.Errorf("slack chat.postMessage: status %d: %s", resp.StatusCode, r.Error)
	}
	return false, nil
}

// SlackMessage renders msg as chat.postMessage's "text" (the
// notification preview) and "blocks": the same plain-text notification
// every other channel sends, escaped for Slack (& < >) and split into
// sections of at most 3000 characters, then, when actions is non-empty,
// one actions block with a button per action. Exported for tests and the
// language goldens.
func SlackMessage(msg Message, actions []Action) (string, []map[string]any) {
	marker := i18n.T(msg.Lang, truncationMarker)
	full := slackEscape(FormatPlainText(msg))
	body := truncateEscaped(full, slackBodyMax, slackEscape(marker))
	var blocks []map[string]any
	for _, chunk := range splitEscaped(body, slackSectionMax) {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{"type": "mrkdwn", "text": chunk, "verbatim": true},
		})
	}
	if len(actions) > 0 {
		elems := make([]map[string]any, len(actions))
		for i, a := range actions {
			elems[i] = map[string]any{
				"type":      "button",
				"action_id": fmt.Sprintf("vg_action_%d", i),
				"text":      map[string]any{"type": "plain_text", "text": a.Label, "emoji": true},
				"value":     a.Data,
			}
		}
		blocks = append(blocks, map[string]any{"type": "actions", "block_id": SlackActionsBlockID, "elements": elems})
	}
	return truncateEscaped(full, slackFallbackMax, slackEscape(marker)), blocks
}

// truncateEscaped cuts escaped text to at most max runes, ending with
// marker, without leaving half an entity ("&am") at the cut.
func truncateEscaped(s string, max int, marker string) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	room := max - utf8.RuneCountInString(marker)
	if room < 0 {
		room = 0
	}
	return cutEntitySafe(s, room) + marker
}

// splitEscaped splits escaped text into chunks of at most max runes,
// preferring a newline as the cut point and never cutting an entity.
func splitEscaped(s string, max int) []string {
	var out []string
	for utf8.RuneCountInString(s) > max {
		head := cutEntitySafe(s, max)
		if nl := strings.LastIndex(head, "\n"); nl > len(head)/2 {
			head = head[:nl+1]
		}
		out = append(out, head)
		s = s[len(head):]
	}
	if s != "" || len(out) == 0 {
		out = append(out, s)
	}
	return out
}

// cutEntitySafe returns the longest prefix of s with at most n runes that
// does not end inside an "&...;" entity.
func cutEntitySafe(s string, n int) string {
	i, count := 0, 0
	for i < len(s) && count < n {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
		count++
	}
	head := s[:i]
	if amp := strings.LastIndex(head, "&"); amp >= 0 && amp > strings.LastIndex(head, ";") && i < len(s) {
		head = head[:amp]
	}
	return head
}
