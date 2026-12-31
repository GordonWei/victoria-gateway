package slackactions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/i18n"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// ButtonStore is the part of the button store a press needs: the same
// single-use nonces the Telegram buttons use (tgactions.Store satisfies
// it). Issuing happens where the notification is built.
type ButtonStore interface {
	Claim(nonce string) (tgactions.Kind, any, error)
	Release(nonce string)
}

// Executor carries out a verified press. It runs off the request path
// (the HTTP handler has already answered Slack), but anything that can
// take minutes (an escalation) should still be started in the background.
type Executor func(ctx context.Context, kind tgactions.Kind, payload any, user User) tgactions.Outcome

// Responder posts to a press's response_url.
type Responder struct {
	HTTP *http.Client
	// AllowedPrefix, when non-empty, replaces the https://hooks.slack.com
	// check (tests point it at a fake server).
	AllowedPrefix string
	sleep         func(time.Duration)
}

// Post sends body as JSON to responseURL, retrying a transient failure
// (network error, 429, 5xx) twice.
func (r *Responder) Post(ctx context.Context, responseURL string, body any) error {
	if !ValidResponseURL(responseURL, r.AllowedPrefix) {
		return fmt.Errorf("slackactions: response_url is not a hooks.slack.com URL, not posting")
	}
	b, err := notify.MarshalSlackJSON(body)
	if err != nil {
		return fmt.Errorf("slackactions: marshal response: %w", err)
	}
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	sleep := r.sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			sleep(time.Duration(attempt) * time.Second)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, responseURL, bytes.NewReader(b))
		if err != nil {
			return fmt.Errorf("slackactions: build response request failed")
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := client.Do(req)
		if err != nil {
			// The URL itself is a short-lived credential for this
			// message; keep it out of the error.
			lastErr = fmt.Errorf("slackactions: response_url request failed")
			if ctx.Err() != nil {
				return lastErr
			}
			continue
		}
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("slackactions: response_url returned %d: %s", resp.StatusCode, snippet)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return lastErr
		}
	}
	return lastErr
}

// Processor checks and dispatches presses.
type Processor struct {
	Signer    *tgactions.Signer
	Store     ButtonStore
	Responder *Responder
	// Channels are the conversation IDs buttons are posted to; a press
	// from anywhere else is refused.
	Channels map[string]bool
	// Allowed are the user IDs whose presses are acted on.
	Allowed map[string]bool
	Exec    Executor
	// Audit records each outcome; actor is "slack:<user id>" plus
	// " (<username>)" when Slack sent one.
	Audit tgactions.Auditor
	// Count, if set, is told every outcome: action is the kind or
	// "denied", result the outcome or the refusal reason.
	Count func(action, result string)
	// Lang is the language of the refusal messages ("" is zh-TW).
	Lang string
}

// Refusal reasons, as recorded in audit and metrics. The button-level
// ones are the Telegram ones; DeniedChannel is Slack's word for the chat.
const (
	DeniedChannel   = "wrong_channel"
	DeniedUser      = tgactions.DeniedUser
	DeniedSignature = tgactions.DeniedSignature
	DeniedExpired   = tgactions.DeniedExpired
	DeniedReplay    = tgactions.DeniedReplay
	DeniedNoAction  = "no_action"
)

// Actor is the audit actor for u.
func Actor(u User) string {
	a := "slack:" + u.ID
	if u.Username != "" {
		a += " (" + u.Username + ")"
	} else if u.Name != "" {
		a += " (" + u.Name + ")"
	}
	return a
}

// Handle processes one verified block_actions payload: conversation, then
// user, then button signature, then nonce. Each refusal is answered with
// an ephemeral message, audited and counted; the Executor only sees
// presses that passed all four.
func (p *Processor) Handle(ctx context.Context, pl *Payload) {
	actor := Actor(pl.User)
	channel := pl.ChannelID()
	target := fmt.Sprintf("channel=%s message=%s", channel, pl.Container.MessageTS)
	deny := func(reason, text string) {
		p.audit(ctx, actor, "slack.action_denied", target, "reason="+reason)
		p.count("denied", reason)
		p.ephemeral(ctx, pl, text)
	}
	if len(pl.Actions) == 0 {
		deny(DeniedNoAction, i18n.T(p.Lang, "按鈕資料無效。"))
		return
	}
	if !p.Channels[channel] {
		deny(DeniedChannel, i18n.T(p.Lang, "這個按鈕不屬於本服務的通知群組。"))
		return
	}
	if !p.Allowed[pl.User.ID] {
		deny(DeniedUser, i18n.T(p.Lang, "你沒有權限使用這些按鈕。"))
		return
	}
	act := pl.Actions[0]
	nonce, err := p.Signer.Verify(act.Value)
	if err != nil {
		deny(DeniedSignature, i18n.T(p.Lang, "按鈕資料無效。"))
		return
	}
	kind, payload, err := p.Store.Claim(nonce)
	switch {
	case errors.Is(err, tgactions.ErrUsed):
		deny(DeniedReplay, i18n.T(p.Lang, "這個按鈕已經處理過了。"))
		return
	case err != nil:
		deny(DeniedExpired, i18n.T(p.Lang, "這個按鈕已過期（或服務重啟過），請到 /pending 頁面處理。"))
		return
	}
	out := p.Exec(ctx, kind, payload, pl.User)
	if out.Release || out.Keep {
		p.Store.Release(nonce)
	}
	detail := "result=" + out.Result
	if out.Detail != "" {
		detail += " " + out.Detail
	}
	p.audit(ctx, actor, "slack."+string(kind), target, detail)
	p.count(string(kind), out.Result)

	if out.Release || (out.Keep && out.Reply == "") {
		// Refused for a reason that can pass (rate limit, a failed
		// silence), or nothing changed (the same verdict again): the
		// message stays as it is, only the presser is told why.
		p.ephemeral(ctx, pl, out.Toast)
		return
	}
	line := out.Reply
	if line == "" {
		line = out.Toast
	}
	if pl.Message == nil || len(pl.Message.Blocks) == 0 {
		// Nothing to rewrite (Slack always sends the message for a
		// button on an app's message; this is belt and braces): say it
		// in the channel instead.
		p.respond(ctx, pl, map[string]any{"response_type": "in_channel", "replace_original": false, "text": line})
		return
	}
	var blocks []json.RawMessage
	if out.Keep {
		blocks = SetVerdictBlock(pl.Message.Blocks, line)
	} else {
		blocks = RewriteBlocks(pl.Message.Blocks, act.Value, line)
	}
	p.respond(ctx, pl, map[string]any{"replace_original": true, "text": pl.Message.Text, "blocks": blocks})
}

