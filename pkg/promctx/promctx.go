// Package promctx fetches the numbers behind a Prometheus alert so the
// models analyzing it see the metric, not just the logs.
//
// Alertmanager forwards each alert's generatorURL, which for a
// Prometheus rule is a /graph link carrying the rule's expression in
// g0.expr. ExprFromGeneratorURL pulls that expression out, Client runs it
// over a window around the alert, and Summarize boils the series down to
// a few lines (min, max, latest, direction) — never the raw points, which
// would crowd the logs out of the prompt.
//
// Grafana-managed alerts don't fit: their generatorURL points at the
// Grafana rule page and carries no expression, and Grafana already sends
// the evaluated values with the alert (see pkg/alertsource). Those are
// reported as not applicable here; the caller uses the values instead.
package promctx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrNoExpr means the alert carries no Prometheus expression to query —
// not an error worth logging loudly, just "nothing to attach".
var ErrNoExpr = errors.New("alert has no Prometheus expression in generatorURL")

// ExprFromGeneratorURL returns the PromQL expression a Prometheus
// generatorURL (…/graph?g0.expr=…) carries.
func ExprFromGeneratorURL(raw string) (string, error) {
	if raw == "" {
		return "", ErrNoExpr
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", ErrNoExpr
	}
	if !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/graph") && !strings.HasSuffix(u.Path, "/query") {
		return "", ErrNoExpr
	}
	expr := strings.TrimSpace(u.Query().Get("g0.expr"))
	if expr == "" {
		return "", ErrNoExpr
	}
	return expr, nil
}

// Client queries one Prometheus-compatible HTTP API (Prometheus, Thanos,
// VictoriaMetrics, Mimir all speak /api/v1/query_range).
type Client struct {
	Endpoint string // e.g. http://prometheus:9090
	HTTP     *http.Client
	// Username/Password, when set, are sent as Basic Auth.
	Username, Password string
	// MaxPoints bounds the points per series asked for (the step is
	// derived from the window); 0 means 60.
	MaxPoints int
}

// Sample is one point of a series.
type Sample struct {
	T time.Time
	V float64
}

// Series is one labeled series from a range query.
type Series struct {
	Labels map[string]string
	Points []Sample
}

// QueryRange runs expr from start to end.
func (c *Client) QueryRange(ctx context.Context, expr string, start, end time.Time) ([]Series, error) {
	if !end.After(start) {
		return nil, fmt.Errorf("promctx: empty window")
	}
	points := c.MaxPoints
	if points <= 0 {
		points = 60
	}
	step := end.Sub(start) / time.Duration(points)
	if step < 15*time.Second {
		step = 15 * time.Second
	}
	q := url.Values{}
	q.Set("query", expr)
	q.Set("start", strconv.FormatInt(start.Unix(), 10))
	q.Set("end", strconv.FormatInt(end.Unix(), 10))
	q.Set("step", strconv.Itoa(int(step.Seconds())))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.Endpoint, "/")+"/api/v1/query_range?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if c.Username != "" || c.Password != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("promctx: query_range: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("promctx: read: %w", err)
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("promctx: HTTP %d, unreadable body", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || out.Status != "success" {
		return nil, fmt.Errorf("promctx: HTTP %d: %s", resp.StatusCode, out.Error)
	}
	if out.Data.ResultType != "matrix" {
		return nil, fmt.Errorf("promctx: result type %q, want matrix", out.Data.ResultType)
	}
	series := make([]Series, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		s := Series{Labels: r.Metric}
		for _, v := range r.Values {
			ts, ok1 := v[0].(float64)
			str, ok2 := v[1].(string)
			if !ok1 || !ok2 {
				continue
			}
			f, err := strconv.ParseFloat(str, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			s.Points = append(s.Points, Sample{T: time.Unix(int64(ts), 0), V: f})
		}
		if len(s.Points) > 0 {
			series = append(series, s)
		}
	}
	return series, nil
}

// Summarize renders series as short text for a model prompt: one line
// per series with min, max, latest and direction, at most maxSeries
// series (the ones with the largest latest value first — usually the
// ones that tripped the alert) and at most maxChars characters.
func Summarize(expr string, start, end time.Time, series []Series, maxSeries, maxChars int) string {
	return SummarizeWithBaseline(expr, start, end, series, nil, maxSeries, maxChars)
}

// Baseline is the same expression over the same-length window one
// offset earlier (e.g. a week), so a model can tell a recurring peak
// from something new.
type Baseline struct {
	Label  string // how the offset is shown, e.g. "1w"
	Series []Series
}

// SummarizeWithBaseline is Summarize plus, under each series, the same
// series' min, max and value at the matching point one offset earlier,
// matched by identical labels. A nil baseline gives exactly Summarize's
// output.
func SummarizeWithBaseline(expr string, start, end time.Time, series []Series, base *Baseline, maxSeries, maxChars int) string {
	if maxSeries <= 0 {
		maxSeries = 5
	}
	if maxChars <= 0 {
		maxChars = 1200
	}
	var b strings.Builder
	fmt.Fprintf(&b, "PromQL: %s\nwindow: %s to %s (UTC)\n", expr, start.UTC().Format("01-02 15:04"), end.UTC().Format("01-02 15:04"))
	if len(series) == 0 {
		b.WriteString("no data in this window\n")
		return clip(b.String(), maxChars)
	}
	sorted := append([]Series(nil), series...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return last(sorted[i]) > last(sorted[j])
	})
	shown := sorted
	if len(shown) > maxSeries {
		shown = shown[:maxSeries]
	}
	for _, s := range shown {
		lo, hi := s.Points[0].V, s.Points[0].V
		for _, p := range s.Points {
			lo = math.Min(lo, p.V)
			hi = math.Max(hi, p.V)
		}
		first, latest := s.Points[0].V, last(s)
		fmt.Fprintf(&b, "%s: min %s, max %s, latest %s, %s\n", labelText(s.Labels), num(lo), num(hi), num(latest), trend(first, latest, lo, hi))
		if base != nil {
			b.WriteString(baselineLine(base, s.Labels, latest))
		}
	}
	if n := len(sorted) - len(shown); n > 0 {
		fmt.Fprintf(&b, "(%d more series not shown)\n", n)
	}
	return clip(b.String(), maxChars)
}

