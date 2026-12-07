package main

// Slack action buttons (slack_actions): the Telegram buttons' actions on
// type slack notification channels. The checks live in pkg/slackactions
// (request signature, conversation, user allowlist, button HMAC,
// single-use nonce); the actions themselves are execAction in
// tgactions.go, shared with Telegram.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/audit"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/slackactions"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// maxSlackButtons bounds the Slack nonce store, like maxTelegramButtons.
const maxSlackButtons = 3000

// slackActionTimeout bounds one press's work after Slack has been
// answered: the silence call (15s) plus the response_url post and its
// retries.
const slackActionTimeout = 60 * time.Second

type slackActions struct {
	store         tgactions.ButtonStore // in memory, or Postgres under ha (setupHA)
	signer        *tgactions.Signer
	proc          *slackactions.Processor
	signingSecret string
	silencer      silencer // nil: no silence button
	silenceFor    time.Duration
	now           func() time.Time
}

// slackButtonKey derives the key that signs button values from the
// signing secret, so the buttons need no second secret in config. The
// label keeps it from ever equalling a value Slack itself signs with.
func slackButtonKey(signingSecret string) string {
	m := hmac.New(sha256.New, []byte(signingSecret))
	m.Write([]byte("victoria-gateway slack button key v1"))
	return string(m.Sum(nil))
}

// newSlackActions builds the Slack button machinery for h. responsePrefix
// "" means only https://hooks.slack.com response URLs are posted to;
// tests pass their fake server's URL.
func newSlackActions(cfg *config.Config, h *handler, sil silencer, responsePrefix string) *slackActions {
	sc := cfg.SlackActions
	sa := &slackActions{
		store:         tgactions.NewStore(time.Duration(sc.EffectiveButtonTTLSec())*time.Second, maxSlackButtons, nil),
		signer:        tgactions.NewSigner(slackButtonKey(sc.SigningSecret)),
		signingSecret: sc.SigningSecret,
		silencer:      sil,
		silenceFor:    time.Duration(sc.EffectiveSilenceDurationSec()) * time.Second,
		now:           time.Now,
	}
	channels := map[string]bool{}
	for _, ch := range cfg.SlackChannels() {
		channels[ch.Channel] = true
	}
	allowed := make(map[string]bool, len(sc.AllowedUserIDs))
	for _, id := range sc.AllowedUserIDs {
		allowed[id] = true
	}
	sa.proc = &slackactions.Processor{
		Signer:    sa.signer,
		Store:     sa.store,
		Responder: &slackactions.Responder{HTTP: &http.Client{Timeout: 10 * time.Second}, AllowedPrefix: responsePrefix},
		Channels:  channels,
		Allowed:   allowed,
		Exec:      h.execSlackAction,
		Audit: func(ctx context.Context, actor, action, target, detail string) {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			h.recordAudit(actx, audit.Entry{Actor: actor, Action: action, Target: target, Detail: detail})
		},
		Count: h.metrics.IncSlackActionsTotal,
		Lang:  h.summaryLanguage(),
	}
	return sa
}

func (sa *slackActions) env() actionEnv {
	if sa == nil {
		return actionEnv{}
	}
	return actionEnv{silencer: sa.silencer, silenceFor: sa.silenceFor}
}

// slackButtons registers this notification's Slack buttons and returns
// them, or nil when slack_actions is off or buttons don't apply. They are
// separate nonces from the Telegram buttons (see the README).
func (h *handler) slackButtons(res alertResult, labels map[string]string) []notify.Action {
	sa := h.slackActions
	if sa == nil {
		return nil
	}
	return h.issueButtons("slack_actions", sa.store, sa.signer, sa.env(), res, labels)
}

func slackActor(u slackactions.User) actionActor {
	return actionActor{who: u.Display(), transport: "slack", title: "Slack", id: u.ID}
}

// execSlackAction carries out one verified Slack press.
func (h *handler) execSlackAction(ctx context.Context, kind tgactions.Kind, payload any, user slackactions.User) tgactions.Outcome {
	return h.execAction(ctx, kind, payload, slackActor(user), h.slackActions.env())
}

// handleSlackInteraction is the Interactivity Request URL. Order matters:
// the raw body is read (capped like the alert webhooks) and its Slack
// signature and timestamp checked before anything is parsed; only then is
// the payload decoded. Slack wants an answer within 3 seconds, so the
// request is acknowledged with an empty 200 straight away and the press
// is handled in the background (tracked in inFlight, so a shutdown waits
// for it), reporting back through the press's response_url.
func (h *handler) handleSlackInteraction(w http.ResponseWriter, r *http.Request) {
	sa := h.slackActions
	if sa == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBodyBytes {
		h.metrics.IncSlackActionsTotal("denied", "request_too_large")
		http.Error(w, fmt.Sprintf("request body exceeds %d bytes", maxWebhookBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}
	if err := slackactions.VerifyRequest(sa.signingSecret, r.Header, body, sa.now()); err != nil {
		// Not audited: anyone on the internet can reach this URL, and
		// the audit log is for what people did, not for scanners. It is
		// counted and logged (without the body) instead.
		reason := "request_signature"
		if errors.Is(err, slackactions.ErrStale) {
			reason = "request_stale"
		}
		h.metrics.IncSlackActionsTotal("denied", reason)
		log.Printf("slack_actions: refused a request from %s: %v", r.RemoteAddr, err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	pl, err := slackactions.ParsePayload(body)
	if err != nil {
		h.metrics.IncSlackActionsTotal("denied", "bad_payload")
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	if pl.Type != "block_actions" {
		// Shortcuts, view submissions and the like: this app defines
		// none, so there is nothing to do.
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), slackActionTimeout)
	h.inFlight.Add(1)
	go func() {
		defer h.inFlight.Done()
		defer cancel()
		sa.proc.Handle(ctx, pl)
	}()
}
