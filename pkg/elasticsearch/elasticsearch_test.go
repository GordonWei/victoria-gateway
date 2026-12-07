package elasticsearch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
)

var (
	t0 = time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	t1 = t0.Add(10 * time.Minute)
)

func filtersOf(t *testing.T, q map[string]any) string {
	t.Helper()
	b, err := json.Marshal(q["query"])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestQuery_PerIdentity(t *testing.T) {
	c := NewClient(ClientConfig{Endpoint: "http://es:9200", Index: "logs-*"})
	rng := `{"range":{"@timestamp":{"format":"strict_date_optional_time","gte":"2026-12-07T01:00:00Z","lte":"2026-12-07T01:10:00Z"}}}`
	cases := []struct {
		id   aiops.LogIdentity
		want string
	}{
		{aiops.LogIdentity{Host: "web-01"}, rng + `,{"match_phrase":{"host.name":"web-01"}}`},
		{aiops.LogIdentity{Host: "web-01", Container: "nginx"}, rng + `,{"match_phrase":{"host.name":"web-01"}},{"match_phrase":{"container.name":"nginx"}}`},
		{aiops.LogIdentity{Namespace: "shop", Pod: "api-7d9-x"}, rng + `,{"match_phrase":{"kubernetes.pod.name":"api-7d9-x"}},{"match_phrase":{"kubernetes.namespace":"shop"}}`},
		{aiops.LogIdentity{Namespace: "shop", Deployment: "api"}, rng + `,{"bool":{"minimum_should_match":1,"should":[{"prefix":{"kubernetes.pod.name":"api-"}},{"prefix":{"kubernetes.pod.name.keyword":"api-"}}]}},{"match_phrase":{"kubernetes.namespace":"shop"}}`},
		{aiops.LogIdentity{Namespace: "shop", StatefulSet: "db"}, rng + `,{"bool":{"minimum_should_match":1,"should":[{"prefix":{"kubernetes.pod.name":"db-"}},{"prefix":{"kubernetes.pod.name.keyword":"db-"}}]}},{"match_phrase":{"kubernetes.namespace":"shop"}}`},
		{aiops.LogIdentity{Namespace: "shop"}, rng + `,{"match_phrase":{"kubernetes.namespace":"shop"}}`},
	}
	for _, tc := range cases {
		q, ok := c.Query(tc.id, t0, t1, 50)
		if !ok {
			t.Fatalf("%+v: not searchable", tc.id)
		}
		if got := filtersOf(t, q); got != `{"bool":{"filter":[`+tc.want+`]}}` {
			t.Errorf("%+v:\n got %s\nwant %s", tc.id, got, `{"bool":{"filter":[`+tc.want+`]}}`)
		}
		if q["size"] != 50 {
			t.Errorf("size = %v", q["size"])
		}
	}
	if _, ok := c.Query(aiops.LogIdentity{}, t0, t1, 0); ok {
		t.Error("an empty identity should not search the whole index")
	}
}

func TestQuery_CustomFieldsAndLabelValuesStayLiteral(t *testing.T) {
	c := NewClient(ClientConfig{Endpoint: "http://es:9200", Index: "x", Fields: Fields{Timestamp: "ts", Host: "hostname"}})
	q, _ := c.Query(aiops.LogIdentity{Host: `web" OR *:*`}, t0, t1, 0)
	got := filtersOf(t, q)
	if !strings.Contains(got, `"ts":{`) || !strings.Contains(got, `{"match_phrase":{"hostname":"web\" OR *:*"}}`) {
		t.Errorf("query = %s", got)
	}
	if q["size"] != 100 {
		t.Errorf("default size = %v", q["size"])
	}
}

type fakeES struct {
	status   int
	body     string
	gotPath  string
	gotAuth  string
	gotQuery map[string]any
}

func (f *fakeES) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.gotPath = r.URL.RequestURI()
		f.gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		f.gotQuery = nil
		_ = json.Unmarshal(b, &f.gotQuery)
		if r.URL.Path == "/" {
			_, _ = w.Write([]byte(`{"version":{"distribution":"opensearch","number":"2.19.1"}}`))
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		_, _ = w.Write([]byte(f.body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestQueryRange_ParsesNestedFlatAndFieldlessDocs(t *testing.T) {
	f := &fakeES{body: `{"took":3,"timed_out":false,"_shards":{"total":2,"failed":0},"hits":{"hits":[
		{"_source":{"@timestamp":"2026-12-07T01:00:09.5Z","message":"newest line","host":{"name":"web-01"}}},
		{"_source":{"@timestamp":"2026-12-07T01:00:05Z","log":{"level":"error"},"event":"no message field"}},
		{"_source":{"@timestamp":"2026-12-07T01:00:01Z","message":["multi","part"]}},
		{"_source":{}}
	]}}`}
	srv := f.server(t)
	c := NewClient(ClientConfig{Endpoint: srv.URL + "/", Index: "logs-*,filebeat-*", Username: "vg", Password: "pw"})
	got, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "web-01"}, t0, t1, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("entries = %+v", got)
	}
	if got[0].Line != "multi part" || got[2].Line != "newest line" || !got[2].Timestamp.Equal(t0.Add(9500*time.Millisecond)) {
		t.Errorf("not in time order or misparsed: %+v", got)
	}
	if !strings.Contains(got[1].Line, `"event":"no message field"`) {
		t.Errorf("a document without a message should be shown as JSON, got %q", got[1].Line)
	}
	if f.gotPath != "/logs-*,filebeat-*/_search?ignore_unavailable=true&allow_no_indices=true" {
		t.Errorf("path = %s", f.gotPath)
	}
	if f.gotAuth != "Basic dmc6cHc=" {
		t.Errorf("auth = %q", f.gotAuth)
	}
	if f.gotQuery["size"] != float64(3) {
		t.Errorf("query sent = %v", f.gotQuery)
	}
}

func TestQueryRange_APIKeyAndFlatFields(t *testing.T) {
	f := &fakeES{body: `{"_shards":{"total":1,"failed":0},"hits":{"hits":[{"_source":{"ts":"2026-12-07T01:00:00Z","msg.text":"flat"}}]}}`}
	srv := f.server(t)
	c := NewClient(ClientConfig{Endpoint: srv.URL, Index: "a", APIKey: "aWQ6a2V5", Fields: Fields{Timestamp: "ts", Message: "msg.text"}})
	got, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "h"}, t0, t1, 0)
	if err != nil || len(got) != 1 || got[0].Line != "flat" || !got[0].Timestamp.Equal(t0) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if f.gotAuth != "ApiKey aWQ6a2V5" {
		t.Errorf("auth = %q", f.gotAuth)
	}
}

