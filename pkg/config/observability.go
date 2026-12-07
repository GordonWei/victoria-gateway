package config

import (
	"fmt"
	"net/url"
)

// TracingConfig turns on OpenTelemetry tracing: one trace per alert, with
// a span for each step (log query, metrics, RAG, local model, escalation,
// notification), exported over OTLP/HTTP. Off unless Enabled.
type TracingConfig struct {
	Enabled bool `yaml:"enabled"`
	// Endpoint is the OTLP/HTTP base URL, e.g. "http://otel-collector:4318"
	// (spans go to <endpoint>/v1/traces). Empty uses the standard
	// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT / OTEL_EXPORTER_OTLP_ENDPOINT
	// environment variables, else http://localhost:4318. Headers (an API
	// key for a hosted backend) come from OTEL_EXPORTER_OTLP_HEADERS, so
	// no credential sits in this file.
	Endpoint string `yaml:"endpoint"`
	// ServiceName is the service.name resource attribute; default
	// "victoria-gateway".
	ServiceName string `yaml:"service_name"`
	// SampleRatio is the fraction of alerts traced, 0 < x <= 1; 0 (unset)
	// means 1, every alert.
	SampleRatio float64 `yaml:"sample_ratio"`
}

func (c *Config) validateObservability() error {
	switch c.LogFormat {
	case "", "text", "json":
	default:
		return fmt.Errorf("log_format must be \"text\" or \"json\", got %q", c.LogFormat)
	}
	t := c.Tracing
	if t == nil || !t.Enabled {
		return nil
	}
	if t.SampleRatio < 0 || t.SampleRatio > 1 {
		return fmt.Errorf("tracing.sample_ratio must be between 0 and 1, got %v", t.SampleRatio)
	}
	if t.Endpoint != "" {
		u, err := url.Parse(t.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("tracing.endpoint must be an http(s) URL such as http://otel-collector:4318, got %q", t.Endpoint)
		}
	}
	return nil
}
