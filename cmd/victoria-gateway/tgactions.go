package main

// Telegram action buttons (telegram_actions): what each button does once
// pkg/tgactions has verified the press. See that package's doc for the
// checks that come first (chat, user allowlist, HMAC, single-use nonce).
// issueButtons and execAction are transport-neutral: the Slack buttons
// (slackactions.go) use them too, so both do exactly the same thing.

import (
	"github.com/gordonwei/victoria-gateway/pkg/i18n"

	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/alertmanager"
	"github.com/gordonwei/victoria-gateway/pkg/audit"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// maxTelegramButtons bounds the nonce store: with up to five buttons per
// notification, the last thousand notifications keep working buttons.
const maxTelegramButtons = 5000

// silencer is the part of the Alertmanager client the silence button uses.
type silencer interface {
	CreateSilence(ctx context.Context, matchers []alertmanager.Matcher, duration time.Duration, createdBy, comment string) (string, error)
}

type telegramActions struct {
	store       tgactions.ButtonStore // memory; Postgres with ha.enabled (see ha.go)
	signer      *tgactions.Signer
	client      *tgactions.Client
	proc        *tgactions.Processor
	silencer    silencer // nil when there is no alertmanager block: no silence button
	silenceFor  time.Duration
	pollTimeout int
}

// escalationInput is what the escalate button needs to rerun an alert on
// the cloud: the same (already masked) alert, logs and RAG context the
// local model saw, and the route's escalation chain.
type escalationInput struct {
	alert      aiops.Alert
	logs       []aiops.LogEntry
	ragContext string
	steps      []escalationStep
}

// actionPayload is what every button of one notification refers to.
type actionPayload struct {
	alertName string
	host      string
	labels    map[string]string
	esc       *escalationInput // nil: no escalate button was offered
	// incidentID is the captured record the verdict buttons mark; 0 when
	// they weren't offered.
	incidentID int64
}

// newTelegramActions builds the button machinery for h. apiBase "" means
// the real Bot API; tests pass a fake server's URL.
func newTelegramActions(cfg *config.Config, h *handler, apiBase string, sil silencer) *telegramActions {
	tc := cfg.TelegramActions
	ta := &telegramActions{
		store:       tgactions.NewStore(time.Duration(tc.EffectiveButtonTTLSec())*time.Second, maxTelegramButtons, nil),
		signer:      tgactions.NewSigner(tc.HMACSecret),
		client:      tgactions.NewClient(apiBase, cfg.Telegram.BotToken),
		silencer:    sil,
		silenceFor:  time.Duration(tc.EffectiveSilenceDurationSec()) * time.Second,
		pollTimeout: tc.EffectivePollTimeoutSec(),
	}
	allowed := make(map[int64]bool, len(tc.AllowedUserIDs))
	for _, id := range tc.AllowedUserIDs {
		allowed[id] = true
	}
	ta.proc = &tgactions.Processor{
		Signer:  ta.signer,
		Store:   ta.store,
		Client:  ta.client,
		ChatID:  cfg.Telegram.ChatID,
		Allowed: allowed,
		Exec:    h.execTelegramAction,
		Audit: func(ctx context.Context, actor, action, target, detail string) {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			h.recordAudit(actx, audit.Entry{Actor: actor, Action: action, Target: target, Detail: detail})
		},
		Count: h.metrics.IncTelegramActionsTotal,
		Lang:  h.summaryLanguage(),
	}
	return ta
}

// run polls for presses until ctx is done.
func (ta *telegramActions) run(ctx context.Context) {
	ta.client.Poll(ctx, ta.pollTimeout, ta.proc.Handle, nil)
}

// telegramButtons registers this notification's buttons and returns them,
// or nil when buttons are off or don't apply. Escalate is offered only for
// a local result on a route with an escalation target; silence only with
// an alertmanager block.
func (h *handler) telegramButtons(res alertResult, labels map[string]string) []notify.Action {
	ta := h.tgActions
	if ta == nil {
		return nil
	}
	return h.issueButtons("telegram_actions", ta.store, ta.signer, ta.env(), res, labels)
}

// buttonStore is the part of the nonce store issuing buttons needs
// (tgactions.Store; kept behind an interface so the store can move).
type buttonStore interface {
	Issue(kinds []tgactions.Kind, payload any) (map[tgactions.Kind]string, error)
}

// actionEnv is what the actions need from the transport's config: the
// Alertmanager client (nil: no silence button) and the silence length.
type actionEnv struct {
	silencer   silencer
	silenceFor time.Duration
}

func (ta *telegramActions) env() actionEnv {
	if ta == nil {
		return actionEnv{}
	}
	return actionEnv{silencer: ta.silencer, silenceFor: ta.silenceFor}
}

// issueButtons registers one notification's buttons in store and returns
// them signed with signer — the same decision for every transport:
// nothing for a suppressed alert, escalate only for a local result on a
// route with an escalation target, silence only with an alertmanager
// block and an alertname, and the two verdict buttons only when the
// analysis was captured and the incident_judgments table exists.
func (h *handler) issueButtons(logPrefix string, store buttonStore, signer *tgactions.Signer, env actionEnv, res alertResult, labels map[string]string) []notify.Action {
	if res.AnalyzedBy == "suppressed" {
		return nil
	}
	p := &actionPayload{alertName: res.AlertName, host: res.Host, labels: labels}
	kinds := []tgactions.Kind{tgactions.KindAck}
	if res.escInput != nil && res.AnalyzedBy == "local" && res.Error == "" {
		p.esc = res.escInput
		kinds = append(kinds, tgactions.KindEscalate)
	}
	if env.silencer != nil && labels["alertname"] != "" {
		kinds = append(kinds, tgactions.KindSilence)
	}
	if h.judgments != nil && res.pendingID != 0 && res.Error == "" {
		p.incidentID = res.pendingID
		kinds = append(kinds, tgactions.KindJudgeCorrect, tgactions.KindJudgeWrong)
	}
	nonces, err := store.Issue(kinds, p)
	if err != nil {
		log.Printf("%s: could not issue buttons, sending without them: %v", logPrefix, err)
		return nil
	}
	lang := h.summaryLanguage()
	label := map[tgactions.Kind]string{
		tgactions.KindAck:      i18n.T(lang, "✅ 確認"),
		tgactions.KindEscalate: i18n.T(lang, "☁️ 立即升級"),
		tgactions.KindSilence:  i18n.T(lang, "🔕 靜默 ") + shortDuration(env.silenceFor),

		tgactions.KindJudgeCorrect: i18n.T(lang, "✅ 判對"),
		tgactions.KindJudgeWrong:   i18n.T(lang, "❌ 判錯"),
	}
	out := make([]notify.Action, 0, len(kinds))
	for _, k := range kinds {
		row := 0
		if k == tgactions.KindJudgeCorrect || k == tgactions.KindJudgeWrong {
			row = 1
		}
		out = append(out, notify.Action{Label: label[k], Data: signer.Sign(nonces[k]), Row: row})
	}
	return out
}

func shortDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dm", int(d/time.Minute))
}