func last(s Series) float64 { return s.Points[len(s.Points)-1].V }

// baselineLine describes the series with exactly these labels in the
// baseline window, or says there was none.
func baselineLine(base *Baseline, labels map[string]string, latest float64) string {
	var match *Series
	for i := range base.Series {
		if sameLabels(base.Series[i].Labels, labels) {
			match = &base.Series[i]
			break
		}
	}
	if match == nil {
		return fmt.Sprintf("  %s earlier, same window: no data for this series\n", base.Label)
	}
	lo, hi := match.Points[0].V, match.Points[0].V
	for _, p := range match.Points {
		lo = math.Min(lo, p.V)
		hi = math.Max(hi, p.V)
	}
	then := last(*match)
	return fmt.Sprintf("  %s earlier, same window: min %s, max %s, at the same point %s; %s\n", base.Label, num(lo), num(hi), num(then), compare(latest, then, hi))
}

// compare says how the latest value relates to a week ago, in words a
// model can't misread as a trend over the window.
func compare(now, then, thenMax float64) string {
	switch {
	case then != 0 && math.Abs(now-then) <= math.Abs(then)*0.2:
		return "about the same as then (a recurring level)"
	case now > thenMax && thenMax > 0 && now >= thenMax*1.5:
		return fmt.Sprintf("now %sx the highest value then", ratioText(now/thenMax))
	case now > thenMax:
		return "now above anything in that window"
	}
	return "within the range seen then"
}

func ratioText(r float64) string {
	if r >= 10 {
		return strconv.FormatFloat(r, 'f', 0, 64)
	}
	return strconv.FormatFloat(r, 'f', 1, 64)
}

func sameLabels(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func trend(first, latest, lo, hi float64) string {
	span := hi - lo
	if span == 0 || math.Abs(latest-first) < span*0.1 {
		return "flat over the window"
	}
	if latest > first {
		return fmt.Sprintf("rising (from %s)", num(first))
	}
	return fmt.Sprintf("falling (from %s)", num(first))
}

func num(v float64) string {
	switch {
	case v == math.Trunc(v) && math.Abs(v) < 1e15:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case math.Abs(v) >= 1000:
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'g', 4, 64)
}

// labelText keeps the identifying labels short: __name__ and the usual
// noise (job is kept; it often names the service) are dropped, the rest
// sorted, at most four shown.
func labelText(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		if k == "__name__" || k == "prometheus" || k == "prometheus_replica" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		if n := l["__name__"]; n != "" {
			return n
		}
		return "{}"
	}
	more := ""
	if len(keys) > 4 {
		more = ",…"
		keys = keys[:4]
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%q", k, l[k])
	}
	return "{" + strings.Join(parts, ",") + more + "}"
}

func clip(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…(truncated)\n"
}
