// quality.go answers "is the gateway judging right": a person marks an
// analysis correct or wrong on /pending/{id} or /incidents/{id}, and
// GET /quality adds the verdicts up. A missed escalation is an analysis
// the gateway kept local that a person then marked wrong.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/audit"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

// judgmentStore is the part of the store verdicts need. A narrow
// interface for the same reason as pendingGrouper.
type judgmentStore interface {
	RecordAnalysis(ctx context.Context, id int64, escalated bool) error
	RecordButtonEscalation(ctx context.Context, id int64) error
	SetVerdict(ctx context.Context, id int64, verdict, by string) error
	GetJudgment(ctx context.Context, id int64) (rag.Judgment, error)
	QualityCounts(ctx context.Context, since time.Time) (rag.QualityCounts, error)
	WrongAnalyses(ctx context.Context, since time.Time, limit int) ([]rag.WrongAnalysis, error)
}

// enableJudgments turns verdicts on when the table exists. Like the
// dup_of probe: a binary upgraded without re-running schema.sql keeps
// working and says how to turn this on.
func (h *handler) enableJudgments(store *rag.PGStore) {
	has, err := store.HasJudgments(context.Background())
	switch {
	case err != nil:
		log.Printf("quality: could not check for the incident_judgments table, verdicts stay off: %v", err)
	case !has:
		log.Printf("quality: table incident_judgments does not exist — marking analyses right or wrong is off. Re-run pkg/rag/schema.sql and restart to enable it.")
	default:
		h.judgments = store
		h.metrics.SetJudgmentSource(func() ([]metrics.JudgmentSample, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			q, err := store.QualityCounts(ctx, time.Time{})
			if err != nil {
				log.Printf("quality: metrics: %v", err)
				return nil, err
			}
			return judgmentSamples(q), nil
		})
	}
}

func judgmentSamples(q rag.QualityCounts) []metrics.JudgmentSample {
	var out []metrics.JudgmentSample
	for _, g := range []struct {
		scope string
		t     rag.Tally
	}{{"local", q.Local}, {"escalated", q.Escalated}, {"unknown", q.Unknown}} {
		out = append(out,
			metrics.JudgmentSample{Scope: g.scope, Verdict: "correct", Count: g.t.Correct},
			metrics.JudgmentSample{Scope: g.scope, Verdict: "wrong", Count: g.t.Wrong},
			metrics.JudgmentSample{Scope: g.scope, Verdict: "unlabeled", Count: g.t.Unlabeled})
	}
	return out
}

// recordAnalysis is captureIncident's note of how the analysis was made.
// Best-effort, like the capture itself.
func (h *handler) recordAnalysis(id int64, escalated bool) {
	if h.judgments == nil {
		return
	}
	if err := h.judgments.RecordAnalysis(context.Background(), id, escalated); err != nil {
		log.Printf("quality: record analysis for id=%d: %v", id, err)
	}
}

// recordButtonEscalation notes that a person sent this incident to the cloud
// with the "escalate now" button. The verdict stays about the automatic
// analysis; this only keeps it out of the missed escalations.
func (h *handler) recordButtonEscalation(id int64) {
	if h.judgments == nil || id == 0 {
		return
	}
	if err := h.judgments.RecordButtonEscalation(context.Background(), id); err != nil {
		log.Printf("quality: record button escalation for id=%d: %v", id, err)
	}
}

// verdictView is what the detail pages need to show the verdict buttons.
type verdictView struct {
	Enabled bool
	ID      int64
	Back    string
	Verdict string
	By      string
}

func (h *handler) verdictView(r *http.Request, id int64, back string) verdictView {
	v := verdictView{ID: id, Back: back}
	if h.judgments == nil {
		return v
	}
	j, err := h.judgments.GetJudgment(r.Context(), id)
	if err != nil {
		log.Printf("quality: get %d: %v", id, err)
		return v
	}
	v.Enabled, v.Verdict, v.By = true, j.Verdict, j.By
	return v
}

const verdictSection = `
{{with .V}}{{if .Enabled}}
<h1>這次判得對嗎</h1>
{{if eq .Verdict "correct"}}<p>目前標記：✅ 判對（{{.By}}）</p>{{else if eq .Verdict "wrong"}}<p>目前標記：❌ 判錯（{{.By}}）</p>{{else}}<p class="muted">還沒有人標記。</p>{{end}}
<form class="verdict" method="post" action="/judgment/{{.ID}}">
  <input type="hidden" name="back" value="{{.Back}}">
  <button type="submit" name="verdict" value="correct">✅ 判對</button>
  <button type="submit" name="verdict" value="wrong">❌ 判錯</button>
  {{if .Verdict}}<button type="submit" name="verdict" value="">清除標記</button>{{end}}
</form>
<p class="muted"><a href="/quality">判斷成績 →</a></p>
{{end}}{{end}}`

const verdictCSS = `
form.verdict button { background:#2a2e37; border:1px solid #3a3f4c; color:#d7dae0; padding:.45rem 1rem; margin-right:.5rem; border-radius:4px; cursor:pointer; font-size:.95rem; }
`