// RewriteBlocks returns a message's blocks with the outcome line added as
// a context block just above the buttons, and the button whose value is
// used removed (the whole actions block once it has no buttons left).
// Blocks other than the actions block are passed through untouched.
func RewriteBlocks(blocks []json.RawMessage, used, line string) []json.RawMessage {
	outcome, _ := notify.MarshalSlackJSON(map[string]any{
		"type":     "context",
		"elements": []map[string]any{{"type": "plain_text", "text": clip(line, 3000), "emoji": true}},
	})
	out := make([]json.RawMessage, 0, len(blocks)+1)
	placed := false
	for _, b := range blocks {
		var head struct {
			Type    string `json:"type"`
			BlockID string `json:"block_id"`
		}
		if json.Unmarshal(b, &head) != nil || head.Type != "actions" || head.BlockID != notify.SlackActionsBlockID {
			out = append(out, b)
			continue
		}
		out = append(out, outcome)
		placed = true
		var ab map[string]any
		if json.Unmarshal(b, &ab) != nil {
			continue
		}
		elems, _ := ab["elements"].([]any)
		kept := make([]any, 0, len(elems))
		for _, e := range elems {
			if m, ok := e.(map[string]any); ok && m["value"] == used {
				continue
			}
			kept = append(kept, e)
		}
		if len(kept) == 0 {
			continue
		}
		ab["elements"] = kept
		if nb, err := notify.MarshalSlackJSON(ab); err == nil {
			out = append(out, nb)
		}
	}
	if !placed {
		out = append(out, outcome)
	}
	return out
}

// verdictBlockID marks the context block holding the current verdict, so
// a changed verdict replaces the line instead of adding another one.
const verdictBlockID = "vg_verdict"

// SetVerdictBlock returns a message's blocks with line as the current
// verdict: an earlier verdict line is replaced, otherwise it is added just
// above the buttons. No button is removed.
func SetVerdictBlock(blocks []json.RawMessage, line string) []json.RawMessage {
	verdict, _ := notify.MarshalSlackJSON(map[string]any{
		"type":     "context",
		"block_id": verdictBlockID,
		"elements": []map[string]any{{"type": "plain_text", "text": clip(line, 3000), "emoji": true}},
	})
	blockID := func(b json.RawMessage) string {
		var head struct {
			BlockID string `json:"block_id"`
		}
		if json.Unmarshal(b, &head) != nil {
			return ""
		}
		return head.BlockID
	}
	replace := false
	for _, b := range blocks {
		replace = replace || blockID(b) == verdictBlockID
	}
	out := make([]json.RawMessage, 0, len(blocks)+1)
	placed := false
	for _, b := range blocks {
		switch id := blockID(b); {
		case id == verdictBlockID:
			if !placed {
				out = append(out, verdict)
				placed = true
			}
			continue
		case id == notify.SlackActionsBlockID && !replace && !placed:
			out = append(out, verdict)
			placed = true
		}
		out = append(out, b)
	}
	if !placed {
		out = append(out, verdict)
	}
	return out
}

// clip cuts s to at most n runes (Block Kit counts characters).
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func (p *Processor) ephemeral(ctx context.Context, pl *Payload, text string) {
	if text == "" {
		return
	}
	p.respond(ctx, pl, map[string]any{"response_type": "ephemeral", "replace_original": false, "text": text})
}

func (p *Processor) respond(ctx context.Context, pl *Payload, body map[string]any) {
	if p.Responder == nil || pl.ResponseURL == "" {
		return
	}
	if err := p.Responder.Post(ctx, pl.ResponseURL, body); err != nil {
		log.Printf("slack_actions: %v", err)
	}
}

func (p *Processor) audit(ctx context.Context, actor, action, target, detail string) {
	if p.Audit != nil {
		p.Audit(ctx, actor, action, target, detail)
	}
}

func (p *Processor) count(action, result string) {
	if p.Count != nil {
		p.Count(action, result)
	}
}
