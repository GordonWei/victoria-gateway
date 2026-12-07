// Package slackactions is the Slack side of the notification buttons
// (acknowledge, escalate now, silence) that pkg/tgactions implements for
// Telegram. The buttons themselves — the signed single-use nonce, the
// Store, the Kinds and the Outcome an action returns — are tgactions'
// and are reused as they are; this package adds what is different about
// Slack:
//
//   - Presses arrive as HTTP POSTs from Slack to the app's Interactivity
//     Request URL (Telegram's are long-polled). VerifyRequest checks
//     Slack's v0 request signature (HMAC-SHA256 with the app's signing
//     secret over "v0:{timestamp}:{raw body}") and refuses a timestamp
//     more than five minutes off, before the body is parsed at all.
//   - The payload is a block_actions JSON document (ParsePayload).
//   - Feedback goes back through the press's response_url: an ephemeral
//     message to the presser for a refusal, or the original message
//     rewritten with the outcome and without the used button.
//
// Processor applies the same checks in the same order as the Telegram
// one (conversation, user allowlist, button signature, nonce), audits
// every outcome and only then hands the press to an Executor.
package slackactions

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxSkew is how far a request's X-Slack-Request-Timestamp may be from
// now, either way, before the request is refused as a possible replay.
const MaxSkew = 5 * time.Minute

// Request verification errors.
var (
	ErrUnsigned     = errors.New("slackactions: request has no Slack signature or timestamp")
	ErrStale        = errors.New("slackactions: request timestamp is more than 5 minutes off")
	ErrBadSignature = errors.New("slackactions: request signature does not match")
)

// VerifyRequest checks that body, as received, was signed by Slack with
// secret. It must be given the raw body (before any form parsing) and
// now; header is the request's headers.
func VerifyRequest(secret string, header http.Header, body []byte, now time.Time) error {
	ts := header.Get("X-Slack-Request-Timestamp")
	sig := header.Get("X-Slack-Signature")
	if ts == "" || sig == "" || secret == "" {
		return ErrUnsigned
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrUnsigned
	}
	if d := now.Sub(time.Unix(sec, 0)); d > MaxSkew || d < -MaxSkew {
		return ErrStale
	}
	// Constant-time: hmac.Equal does not stop at the first difference.
	if !hmac.Equal([]byte(sig), []byte(Sign(secret, ts, body))) {
		return ErrBadSignature
	}
	return nil
}

// Sign returns the X-Slack-Signature value for body at ts — what
// VerifyRequest compares against. The gateway never signs anything it
// sends with it; tests use it to build requests exactly as Slack does.
func Sign(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("v0:" + ts + ":"))
	m.Write(body)
	return "v0=" + hex.EncodeToString(m.Sum(nil))
}

// User is the presser.
type User struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	TeamID   string `json:"team_id"`
}

// Display is how the presser is named in messages: @username when Slack
// sent one, else the user ID.
func (u User) Display() string {
	if u.Username != "" {
		return "@" + u.Username
	}
	if u.Name != "" {
		return "@" + u.Name
	}
	return "user " + u.ID
}

// Action is one element of a block_actions payload's actions array.
type Action struct {
	ActionID string `json:"action_id"`
	BlockID  string `json:"block_id"`
	Type     string `json:"type"`
	Value    string `json:"value"`
	ActionTS string `json:"action_ts"`
}

// Message is the message the pressed button was on, as Slack sends it
// back. Blocks are kept raw so a rewrite changes only what it must.
type Message struct {
	TS     string            `json:"ts"`
	Text   string            `json:"text"`
	Blocks []json.RawMessage `json:"blocks"`
}

// Payload is the subset of a block_actions payload this package reads.
type Payload struct {
	Type string `json:"type"`
	User User   `json:"user"`
	Team struct {
		ID string `json:"id"`
	} `json:"team"`
	Channel struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"channel"`
	Container struct {
		Type        string `json:"type"`
		MessageTS   string `json:"message_ts"`
		ChannelID   string `json:"channel_id"`
		IsEphemeral bool   `json:"is_ephemeral"`
	} `json:"container"`
	Message     *Message `json:"message"`
	ResponseURL string   `json:"response_url"`
	Actions     []Action `json:"actions"`
}

// ChannelID is the conversation the press came from.
func (p *Payload) ChannelID() string {
	if p.Channel.ID != "" {
		return p.Channel.ID
	}
	return p.Container.ChannelID
}

// ParsePayload decodes an interactivity request body: form-encoded, with
// the JSON document in the "payload" field. Call it only after
// VerifyRequest.
func ParsePayload(body []byte) (*Payload, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("slackactions: body is not form-encoded")
	}
	raw := form.Get("payload")
	if raw == "" {
		return nil, fmt.Errorf("slackactions: body has no payload field")
	}
	var p Payload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("slackactions: payload is not valid JSON")
	}
	if p.Type == "" {
		return nil, fmt.Errorf("slackactions: payload has no type")
	}
	return &p, nil
}

// ValidResponseURL reports whether u may be posted to: https on
// hooks.slack.com, or (tests only) under allowedPrefix. The request was
// signed by Slack, but a check this cheap keeps a mistake elsewhere from
// turning the gateway into something that POSTs wherever it is told.
func ValidResponseURL(u, allowedPrefix string) bool {
	if allowedPrefix != "" {
		return strings.HasPrefix(u, allowedPrefix)
	}
	p, err := url.Parse(u)
	return err == nil && p.Scheme == "https" && strings.EqualFold(p.Hostname(), "hooks.slack.com") && p.User == nil
}
