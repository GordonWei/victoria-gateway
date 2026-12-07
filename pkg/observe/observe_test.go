package observe

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

func TestSplitComponent(t *testing.T) {
	cases := []struct{ in, comp, rest string }{
		{"aiops: alert \"x\" failed: boom", "aiops", "alert \"x\" failed: boom"},
		{"slack actions: refused", "slack actions", "refused"},
		{"alert-sources_2: ok", "alert-sources_2", "ok"},
		{"shutdown: signal received", "shutdown", "signal received"},
		{"http://x: y", "", "http://x: y"},
		{"Error: capitalised", "", "Error: capitalised"},
		{"no prefix at all", "", "no prefix at all"},
		{": empty", "", ": empty"},
		{strings.Repeat("a", 40) + ": too long", "", strings.Repeat("a", 40) + ": too long"},
	}
	for _, c := range cases {
		comp, rest := SplitComponent(c.in)
		if comp != c.comp || rest != c.rest {
			t.Errorf("SplitComponent(%q) = (%q, %q), want (%q, %q)", c.in, comp, rest, c.comp, c.rest)
		}
	}
}

func TestUseJSONLogs(t *testing.T) {
	origDefault, origFlags, origWriter := slog.Default(), log.Flags(), log.Writer()
	t.Cleanup(func() {
		slog.SetDefault(origDefault)
		log.SetFlags(origFlags)
		log.SetOutput(origWriter)
	})
	var buf bytes.Buffer
	UseJSONLogs(&buf)
	log.Printf("aiops: alert %q escalated", "DiskFull")
	log.Printf("plain line")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %q", len(lines), buf.String())
	}
	var first, second map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("line 1 not JSON: %v: %s", err, lines[0])
	}
	if first["component"] != "aiops" || first["msg"] != `alert "DiskFull" escalated` || first["level"] != "INFO" || first["time"] == nil {
		t.Errorf("line 1 = %v", first)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("line 2 not JSON: %v", err)
	}
	if _, ok := second["component"]; ok || second["msg"] != "plain line" {
		t.Errorf("line 2 = %v", second)
	}
}

func TestStartTracing_Off(t *testing.T) {
	for _, c := range []*config.TracingConfig{nil, {Enabled: false, Endpoint: "http://x:4318"}} {
		tp, shutdown, err := StartTracing(context.Background(), c, "test")
		if err != nil || tp != nil {
			t.Errorf("off: tp=%v err=%v", tp, err)
		}
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}
}
