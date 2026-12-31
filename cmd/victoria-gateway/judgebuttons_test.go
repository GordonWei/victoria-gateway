package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/rag"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// Verdict buttons, against the same fake Bot API and fake Slack as the
// other button tests.

type failingJudgments struct{ *fakeJudgments }

func (failingJudgments) SetVerdict(context.Context, int64, string, string) error {
	return errors.New("database down")
}

func TestJudgeButtons_OnlyWithTableAndRecord(t *testing.T) {
	r := newTGRig(t, 5)
	res := r.localResult(t, "http://127.0.0.1:0")
	res.pendingID = 5
	if got := r.h.telegramButtons(res, tgLabels); len(got) != 3 {
		t.Fatalf("without the judgments table: %+v", got)
	}
	r.h.judgments = newFakeJudgments()
	got := r.h.telegramButtons(res, tgLabels)
	if len(got) != 5 || got[0].Row != 0 || got[2].Row != 0 || got[3].Row != 1 || got[4].Row != 1 {
		t.Fatalf("with the table: %+v", got)
	}
	for _, a := range got {
		if len(a.Data) > 64 {
			t.Errorf("callback data %d bytes > 64", len(a.Data))
		}
	}
	res.pendingID = 0
	if got := r.h.telegramButtons(res, tgLabels); len(got) != 3 {
		t.Fatalf("nothing captured: %+v", got)
	}
	if got := r.h.telegramButtons(alertResult{Error: "boom", pendingID: 5}, tgLabels); len(got) != 2 {
		t.Fatalf("failed analysis: %+v", got)
	}
}

func TestJudgeButtons_TelegramPresses(t *testing.T) {
	r := newTGRig(t, 5)
	f := newFakeJudgments()
	r.h.judgments = f
	res := r.localResult(t, "http://127.0.0.1:0")
	res.pendingID = 5
	buttons := r.h.telegramButtons(res, tgLabels)
	right, wrong := buttonData(t, buttons, "✅ 判對"), buttonData(t, buttons, "❌")
	press := func(user, chat int64, data string) {
		r.h.tgActions.proc.Handle(context.Background(), tgactions.CallbackQuery{
			ID: "cq", From: tgactions.User{ID: user, Username: "oncall"},
			Message: &tgactions.Message{MessageID: 7, Chat: tgactions.Chat{ID: chat}}, Data: data,
		})
	}

	press(999, tgTestChat, wrong)
	press(tgTestUser, -5, wrong)
	if len(f.verdicts) != 0 {
		t.Fatalf("a refused press recorded a verdict: %v", f.verdicts)
	}
	press(tgTestUser, tgTestChat, right)
	press(tgTestUser, tgTestChat, right) // same again: no change, no second reply
	press(tgTestUser, tgTestChat, wrong) // changed
	press(tgTestUser, tgTestChat, right) // and back

	if f.verdicts[5] != rag.VerdictCorrect {
		t.Fatalf("verdict = %q", f.verdicts[5])
	}
	answers, replies := r.tg.snapshot()
	if len(answers) != 6 || answers[2] != "已記錄。" || answers[3] != "已經標記為判對。" || answers[4] != "已記錄。" {
		t.Fatalf("answers = %q", answers)
	}
	if len(replies) != 3 || !strings.Contains(replies[1], "判錯") {
		t.Fatalf("replies = %q", replies)
	}
	actions := strings.Join(r.audit.actions(), ",")
	want := "telegram.action_denied,telegram.action_denied," +
		"judgment.set,telegram.judge_correct,telegram.judge_correct," +
		"judgment.set,telegram.judge_wrong,judgment.set,telegram.judge_correct"
	if actions != want {
		t.Fatalf("audit = %s", actions)
	}

	r.h.judgments = failingJudgments{f}
	press(tgTestUser, tgTestChat, wrong)
	r.h.judgments = f
	press(tgTestUser, tgTestChat, wrong) // the button survived the failure
	if f.verdicts[5] != rag.VerdictWrong {
		t.Fatalf("after a failure: %q", f.verdicts[5])
	}
}

func TestJudgeButtons_SlackPresses(t *testing.T) {
	r := newSlackRig(t, 5)
	f := newFakeJudgments()
	r.h.judgments = f
	base := r.slack.srv.URL
	res := r.localResult()
	res.pendingID = 5
	r.h.notifyResult(res, tgLabels)
	posts, _ := r.slack.snapshot()
	msg := decodePost(t, posts[0])
	right, wrong := buttonValue(t, msg, "✅ 判對"), buttonValue(t, msg, "❌")

	// apply presses value on msg and returns Slack's view afterwards.
	apply := func(user, value string) (body map[string]any, raw string) {
		r.press(t, pressBody(t, msg, user, slackTestChannel, value, "/actions/j", base))
		_, responses := r.slack.snapshot()
		raw = responses[len(responses)-1]
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}
		if body["replace_original"] == true {
			b, _ := json.Marshal(body["blocks"])
			msg.Blocks = nil
			if err := json.Unmarshal(b, &msg.Blocks); err != nil {
				t.Fatal(err)
			}
		}
		return body, raw
	}

	if body, _ := apply("U0STRANGER", wrong); body["response_type"] != "ephemeral" || len(f.verdicts) != 0 {
		t.Fatalf("stranger: %v %v", body, f.verdicts)
	}
	if _, raw := apply(slackTestUser, right); f.verdicts[5] != rag.VerdictCorrect || !strings.Contains(raw, "標記為判對") {
		t.Fatalf("right: %s", raw)
	}
	if body, _ := apply(slackTestUser, right); body["response_type"] != "ephemeral" || body["text"] != "已經標記為判對。" {
		t.Fatalf("repeat: %v", body)
	}
	_, raw := apply(slackTestUser, wrong)
	if f.verdicts[5] != rag.VerdictWrong || !strings.Contains(raw, "標記為判錯") || strings.Contains(raw, "標記為判對") {
		t.Fatalf("change: %s", raw)
	}
	// Both verdict buttons are still there, and ack still works beside them.
	buttonValue(t, msg, "✅ 判對")
	buttonValue(t, msg, "❌")
	_, raw = apply(slackTestUser, buttonValue(t, msg, "✅ 確認"))
	if !strings.Contains(raw, "標記為判錯") || !strings.Contains(raw, "已確認處理") {
		t.Fatalf("ack after verdict: %s", raw)
	}
}

func TestJudgeButtons_PayloadSurvivesHACodec(t *testing.T) {
	h := &handler{}
	codec := h.actionPayloadCodec()
	data, err := codec.Encode(&actionPayload{alertName: "a", host: "h", incidentID: 9})
	if err != nil {
		t.Fatal(err)
	}
	p, err := codec.Decode(data)
	if err != nil || p.(*actionPayload).incidentID != 9 {
		t.Fatalf("decoded %+v, %v", p, err)
	}
}
