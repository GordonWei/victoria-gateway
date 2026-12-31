# Notifications

[← Back to the README](../README.md)

## Notification routing: multiple channels

By default there is one destination: the top-level `telegram` block, and
every alert's summary goes there. The optional `notifications` block turns
that into label-based routing across named channels:

```yaml
notifications:
  channels:
    - name: "critical-ops"
      type: telegram
      bot_token: "..."
      chat_id: -100123456789
    - name: "itsm-webhook"
      type: webhook
      url: "http://internal-itsm/api/v1/alerts"
      # headers: { Authorization: "Bearer ..." }   # optional
      # method: POST                                # optional
  routes:
    - matchers: { severity: critical, alertname: "Instance*" }
      channels: ["critical-ops", "itsm-webhook"]
    - default: true
      channels: ["critical-ops"]
```

Routes are a flat, first-match list — matchers use the exact same
label-glob syntax as maintenance windows (AND across matchers, `*`/`?`
globs that cross `/`). A `default: true` route matches everything and must
come last; a route with no default means unmatched alerts are deliberately
not delivered. One route can fan out to several channels; each delivery is
independent (one channel failing never blocks the others) and counted
per-channel at `/metrics` (`victoria_gateway_notify_push_total{channel=...}`
and `..._failure_total`).

Backward compatibility: with no `notifications` block, nothing changes.
With both, the top-level `telegram` becomes the implicit default route —
unless the routes already declare their own `default: true`, in which case
the top-level block is ignored (with a startup log line saying so).

`type: webhook` channels POST a JSON body mirroring the analysis
response's `alert_result` shape (`alert_name`, `host`, `summary`,
`analyzed_by`, plus `similar_incidents` when present).

#### Slack, Teams and other chat webhooks

That fixed body is written for a consumer built against this service. A
chat product's incoming webhook wants its own schema: Slack's rejects a
body with no `text` (or `blocks`), and a Teams Workflows webhook expects
an Adaptive Card message. So a bare `type: webhook` channel pointed at
either one does not work. Give the channel a `body_template` (a Go
`text/template`) that renders the schema the endpoint expects:

```yaml
notifications:
  channels:
    - name: "slack-ops"
      type: webhook
      url: "https://hooks.slack.com/services/REPLACE/REPLACE/REPLACE"
      body_template: '{"text": {{json (slack .Text)}}}'
    - name: "teams-ops"
      type: webhook
      url: "REPLACE-workflows-webhook-url"
      body_template: |
        {"type":"message","attachments":[{"contentType":"application/vnd.microsoft.card.adaptive",
        "content":{"type":"AdaptiveCard","$schema":"http://adaptivecards.io/schemas/adaptive-card.json",
        "version":"1.4","body":[{"type":"TextBlock","text":{{json (truncate 20000 .Text)}},"wrap":true}]}}]}
  routes:
    - default: true
      channels: ["slack-ops", "teams-ops"]
```

The template sees `.AlertName`, `.Host`, `.Summary`, `.AnalyzedBy`,
`.EscalatedTo`, `.Error`, `.PendingURL`, `.MitigationNote`, `.Note`, `.Similar`
(a list of `.Ref` / `.Date` / `.URL`), and `.Text`: the whole
notification pre-rendered as plain text, the same content as the Telegram
push without its HTML. Wrap anything free-form in `{{json ...}}`, which
quotes and escapes it: an LLM summary routinely contains quotes and
newlines, and pasted into a template bare it breaks the JSON. Two more
functions help with chat products: `slack` escapes `&`, `<` and `>` into
the entities Slack's message text expects (without it, a summary that
mentions `<details>` or `a && b` is read as a link or mention), and
`truncate N` cuts a string to at most N UTF-8 bytes, never mid-character,
ending with the same 「已截斷」 marker the Telegram push uses — chat
webhooks cap the request size, and a long cloud analysis in Chinese is
three bytes a character. Apply both inside `json`, e.g.
`{{json (truncate 20000 (slack .Text))}}`. The
rendered body must be valid JSON. If it is not, the gateway refuses to
send it, logs the reason, and counts a failed push for that channel.
`body_template` is only valid on `type: webhook`, and a template that
does not parse stops the service at startup instead of failing at the
first alert.

