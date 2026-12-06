package config

import (
	"testing"
	"time"
)

func TestValidate_MaxConcurrent(t *testing.T) {
	c := validConfig()
	if err := c.Validate(); err != nil || c.Summarizer.MaxConcurrent != 0 {
		t.Fatalf("default: err %v, max_concurrent %d (want nil, 0 = no limit)", err, c.Summarizer.MaxConcurrent)
	}

	c = validConfig()
	c.Summarizer.MaxConcurrent = 2
	if err := c.Validate(); err != nil {
		t.Fatalf("max_concurrent 2 = %v", err)
	}

	c = validConfig()
	c.Summarizer.MaxConcurrent = -1
	wantErrContaining(t, c.Validate(), "summarizer.max_concurrent must be >= 0")

	c = validConfig()
	c.Summarizer.MaxConcurrent = 2
	c.Summarizer.QueueTimeoutSec = -1
	wantErrContaining(t, c.Validate(), "queue_timeout_sec must be >= 0")

	c = validConfig()
	c.Summarizer.QueueTimeoutSec = 30
	wantErrContaining(t, c.Validate(), "max_concurrent is 0")

	c = validConfig()
	c.Summarizer.Fallbacks = []LLMConfig{{Endpoint: "http://b", Model: "b", MaxConcurrent: 1}}
	wantErrContaining(t, c.Validate(), "top-level summarizer block only")
}

func TestQueueWait(t *testing.T) {
	for _, tc := range []struct {
		c    LLMConfig
		want time.Duration
	}{
		{LLMConfig{}, 60 * time.Second},
		{LLMConfig{TimeoutSec: 180}, 180 * time.Second},
		{LLMConfig{TimeoutSec: 180, QueueTimeoutSec: 20}, 20 * time.Second},
	} {
		if got := tc.c.QueueWait(); got != tc.want {
			t.Errorf("%+v QueueWait = %s, want %s", tc.c, got, tc.want)
		}
	}
}

func TestLoad_MaxConcurrentYAML(t *testing.T) {
	c := loadYAML(t, `
loki:
  endpoint: http://loki:3100
summarizer:
  endpoint: http://lm:1234
  model: m
  max_concurrent: 3
  queue_timeout_sec: 45
`)
	if c.Summarizer.MaxConcurrent != 3 || c.Summarizer.QueueTimeoutSec != 45 {
		t.Fatalf("parsed %d/%d", c.Summarizer.MaxConcurrent, c.Summarizer.QueueTimeoutSec)
	}
}
