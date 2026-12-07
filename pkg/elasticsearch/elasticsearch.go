// Package elasticsearch implements pkg/aiops.LogSource against
// Elasticsearch or OpenSearch, for teams whose logs already go to an
// ELK / OpenSearch stack (Filebeat, Elastic Agent, Logstash, Fluent Bit,
// Data Prepper ...). Selected by config.LogSourceConfig.Type:
// "elasticsearch".
//
// One _search per alert: a bool filter on the time field plus exact
// matches on whichever identity fields the alert has, newest first,
// limited, then put back in time order. The default field names are the
// Elastic Common Schema ones Filebeat and Elastic Agent write
// (host.name, container.name, kubernetes.namespace, kubernetes.pod.name,
// message, @timestamp); every one can be renamed in the config for
// Logstash or Fluent Bit pipelines that use their own.
//
// Matching uses match_phrase, which is an exact match on a keyword field
// and a phrase match on a text field, so it works whether the index
// mapped host.name as keyword (ECS) or left it as dynamic text. A
// Deployment / StatefulSet alert matches pods whose name starts with
// "<name>-" (a prefix query, tried on the field and on its .keyword
// subfield, since only a keyword field can answer it).
//
// The query is plain JSON built with encoding/json, never by pasting the
// alert's label values into a query string, so a label can't change the
// query's meaning.
package elasticsearch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
)

// Fields names the document fields a query reads and filters on. Empty
// entries take the ECS default.
type Fields struct {
	Timestamp string
	Message   string
	Host      string
	Container string
	Namespace string
	Pod       string
}

func (f Fields) withDefaults() Fields {
	def := func(v, d string) string {
		if v == "" {
			return d
		}
		return v
	}
	return Fields{
		Timestamp: def(f.Timestamp, "@timestamp"),
		Message:   def(f.Message, "message"),
		Host:      def(f.Host, "host.name"),
		Container: def(f.Container, "container.name"),
		Namespace: def(f.Namespace, "kubernetes.namespace"),
		Pod:       def(f.Pod, "kubernetes.pod.name"),
	}
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// Endpoint is the cluster URL, e.g. https://es.internal:9200.
	Endpoint string
	// Index is the index, alias, data stream or comma-separated pattern
	// list to search, e.g. "logs-*,filebeat-*".
	Index string
	// Username/Password for Basic auth, or APIKey (the base64 "id:key"
	// form Elasticsearch shows when the key is created) for
	// Authorization: ApiKey. OpenSearch has no API keys; use Basic.
	Username, Password, APIKey string
	// CAFile verifies a cluster whose certificate a private CA signed.
	CAFile string
	Fields Fields
	// Timeout bounds one QueryRange. 0 means 15s.
	Timeout time.Duration
}

// Client searches one cluster.
type Client struct {
	endpoint   string
	index      string
	username   string
	password   string
	apiKey     string
	fields     Fields
	httpClient *http.Client
	timeout    time.Duration
	loadErr    error
}

// NewClient builds a Client. It never fails: an unreadable CA file is
// reported by the first QueryRange or Ping.
func NewClient(cfg ClientConfig) *Client {
	c := &Client{
		endpoint: strings.TrimRight(cfg.Endpoint, "/"),
		index:    cfg.Index,
		username: cfg.Username,
		password: cfg.Password,
		apiKey:   cfg.APIKey,
		fields:   cfg.Fields.withDefaults(),
		timeout:  cfg.Timeout,
	}
	if c.timeout <= 0 {
		c.timeout = 15 * time.Second
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		switch {
		case err != nil:
			c.loadErr = fmt.Errorf("elasticsearch: read ca_file: %w", err)
		default:
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				c.loadErr = fmt.Errorf("elasticsearch: ca_file %s holds no PEM certificate", cfg.CAFile)
			}
			t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
		}
	}
	c.httpClient = &http.Client{Transport: t}
	return c
}

// Query returns the _search body QueryRange sends, and whether the
// alert identifies anything this source can search for. Exported for
// tests and for anyone checking what a given alert will query.
func (c *Client) Query(id aiops.LogIdentity, start, end time.Time, limit int) (map[string]any, bool) {
	f := c.fields
	phrase := func(field, value string) map[string]any {
		return map[string]any{"match_phrase": map[string]any{field: value}}
	}
	filters := []any{map[string]any{"range": map[string]any{f.Timestamp: map[string]any{
		"gte":    start.UTC().Format(time.RFC3339Nano),
		"lte":    end.UTC().Format(time.RFC3339Nano),
		"format": "strict_date_optional_time",
	}}}}
	switch {
	case id.Pod != "":
		filters = append(filters, phrase(f.Pod, id.Pod))
		if id.Namespace != "" {
			filters = append(filters, phrase(f.Namespace, id.Namespace))
		}
	case id.Deployment != "" || id.StatefulSet != "":
		name := id.Deployment
		if name == "" {
			name = id.StatefulSet
		}
		// A prefix query only works on a keyword field. An index without
		// a template maps strings as text with a .keyword subfield, so
		// try both: whichever is keyword matches, the other can't.
		filters = append(filters, map[string]any{"bool": map[string]any{
			"should": []any{
				map[string]any{"prefix": map[string]any{f.Pod: name + "-"}},
				map[string]any{"prefix": map[string]any{f.Pod + ".keyword": name + "-"}},
			},
			"minimum_should_match": 1,
		}})
		if id.Namespace != "" {
			filters = append(filters, phrase(f.Namespace, id.Namespace))
		}
	case id.Namespace != "":
		filters = append(filters, phrase(f.Namespace, id.Namespace))
	case id.Host != "":
		filters = append(filters, phrase(f.Host, id.Host))
		if id.Container != "" {
			filters = append(filters, phrase(f.Container, id.Container))
		}
	default:
		return nil, false
	}
	size := limit
	if size <= 0 {
		size = 100
	}
	return map[string]any{
		"size":             size,
		"track_total_hits": false,
		"sort":             []any{map[string]any{f.Timestamp: map[string]any{"order": "desc"}}},
		"query":            map[string]any{"bool": map[string]any{"filter": filters}},
	}, true
}