What is and is not verified: the rendering is unit-tested against local
`httptest` servers (a Slack-shaped `{"text": ...}` body and a Teams
Adaptive Card envelope, including a summary with quotes, newlines and
angle brackets). Slack has been sent to a real incoming webhook
(2026-10-04). **Teams has not**: its Adaptive Card schema comes from the
product documentation, not a live test, so try it with a throwaway
channel first. A Teams Adaptive Card message is limited to about 28 KB,
which is why the example above truncates the text to 20000 bytes; nothing
truncates it unless the template asks for it.

#### Slack through an app's bot token: `type: slack`

An incoming webhook can only post. To get [action
buttons](#action-buttons-on-slack-notifications) on Slack, the message has
to be posted by a Slack app with a bot token, because Slack only sends
button presses for messages an app posted. `type: slack` does that with
`chat.postMessage`:

```yaml
notifications:
  channels:
    - name: "slack-app"
      type: slack
      bot_token: ""                 # or VICTORIA_GATEWAY_NOTIFY_SLACK_APP_BOT_TOKEN
      channel: "REPLACE-C0123456789" # the conversation ID, not "#alerts"
  routes:
    - default: true
      channels: ["slack-app"]
```

The message is the same plain-text notification the other channels send
(`.Text` above), escaped for Slack and split into Block Kit sections of at
most 3000 characters (12000 in total, ending with the 「已截斷」 marker if
cut). Sections are sent with `verbatim: true`, so Slack does not turn text
in an LLM summary such as `@channel` into a mention; the price is that
URLs are not auto-linked by the message itself. The app needs the
`chat:write` scope and has to be in the channel (`/invite @your-app`);
otherwise Slack answers `not_in_channel`, which is logged and counted as
a failed push like any other. Transient failures (network, 429, 5xx) are
retried twice; `ok:false` answers are not. `type: slack` takes no `url`
or `body_template`. Without `slack_actions`, such a channel posts plain
messages and nothing listens for presses.

#### Getting alerts from something other than Alertmanager

Three inputs are built in: `/webhook/alertmanager`, `/webhook/grafana`
and `/webhook/generic/{name}` (see [Alert sources other than
Alertmanager](alert-intake.md#alert-sources-other-than-alertmanager)). Most senders that
POST JSON — Zabbix, Datadog, in-house tools — fit a `generic` mapping
without any code. A translator in front of the gateway is only needed when
the sender can't be pointed at a plain JSON webhook. A CloudWatch alarm is
the usual example: SNS wraps the alarm in its own envelope and first sends
a subscription confirmation, so it is typically SNS → a Lambda function (or
any small service) that rebuilds the alarm as this Alertmanager payload and
POSTs it:

```json
{
  "version": "4",
  "status": "firing",
  "alerts": [{
    "status": "firing",
    "labels": {"alertname": "HighErrorRate", "host": "checkout-api", "cloud": "aws"},
    "annotations": {"summary": "5xx rate above 5% for 5 minutes"},
    "startsAt": "2026-09-30T02:15:00Z",
    "fingerprint": "cloudwatch-HighErrorRate-checkout-api"
  }]
}
```

Things the translator has to get right, all of which the gateway checks
or depends on: `version` must be the string `"4"` and `alerts` must be
non-empty, or the request is rejected; `startsAt` must be RFC3339, since
it anchors the log query window; the labels must identify what to look
up (`host`/`instance`, or `namespace` + `pod`/`deployment`/`statefulset`),
because that is what the log query is built from; and a stable
`fingerprint` per alarm lets the gateway's dedup recognise a repeated
notification for the same episode (with none, every delivery is analyzed
again). Send `"status": "resolved"` when the alarm returns to OK so the
dedup entry is cleared. Labels are also what `hybrid_routes`,
`notifications.routes` and maintenance-window matchers match on, so the
`cloud: aws` label above is how such an alert reaches an AWS log source.

This translator is not part of the repository, and the payload above is
built from the format the gateway parses, not from a captured CloudWatch
event; the gateway side is covered by its own tests, the Lambda side is
yours to write and test.

Delivery reliability, both channel types: messages that fail on a
transient error (network error, 429, 5xx) are retried twice with short
backoff; permanent rejections (4xx) are not retried. Telegram messages are
truncated below the API's 4096-character limit (without splitting an HTML
entity or tag) instead of being silently rejected whole — the failure mode
before this existed was "long cloud analysis = no notification at all".


### Getting a Telegram bot token and chat ID

1. Message [@BotFather](https://t.me/BotFather) on Telegram, send `/newbot`,
   follow the prompts. You get a token back that looks like
   `123456789:AAExampleTokenNotReal`.
2. Send any message to your new bot (DM it directly, or add it to a group).
3. Hit `https://api.telegram.org/bot<token>/getUpdates` in a browser or with
   curl. The `chat.id` field in the response is your `chat_id`.

### Action buttons on Telegram notifications

*(v1.14.0.)* With `telegram_actions` on, each notification
to the top-level `telegram` chat carries up to three action buttons, plus
two [verdict buttons](#verdict-buttons) on a second row:

| Button | What it does | Shown when |
|---|---|---|
| ✅ 確認 | Posts "<who> 已確認處理 ..." in the chat, so the others know someone has it. It does **not** confirm the incident into RAG: that needs a written resolution, which stays on `/pending/{id}` (or `note`, or the tracker issue). | always |
| ☁️ 立即升級 | Sends the alert to the route's cloud escalation target(s) now, with the same masked alert, logs and RAG context the local model saw. The result arrives as a new notification. Counts against `escalation.max_per_hour` like any escalation; when the hour's budget is used up the press is refused and the button stays usable for later. | the local model answered and the route has an escalation target |
| 🔕 靜默 1h | Creates an Alertmanager silence (the same self-expiring kind `suppression-candidates --apply-silences` makes) on `alertname` plus whichever of `host`, `instance`, `namespace`, `pod`, `deployment`, `statefulset` the alert has. | an `alertmanager:` block is configured |

```yaml
telegram:
  bot_token: "..."
  chat_id: -1001234567890
rag:
  enabled: true                    # required: every press is audited (audit_log stays on)
  # ... postgres_dsn / embedding_endpoint / embedding_model as usual
telegram_actions:
  enabled: true
  allowed_user_ids: [123456789]   # Telegram user ids, not usernames; required
  hmac_secret: ""                  # at least 32 characters, or VICTORIA_GATEWAY_TELEGRAM_ACTIONS_HMAC_SECRET
  # button_ttl_sec: 3600           # how long buttons work; 60 to 86400
  # silence_duration_sec: 3600     # 60 to 7200: two hours is the hard cap
  # poll_timeout_sec: 30           # getUpdates long-poll timeout
alertmanager:                      # optional; without it there is no silence button
  endpoint: "http://alertmanager:9093"
```

How a press is checked, in this order; anything that fails is answered
with a short refusal, audited as `telegram.action_denied` and counted in
`victoria_gateway_telegram_actions_total{action="denied"}`, and nothing
else happens:

1. **The chat.** The press must come from a message in `telegram.chat_id`.
2. **The person.** `from.id` must be in `allowed_user_ids`. Being in the
   group is not enough.
3. **The signature.** A button's callback data is only `v1:<nonce>:<hmac>`:
   an HMAC-SHA256 over the nonce with `hmac_secret`. Edited or forged
   data fails here.
4. **The nonce.** Which action a button is, and which alert it is for,
   live only in the server's memory under that nonce, with an expiry. The
   first press uses it up; a second press, a replayed callback or a
   double click gets "already handled" (the verdict buttons are the
   exception, see [below](#verdict-buttons)). Buttons expire after
   `button_ttl_sec`, and all of them stop working on a restart (nothing
   is persisted).

Presses arrive by long-polling the Bot API's `getUpdates`, so no inbound
webhook or public URL is opened. Telegram allows one consumer per bot:
if the same bot token already has a webhook set, or another process
polls it, `getUpdates` fails with a 409 conflict (logged and retried
with backoff). Use a bot token that nothing else polls. Buttons go only
on the top-level `telegram` chat (whose bot is the one polled), not on
`notifications.channels` of type `telegram`; with a `notifications`
block that has its own default route, the top-level chat isn't used and
a startup line says no buttons will be shown. Every carried-out action is
audited (`telegram.ack` / `telegram.escalate` / `telegram.silence`, actor
`telegram:<user id>`), and the escalation itself also writes the usual
`escalation.trigger` / `escalation.rate_limited` entries. Because of
that, `telegram_actions` needs the audit log: `rag.enabled: true` with
`rag.audit_log` left on, or the config is rejected at startup.

### Action buttons on Slack notifications

With `slack_actions` on, every notification sent through a [`type: slack`
channel](#slack-through-an-apps-bot-token-type-slack) carries the same
buttons as Telegram (✅ ack, ☁️ escalate now, 🔕 silence, and the two
[verdict buttons](#verdict-buttons)), shown on
the same conditions and doing exactly the same thing: the actions are one
implementation shared by both transports. A Slack incoming webhook
(`type: webhook` to `hooks.slack.com`) can't have buttons: Slack only
sends presses for messages an app posted. With `slack_actions` on and no
`type: slack` channel, the config is rejected with that explanation, and
`doctor` warns about each incoming-webhook channel that won't get
buttons.

**Setting up the Slack app** (api.slack.com/apps → Create New App → From
scratch):

1. **OAuth & Permissions → Bot Token Scopes:** add `chat:write`. That is
   the only scope needed: posting the notification, and the post-press
   updates go through the press's `response_url`, which needs no token.
   (`chat:write.public` is not needed if you invite the app to the
   channel.) Install the app to the workspace and copy the **Bot User
   OAuth Token** into the channel's `bot_token` (or
   `VICTORIA_GATEWAY_NOTIFY_<NAME>_BOT_TOKEN`).
2. **Interactivity & Shortcuts:** turn Interactivity on and set the
   **Request URL** to `https://<your public host>/slack/interactions`.
   Slack must be able to reach it over HTTPS (a reverse proxy or tunnel in
   front of `listen_addr`); `doctor` prints the full URL when
   `rag.public_base_url` is set. Leave Shortcuts and Select Menus empty.
3. **Basic Information → App Credentials:** copy the **Signing Secret**
   (not the deprecated Verification Token) into `slack_actions.signing_secret`
   or `VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET`.
4. In Slack, `/invite @your-app` in the channel, and copy the channel ID
   (channel details, bottom) into `channel`. Copy each allowed person's
   member ID (profile → ⋮ → Copy member ID) into `allowed_user_ids`.

```yaml
notifications:
  channels:
    - name: "slack-app"
      type: slack
      bot_token: ""                       # VICTORIA_GATEWAY_NOTIFY_SLACK_APP_BOT_TOKEN
      channel: "REPLACE-C0123456789"
  routes:
    - default: true
      channels: ["slack-app"]
rag:
  enabled: true                           # required: every press is audited
slack_actions:
  enabled: true
  allowed_user_ids: ["REPLACE-U0123ABCD"] # Slack member IDs; required
  signing_secret: ""                      # VICTORIA_GATEWAY_SLACK_ACTIONS_SIGNING_SECRET
  # button_ttl_sec: 3600                  # 60 to 86400
  # silence_duration_sec: 3600            # 60 to 7200
alertmanager:                             # optional; without it, no silence button
  endpoint: "http://alertmanager:9093"
```

How a request is checked, in this order:

1. **Size.** The body is read raw, capped at the same 4 MiB as the alert
   webhooks (413 beyond that).
2. **Slack's signature, before anything is parsed.** `X-Slack-Signature`
   must equal `v0=` + hex HMAC-SHA256 over `v0:{X-Slack-Request-Timestamp}:{raw body}`
   with the signing secret, compared in constant time, and the timestamp
   must be within five minutes of the gateway's clock (either way).
   Missing, wrong or stale: 401, counted in
   `victoria_gateway_slack_actions_total{action="denied"}` as
   `request_signature` / `request_stale` and logged, but not audited
   (anyone can reach the URL; the audit log records what people did). This
   endpoint is not behind `webhook_auth` or `webui_auth` (Slack can't send
   either); the signature is its only authentication, and there is no
   other way in.
3. **The channel.** The press must come from one of the `type: slack`
   channels' conversation IDs.
4. **The person.** `user.id` must be in `allowed_user_ids`. As with
   Telegram, the list is required and there is no "anyone in the channel"
   mode: membership of a Slack channel is usually much wider than the set
   of people who should be able to silence alerts or spend on a cloud
   model, so an empty list is a startup error rather than "deny all" or
   "allow all".
5. **The button.** The button's value is `v1:<nonce>:<hmac>`, signed with
   a key derived from the signing secret, so no second secret is needed.
6. **The nonce.** Single use, with an expiry, held in memory exactly like
   the Telegram buttons' (its own store; a restart makes old buttons
   answer "expired"; with `ha` on it is kept in Postgres instead, shared
   by all replicas). A double click, or the same signed request replayed
   within the five minutes, finds it used (except for the
   [verdict buttons](#verdict-buttons)).

Refusals at steps 3 to 6 are answered with an ephemeral message only the
presser sees, audited as `slack.action_denied`, and counted. A carried-out
action is audited as `slack.ack` / `slack.escalate` / `slack.silence` with
actor `slack:<user id> (<username>)` and target `channel=<id>
message=<ts>`; an escalation also writes the usual `escalation.trigger`
entry (reason `slack button by user <id>`), and a silence's `createdBy` is
`victoria-gateway (slack user <id>)`.

Slack wants an answer within 3 seconds, so the gateway answers every valid
request with an empty 200 straight away and does the work in the
background (a shutdown waits for it like an analysis). It then posts to
the press's `response_url`: the original message comes back with a line
saying who did what (localized like the Telegram reply) above the
remaining buttons, and without the button that was used; once none are
left, the buttons row goes. When the action was refused for a reason that
can pass (`escalation.max_per_hour` used up, Alertmanager failing), the
button stays and only the presser is told why. The escalation result
arrives as a new message, as on Telegram. `response_url` posts only go to
`https://hooks.slack.com/`.

Telegram and Slack buttons for the same alert are separate: acknowledging
in one does not mark the other used. Escalation is still bounded by
`escalation.max_per_hour` across both, and a second silence on the same
alert is harmless (both expire). Two people pressing different buttons on
the same message at the same moment can each see the other's button come
back in their update (each update is built from the message as Slack sent
it with the press); pressing a used button again only gets "already
handled".

### Verdict buttons

Notifications on Telegram and Slack also carry **✅ 判對** and **❌ 判錯**
(labels follow `summary_language`). A press records the same
[verdict](incidents-ui.md#was-it-right-verdicts-and-quality) the web
pages do, so it shows up on `/pending/{id}`, `/quality` and `/metrics`.

They appear only when there is something to mark: the analysis was
captured (RAG on and the capture succeeded), it didn't fail, and the
`incident_judgments` table exists (re-run `pkg/rag/schema.sql` when
upgrading). Otherwise the notification is as before. The follow-up
message from "escalate now" has no buttons; the verdict is about the
first analysis, the one the gateway chose by itself.

A press goes through the same checks as the other buttons (chat or
channel, user allowlist, signature, nonce), with one difference: the
nonce is **not** used up, so the verdict can be changed.

- Pressing the verdict already recorded changes nothing: only the presser
  is told, and nothing is posted to the chat.
- Pressing the other one changes it. Telegram gets a reply saying who
  marked what; on Slack the message's verdict line is replaced.
- Every press is audited (`telegram.judge_correct` / `judge_wrong`, or
  `slack.`, with `result=ok` / `unchanged` / `error` / `no_target`), and a
  change also writes `judgment.set`, as the web page does. The verdict is
  attributed to `telegram:<user id>` or `slack:<user id>`.

The buttons expire after `button_ttl_sec` like the rest; after that, use
the web page. Because they can be pressed again, a signed Slack request
replayed within its five-minute window, or a Telegram press delivered
again after an `ha` leader change, would be applied a second time and could
undo a change made in between.

**What is and is not verified:** everything above is tested against fake
Slack servers on loopback (`httptest`): correctly signed `block_actions`
payloads built in the shape Slack's reference documents, with the
message's blocks echoed back; bad, missing and stale signatures; a
tampered body; an unauthorized user and channel; a double click; a slow
Alertmanager (the HTTP answer doesn't wait); the exact JSON sent to
`chat.postMessage` and to `response_url`. The signature check is also
tested against the worked example in Slack's request-verification guide.
**It has not been run against a real Slack workspace**, so try it with a
test channel first.