// handleJudgment serves POST /judgment/{id}.
func (h *handler) handleJudgment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/judgment/"), 10, 64)
	if err != nil || id < 1 || h.judgments == nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	verdict := r.PostFormValue("verdict")
	switch verdict {
	case rag.VerdictNone, rag.VerdictCorrect, rag.VerdictWrong:
	default:
		http.Error(w, "verdict must be correct, wrong or empty", http.StatusBadRequest)
		return
	}
	actor := h.actor(r, h.webUIAuth != nil)
	switch err := h.judgments.SetVerdict(r.Context(), id, verdict, actor); {
	case errors.Is(err, rag.ErrNotFound):
		http.NotFound(w, r)
		return
	case err != nil:
		log.Printf("quality: set verdict %d: %v", id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.recordAudit(r.Context(), audit.Entry{
		Actor:  actor,
		Action: "judgment.set",
		Target: fmt.Sprintf("id=%d", id),
		Detail: "verdict=" + verdict,
	})
	back := "/pending/"
	if r.PostFormValue("back") == "incidents" {
		back = "/incidents/"
	} else if h.rag != nil {
		// /pending/{id} of a confirmed record says someone else confirmed it,
		// which is wrong for the person who just marked their own.
		if _, err := h.rag.GetPending(r.Context(), id); errors.Is(err, rag.ErrNotFound) {
			back = "/incidents/"
		}
	}
	http.Redirect(w, r, back+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

var qualityTmpl = newPageTemplates("quality", `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>victoria-gateway quality</title><style>`+incidentsBaseCSS+`</style></head>
<body>
<h1>📊 判斷成績</h1>
<p class="muted"><a href="/quality?days=7">7 天</a> · <a href="/quality?days=30">30 天</a> · <a href="/quality?days=90">90 天</a> · <a href="/quality?days=0">全部</a></p>
<table>
<tr><th>分組</th><th>分析筆數</th><th>已標記</th><th>判對</th><th>判錯</th><th>準確率</th></tr>
{{range .Rows}}<tr>
<td>{{if eq .Key "local"}}本地回答{{else if eq .Key "escalated"}}升級雲端{{else if eq .Key "unknown"}}未記錄{{else}}合計{{end}}</td>
<td>{{.Total}}</td><td>{{.Labeled}}</td><td>{{.Correct}}</td><td>{{.Wrong}}</td><td>{{.Accuracy}}</td>
</tr>{{end}}
</table>
<h1>漏升級</h1>
<p>{{.Missed}} / {{.LocalLabeled}} · {{.MissRate}}</p>
<p class="muted">漏升級＝閘道只用本地模型回答（沒有升級雲端，也沒有人按「立即升級」），而有人標記判錯。漏升級率＝漏升級 ÷ 本地回答中已標記的筆數。<br>
只計已標記的紀錄；如果只挑有問題的標，準確率會偏低。</p>
<h1>判錯的紀錄</h1>
{{if .Wrong}}<table>
<tr><th>ID</th><th>告警</th><th>主機</th><th>發生時間</th></tr>
{{range .Wrong}}<tr><td><a href="/{{if eq .Status "confirmed"}}incidents{{else}}pending{{end}}/{{.ID}}">{{.ID}}</a></td><td>{{.AlertName}}</td><td>{{.Host}}</td><td class="k">{{.CreatedAt.Format "2006-01-02 15:04"}}</td></tr>{{end}}
</table>{{else}}<p class="muted">沒有判錯的紀錄。</p>{{end}}
<p class="muted">victoria-gateway · <a href="/pending">待確認事件 →</a></p>
</body></html>`)

type qualityRow struct {
	Key string
	rag.Tally
	Accuracy string
}

// percent renders part/whole, or a dash when there is nothing to divide by.
func percent(part, whole int) string {
	if whole == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(part)/float64(whole))
}

// handleQuality serves GET /quality?days=N (default 30, 0 for all).
func (h *handler) handleQuality(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.judgments == nil {
		http.NotFound(w, r)
		return
	}
	days := 30
	if s := r.URL.Query().Get("days"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n > 36500 {
			http.Error(w, "days must be between 0 and 36500", http.StatusBadRequest)
			return
		}
		days = n
	}
	var since time.Time
	if days > 0 {
		since = time.Now().AddDate(0, 0, -days)
	}
	q, err := h.judgments.QualityCounts(r.Context(), since)
	if err != nil {
		log.Printf("quality: counts: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	wrong, err := h.judgments.WrongAnalyses(r.Context(), since, 50)
	if err != nil {
		log.Printf("quality: wrong list: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rows := []qualityRow{{Key: "local", Tally: q.Local}, {Key: "escalated", Tally: q.Escalated}}
	if q.Unknown.Total() > 0 {
		rows = append(rows, qualityRow{Key: "unknown", Tally: q.Unknown})
	}
	rows = append(rows, qualityRow{Key: "all", Tally: q.All()})
	for i := range rows {
		rows[i].Accuracy = percent(rows[i].Correct, rows[i].Labeled())
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	page := struct {
		Rows                 []qualityRow
		Missed, LocalLabeled int
		MissRate             string
		Wrong                []rag.WrongAnalysis
	}{rows, q.Local.Wrong - q.LocalWrongPressed, q.Local.Labeled(), percent(q.Local.Wrong-q.LocalWrongPressed, q.Local.Labeled()), wrong}
	if err := qualityTmpl.For(h.summaryLanguage()).Execute(w, page); err != nil {
		log.Printf("quality: render: %v", err)
	}
}