func telegramWho(u tgactions.User) string {
	if u.Username != "" {
		return "@" + u.Username
	}
	return fmt.Sprintf("user %d", u.ID)
}

// actionActor is who pressed a button, in the forms the actions write
// down: who (shown in the chat reply), and transport/title/id for the
// escalation reason and the silence's createdBy and comment.
type actionActor struct {
	who       string // "@oncall", "user 42"
	transport string // "telegram", "slack"
	title     string // "Telegram", "Slack"
	id        string // the transport's user id
}

func telegramActor(u tgactions.User) actionActor {
	return actionActor{who: telegramWho(u), transport: "telegram", title: "Telegram", id: fmt.Sprint(u.ID)}
}

// execTelegramAction carries out one verified Telegram press.
func (h *handler) execTelegramAction(ctx context.Context, kind tgactions.Kind, payload any, user tgactions.User) tgactions.Outcome {
	return h.execAction(ctx, kind, payload, telegramActor(user), h.tgActions.env())
}

// execAction carries out one verified press, whichever transport it came
// from; only the wording of who did it differs.
func (h *handler) execAction(ctx context.Context, kind tgactions.Kind, payload any, who actionActor, env actionEnv) tgactions.Outcome {
	lang := h.summaryLanguage()
	p, ok := payload.(*actionPayload)
	if !ok {
		return tgactions.Outcome{Result: "error", Toast: i18n.T(lang, "內部錯誤：無法辨識這個按鈕。")}
	}
	subject := fmt.Sprintf("alertname=%s host=%s", p.alertName, p.host)
	switch kind {
	case tgactions.KindAck:
		return tgactions.Outcome{
			Result: "ok", Detail: subject, Toast: i18n.T(lang, "已確認。"),
			Reply: i18n.Tf(lang, "✅ %s 已確認處理 %s（%s）", who.who, p.alertName, p.host),
		}
	case tgactions.KindEscalate:
		return h.actionEscalate(p, who, subject)
	case tgactions.KindSilence:
		return h.actionSilence(ctx, p, who, env, subject)
	case tgactions.KindJudgeCorrect:
		return h.actionJudge(ctx, p, who, rag.VerdictCorrect, subject)
	case tgactions.KindJudgeWrong:
		return h.actionJudge(ctx, p, who, rag.VerdictWrong, subject)
	}
	return tgactions.Outcome{Result: "error", Detail: subject, Toast: i18n.T(lang, "不支援的動作。")}
}

