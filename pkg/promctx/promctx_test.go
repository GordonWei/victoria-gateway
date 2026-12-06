package promctx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExprFromGeneratorURL(t *testing.T) {
	for raw, want := range map[string]string{
		"http://prometheus:9090/graph?g0.expr=up+%3D%3D+0&g0.tab=1":          "up == 0",
		"http://prom.example/prometheus/graph?g0.expr=rate(x%5B5m%5D)+%3E+1": "rate(x[5m]) > 1",
	} {
		got, err := ExprFromGeneratorURL(raw)
		if err != nil || got != want {
			t.Errorf("%s → %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", "https://play.grafana.org/alerting/1afz29v7z/edit", "http://prometheus:9090/graph", "::bad",
	} {
		if _, err := ExprFromGeneratorURL(raw); !errors.Is(err, ErrNoExpr) {
			t.Errorf("%q: err %v, want ErrNoExpr", raw, err)
		}
	}
}

func fakeProm(t *testing.T, body string, code int, seen *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.URL.String()
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

const matrix = `{"status":"success","data":{"resultType":"matrix","result":[
 {"metric":{"__name__":"node_load1","instance":"web-1","job":"node"},"values":[[1700000000,"1"],[1700000060,"2"],[1700000120,"9.5"]]},
 {"metric":{"instance":"web-2","job":"node"},"values":[[1700000000,"3"],[1700000060,"3"],[1700000120,"3.1"]]},
 {"metric":{"instance":"web-3"},"values":[[1700000000,"NaN"]]}]}}`

func TestQueryRangeAndSummarize(t *testing.T) {
	var seen string
	srv := fakeProm(t, matrix, 200, &seen)
	c := &Client{Endpoint: srv.URL + "/", MaxPoints: 10}
	start := time.Unix(1700000000, 0)
	end := start.Add(30 * time.Minute)
	series, err := c.QueryRange(context.Background(), "node_load1 > 4", start, end)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen, "/api/v1/query_range?") || !strings.Contains(seen, "step=180") {
		t.Errorf("request %s", seen)
	}
	if len(series) != 2 {
		t.Fatalf("got %d series (NaN-only one should be dropped)", len(series))
	}
	out := Summarize("node_load1 > 4", start, end, series, 1, 0)
	for _, want := range []string{"PromQL: node_load1 > 4", `{instance="web-1",job="node"}: min 1, max 9.5, latest 9.5, rising (from 1)`, "(1 more series not shown)"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "web-2") {
		t.Errorf("max_series 1 should show only the highest latest value:\n%s", out)
	}
	if out := Summarize("x", start, end, series, 5, 40); len([]rune(out)) > 40+len("…(truncated)\n") {
		t.Errorf("not clipped: %d runes", len([]rune(out)))
	}
	if out := Summarize("x", start, end, nil, 5, 0); !strings.Contains(out, "no data") {
		t.Errorf("empty: %s", out)
	}
}

func TestQueryRangeErrors(t *testing.T) {
	ctx := context.Background()
	start := time.Unix(1700000000, 0)
	for name, srv := range map[string]*httptest.Server{
		"bad expr": fakeProm(t, `{"status":"error","error":"parse error"}`, 400, nil),
		"html":     fakeProm(t, `<html>`, 502, nil),
		"vector":   fakeProm(t, `{"status":"success","data":{"resultType":"vector","result":[]}}`, 200, nil),
	} {
		if _, err := (&Client{Endpoint: srv.URL}).QueryRange(ctx, "up", start, start.Add(time.Hour)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := (&Client{Endpoint: "http://x"}).QueryRange(ctx, "up", start, start); err == nil {
		t.Error("empty window: want error")
	}
}

func TestSummarizeWithBaseline(t *testing.T) {
	start, end := time.Unix(1700000000, 0), time.Unix(1700001800, 0)
	pt := func(vs ...float64) []Sample {
		out := make([]Sample, len(vs))
		for i, v := range vs {
			out[i] = Sample{T: start.Add(time.Duration(i) * time.Minute), V: v}
		}
		return out
	}
	cur := []Series{
		{Labels: map[string]string{"instance": "a"}, Points: pt(1, 10)},
		{Labels: map[string]string{"instance": "b"}, Points: pt(5, 5.5)},
		{Labels: map[string]string{"instance": "c"}, Points: pt(2, 3)},
		{Labels: map[string]string{"instance": "d"}, Points: pt(1, 4.5)},
	}
	base := &Baseline{Label: "1w", Series: []Series{
		{Labels: map[string]string{"instance": "a"}, Points: pt(1, 2)},
		{Labels: map[string]string{"instance": "b"}, Points: pt(5, 5)},
		{Labels: map[string]string{"instance": "c"}, Points: pt(1, 6)},
		{Labels: map[string]string{"instance": "d"}, Points: pt(1, 3.5)},
	}}
	got := SummarizeWithBaseline("x", start, end, cur, base, 5, 0)
	for _, want := range []string{
		`{instance="a"}: min 1, max 10`,
		"1w earlier, same window: min 1, max 2, at the same point 2; now 5.0x the highest value then",
		"at the same point 5; about the same as then (a recurring level)",
		"at the same point 6; within the range seen then",
		"at the same point 3.5; now above anything in that window",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	missing := SummarizeWithBaseline("x", start, end, cur[:1], &Baseline{Label: "1d"}, 5, 0)
	if !strings.Contains(missing, "1d earlier, same window: no data for this series") {
		t.Errorf("no baseline series: %s", missing)
	}
	if SummarizeWithBaseline("x", start, end, cur, nil, 5, 0) != Summarize("x", start, end, cur, 5, 0) {
		t.Error("nil baseline must give exactly Summarize's output")
	}
}