type searchResponse struct {
	TimedOut bool `json:"timed_out"`
	Shards   struct {
		Total    int `json:"total"`
		Failed   int `json:"failed"`
		Failures []struct {
			Reason json.RawMessage `json:"reason"`
		} `json:"failures"`
	} `json:"_shards"`
	Hits struct {
		Hits []struct {
			Source map[string]any `json:"_source"`
		} `json:"hits"`
	} `json:"hits"`
}

// QueryRange implements aiops.LogSource.
func (c *Client) QueryRange(ctx context.Context, id aiops.LogIdentity, start, end time.Time, limit int) ([]aiops.LogEntry, error) {
	if c.loadErr != nil {
		return nil, c.loadErr
	}
	query, ok := c.Query(id, start, end, limit)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	body, err := c.do(ctx, http.MethodPost, "/"+escapeIndex(c.index)+"/_search?ignore_unavailable=true&allow_no_indices=true", query)
	if err != nil {
		return nil, err
	}
	var sr searchResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return nil, fmt.Errorf("elasticsearch: decode search response: %w", err)
	}
	if sr.Shards.Total > 0 && sr.Shards.Failed == sr.Shards.Total {
		reason := ""
		if len(sr.Shards.Failures) > 0 {
			reason = ": " + truncate(sr.Shards.Failures[0].Reason, 200)
		}
		return nil, fmt.Errorf("elasticsearch: every shard failed the search%s", reason)
	}
	entries := make([]aiops.LogEntry, 0, len(sr.Hits.Hits))
	for _, h := range sr.Hits.Hits {
		line := c.line(h.Source)
		if line == "" {
			continue
		}
		var ts time.Time
		if s, ok := lookup(h.Source, c.fields.Timestamp).(string); ok {
			ts, _ = time.Parse(time.RFC3339Nano, s)
		}
		entries = append(entries, aiops.LogEntry{Timestamp: ts, Line: line})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.Before(entries[j].Timestamp) })
	return entries, nil
}

// line is the message field, or, for a document without one (a JSON
// log that was indexed as fields only), the whole document as JSON: the
// model can still read it.
func (c *Client) line(src map[string]any) string {
	switch v := lookup(src, c.fields.Message).(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v
		}
	case []any:
		parts := make([]string, 0, len(v))
		for _, p := range v {
			if s, ok := p.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	if len(src) == 0 {
		return ""
	}
	b, err := json.Marshal(src)
	if err != nil {
		return ""
	}
	return string(b)
}

// lookup reads a dotted field from _source, which may hold it nested
// ({"host":{"name":..}}) or flat ({"host.name":..}), or a mix.
func lookup(src map[string]any, path string) any {
	if v, ok := src[path]; ok {
		return v
	}
	parts := strings.Split(path, ".")
	for i := 1; i < len(parts); i++ {
		head, rest := strings.Join(parts[:i], "."), strings.Join(parts[i:], ".")
		if m, ok := src[head].(map[string]any); ok {
			if v := lookup(m, rest); v != nil {
				return v
			}
		}
	}
	return nil
}

// Ping checks the index can be searched, with a size-0 query (the same
// permission QueryRange needs; a cluster-info call would need more), and
// returns the server's name and version when the credentials may read
// them.
func (c *Client) Ping(ctx context.Context) (string, error) {
	if c.loadErr != nil {
		return "", c.loadErr
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if _, err := c.do(ctx, http.MethodPost, "/"+escapeIndex(c.index)+"/_search?ignore_unavailable=true&allow_no_indices=true", map[string]any{"size": 0, "track_total_hits": false}); err != nil {
		return "", err
	}
	desc := "searched " + c.index
	if body, err := c.do(ctx, http.MethodGet, "/", nil); err == nil {
		var info struct {
			Version struct {
				Distribution string `json:"distribution"`
				Number       string `json:"number"`
			} `json:"version"`
		}
		if json.Unmarshal(body, &info) == nil && info.Version.Number != "" {
			name := "Elasticsearch"
			if info.Version.Distribution == "opensearch" {
				name = "OpenSearch"
			}
			desc = fmt.Sprintf("%s %s, %s", name, info.Version.Number, desc)
		}
	}
	return desc, nil
}

func (c *Client) do(ctx context.Context, method, path string, payload any) ([]byte, error) {
	var rd io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("elasticsearch: encode query: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, rd)
	if err != nil {
		return nil, fmt.Errorf("elasticsearch: build request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case c.apiKey != "":
		req.Header.Set("Authorization", "ApiKey "+c.apiKey)
	case c.username != "":
		req.SetBasicAuth(c.username, c.password)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("elasticsearch: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("elasticsearch: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("elasticsearch: %s %s: HTTP %d: %s", method, path, resp.StatusCode, truncate(body, 300))
	}
	return body, nil
}

// escapeIndex path-escapes each comma-separated index pattern; '*' and
// ',' are kept as Elasticsearch reads them.
func escapeIndex(index string) string {
	parts := strings.Split(index, ",")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(url.PathEscape(strings.TrimSpace(p)), "%2A", "*")
	}
	return strings.Join(parts, ",")
}

func truncate(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