func (h *handler) actionEscalate(p *actionPayload, who actionActor, subject string) tgactions.Outcome {
	lang := h.summaryLanguage()
	if p.esc == nil || len(p.esc.steps) == 0 {
		return tgactions.Outcome{Result: "no_target", Detail: subject, Toast: i18n.T(lang, "這則告警沒有可升級的雲端目標。")}
	}
	reason := fmt.Sprintf("%s button by user %s", who.transport, who.id)
	if !h.allowEscalation() {
		h.metrics.IncEscalationRateLimitedTotal(p.esc.steps[0].display)
		h.auditEscalationRateLimited(p.esc.alert, reason)
		return tgactions.Outcome{
			Result: "rate_limited", Detail: subject, Release: true,
			Toast: i18n.T(lang, "已達 escalation.max_per_hour 上限，這個按鈕稍後還能再按。"),
		}
	}
	// A cloud call can take minutes; the press is answered now and the
	// result arrives as a normal notification. Tracked in inFlight so a
	// shutdown waits for it like any other analysis.
	esc := p.esc
	incidentID := p.incidentID
	h.inFlight.Add(1)
	go func() {
		defer h.inFlight.Done()
		result, step, err := h.runEscalation(esc.steps, esc.alert, esc.logs, esc.ragContext, reason)
		msg := notify.Message{AlertName: p.alertName, Host: p.host, Lang: lang}
		if err != nil {
			msg.Error = i18n.T(lang, "立即升級失敗：") + h.maskText(err.Error())
		} else {
			h.recordButtonEscalation(incidentID)
			result = h.maskResult(result)
			msg.Summary = result.Summary
			msg.AnalyzedBy = "cloud"
			msg.EscalatedTo = step.display
		}
		h.notifier.Dispatch(msg, p.labels)
	}()
	return tgactions.Outcome{
		Result: "ok", Detail: subject + " started=true", Toast: i18n.T(lang, "已送出升級，結果會另外推播。"),
		Reply: i18n.Tf(lang, "☁️ %s 要求立即升級 %s（%s），分析中…", who.who, p.alertName, p.host),
	}
}