func TestQueryRange_Errors(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"auth", `{"error":"unauthorized"}`, "HTTP 401", 401},
		{"all shards failed", `{"_shards":{"total":2,"failed":2,"failures":[{"reason":{"type":"query_shard_exception","reason":"failed to create query"}}]},"hits":{"hits":[]}}`, "every shard failed", 0},
		{"garbage", `<html>`, "decode", 0},
	} {
		f := &fakeES{status: tc.status, body: tc.body}
		srv := f.server(t)
		c := NewClient(ClientConfig{Endpoint: srv.URL, Index: "a"})
		_, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "h"}, t0, t1, 0)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestQueryRange_SomeShardsFailedStillReturnsHits(t *testing.T) {
	f := &fakeES{body: `{"_shards":{"total":2,"failed":1},"hits":{"hits":[{"_source":{"message":"ok"}}]}}`}
	c := NewClient(ClientConfig{Endpoint: f.server(t).URL, Index: "a"})
	got, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "h"}, t0, t1, 0)
	if err != nil || len(got) != 1 {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestQueryRange_EmptyIdentitySendsNothing(t *testing.T) {
	f := &fakeES{body: `{}`}
	c := NewClient(ClientConfig{Endpoint: f.server(t).URL, Index: "a"})
	got, err := c.QueryRange(context.Background(), aiops.LogIdentity{}, t0, t1, 0)
	if err != nil || got != nil || f.gotPath != "" {
		t.Errorf("got %v, %v, request %q", got, err, f.gotPath)
	}
}

func TestPing(t *testing.T) {
	f := &fakeES{body: `{"_shards":{"total":1,"failed":0},"hits":{"hits":[]}}`}
	c := NewClient(ClientConfig{Endpoint: f.server(t).URL, Index: "logs-*"})
	desc, err := c.Ping(context.Background())
	if err != nil || desc != "OpenSearch 2.19.1, searched logs-*" {
		t.Errorf("Ping = %q, %v", desc, err)
	}
	bad := &fakeES{status: 403, body: `{"error":"no permissions for [indices:data/read/search]"}`}
	c = NewClient(ClientConfig{Endpoint: bad.server(t).URL, Index: "logs-*"})
	if _, err := c.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("Ping without search permission = %v", err)
	}
}

func TestBadCAFile(t *testing.T) {
	c := NewClient(ClientConfig{Endpoint: "https://es:9200", Index: "a", CAFile: "/nonexistent/ca.pem"})
	if _, err := c.QueryRange(context.Background(), aiops.LogIdentity{Host: "h"}, t0, t1, 0); err == nil {
		t.Error("unreadable ca_file not reported")
	}
}

func TestLookup(t *testing.T) {
	src := map[string]any{"a": map[string]any{"b.c": "mixed", "x": map[string]any{"y": "deep"}}, "k.l": "flat"}
	for path, want := range map[string]any{"a.b.c": "mixed", "a.x.y": "deep", "k.l": "flat", "a.q": nil} {
		if got := lookup(src, path); got != want {
			t.Errorf("lookup(%q) = %v, want %v", path, got, want)
		}
	}
}
