package config

import (
	"strings"
	"testing"
)

func TestValidateObservability(t *testing.T) {
	cases := map[string]struct {
		c    Config
		want string
	}{
		"defaults":             {Config{}, ""},
		"json":                 {Config{LogFormat: "json"}, ""},
		"bad format":           {Config{LogFormat: "yaml"}, "log_format"},
		"tracing off ignored":  {Config{Tracing: &TracingConfig{Endpoint: "nonsense"}}, ""},
		"tracing ok":           {Config{Tracing: &TracingConfig{Enabled: true, Endpoint: "http://otel:4318", SampleRatio: 0.5}}, ""},
		"tracing env endpoint": {Config{Tracing: &TracingConfig{Enabled: true}}, ""},
		"bad endpoint":         {Config{Tracing: &TracingConfig{Enabled: true, Endpoint: "otel:4318"}}, "tracing.endpoint"},
		"bad ratio":            {Config{Tracing: &TracingConfig{Enabled: true, SampleRatio: 1.5}}, "sample_ratio"},
	}
	for name, tc := range cases {
		err := tc.c.validateObservability()
		if tc.want == "" && err != nil {
			t.Errorf("%s: unexpected error %v", name, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: error = %v, want mention of %q", name, err, tc.want)
		}
	}
}