// actionJudge records the presser's verdict on the analysis. Pressing the
// verdict already recorded changes nothing; pressing the other one changes
// it. The buttons stay usable either way.
func (h *handler) actionJudge(ctx context.Context, p *actionPayload, who actionActor, verdict, subject string) tgactions.Outcome {
	lang := h.summaryLanguage()
	if h.judgments == nil || p.incidentID == 0 {
		return tgactions.Outcome{Result: "no_target", Detail: subject, Release: true, Toast: i18n.T(lang, "目前無法標記判斷。")}
	}
	subject = fmt.Sprintf("%s id=%d verdict=%s", subject, p.incidentID, verdict)
	failed := tgactions.Outcome{Result: "error", Detail: subject, Release: true, Toast: i18n.T(lang, "記錄判斷失敗，請稍後再試或到 /pending 頁面標記。")}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := h.judgments.GetJudgment(ctx, p.incidentID)
	if err != nil {
		log.Printf("%s_actions: get verdict %d: %v", who.transport, p.incidentID, err)
		return failed
	}
	if current.Verdict == verdict {
		toast := i18n.T(lang, "已經標記為判對。")
		if verdict == rag.VerdictWrong {
			toast = i18n.T(lang, "已經標記為判錯。")
		}
		return tgactions.Outcome{Result: "unchanged", Detail: subject, Keep: true, Toast: toast}
	}
	actor := who.transport + ":" + who.id
	switch err := h.judgments.SetVerdict(ctx, p.incidentID, verdict, actor); {
	case errors.Is(err, rag.ErrNotFound):
		return tgactions.Outcome{Result: "no_target", Detail: subject, Release: true, Toast: i18n.T(lang, "找不到這筆紀錄。")}
	case err != nil:
		log.Printf("%s_actions: set verdict %d: %v", who.transport, p.incidentID, err)
		return failed
	}
	// The same entry the web page writes, so verdict changes can be read
	// from one action whichever way they were made.
	h.recordAudit(ctx, audit.Entry{
		Actor:  actor,
		Action: "judgment.set",
		Target: fmt.Sprintf("id=%d", p.incidentID),
		Detail: "verdict=" + verdict,
	})
	reply := i18n.Tf(lang, "✅ %s 把 %s（%s）的分析標記為判對", who.who, p.alertName, p.host)
	if verdict == rag.VerdictWrong {
		reply = i18n.Tf(lang, "❌ %s 把 %s（%s）的分析標記為判錯", who.who, p.alertName, p.host)
	}
	return tgactions.Outcome{Result: "ok", Detail: subject, Keep: true, Toast: i18n.T(lang, "已記錄。"), Reply: reply}
}

// silenceIdentityLabels are the labels, besides alertname, that a silence
// matches on when the alert has them: the ones that say which thing is
// alerting, so the silence covers this host or workload, not every alert
// of the same name.
var silenceIdentityLabels = []string{"host", "instance", "namespace", "pod", "deployment", "statefulset"}

func silenceMatchers(labels map[string]string) []alertmanager.Matcher {
	m := []alertmanager.Matcher{alertmanager.NewExactMatcher("alertname", labels["alertname"])}
	for _, k := range silenceIdentityLabels {
		if v := labels[k]; v != "" {
			m = append(m, alertmanager.NewExactMatcher(k, v))
		}
	}
	return m
}

func (h *handler) actionSilence(ctx context.Context, p *actionPayload, who actionActor, env actionEnv, subject string) tgactions.Outcome {
	lang := h.summaryLanguage()
	if env.silencer == nil || p.labels["alertname"] == "" {
		return tgactions.Outcome{Result: "no_target", Detail: subject, Toast: i18n.T(lang, "沒有設定 Alertmanager，無法靜默。")}
	}
	dur := env.silenceFor
	if limit := time.Duration(config.TelegramActionsMaxSilenceSec) * time.Second; dur > limit {
		dur = limit // config validation already enforces this; belt and braces
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id, err := env.silencer.CreateSilence(sctx, silenceMatchers(p.labels), dur,
		fmt.Sprintf("victoria-gateway (%s user %s)", who.transport, who.id),
		fmt.Sprintf("Silenced for %s from a victoria-gateway %s button; expires on its own.", dur, who.title))
	if err != nil {
		log.Printf("%s_actions: create silence for %s: %v", who.transport, subject, err)
		return tgactions.Outcome{Result: "error", Detail: subject, Release: true, Toast: i18n.T(lang, "建立靜默失敗，請稍後再試或到 Alertmanager 手動處理。")}
	}
	return tgactions.Outcome{
		Result: "ok", Detail: fmt.Sprintf("%s silence_id=%s duration=%s", subject, id, dur), Toast: i18n.T(lang, "已靜默。"),
		Reply: i18n.Tf(lang, "🔕 %s 已靜默 %s（%s）%s，到期自動解除（silence %s）", who.who, p.alertName, p.host, shortDuration(dur), id),
	}
}
