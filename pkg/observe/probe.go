package observe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// TracesURL is where spans will be sent: tracing.endpoint + /v1/traces,
// else the standard OTEL_EXPORTER_OTLP_TRACES_ENDPOINT (used as is) or
// OTEL_EXPORTER_OTLP_ENDPOINT (+ /v1/traces), else localhost:4318 — the
// same order the OTLP exporter applies.
func TracesURL(cfg *config.TracingConfig) string {
	if cfg != nil && cfg.Endpoint != "" {
		return strings.TrimRight(cfg.Endpoint, "/") + "/v1/traces"
	}
	if v := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); v != "" {
		return v
	}
	if v := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); v != "" {
		return strings.TrimRight(v, "/") + "/v1/traces"
	}
	return "http://localhost:4318/v1/traces"
}

// ProbeOTLP posts an empty OTLP/HTTP export (a protobuf
// ExportTraceServiceRequest with no spans, i.e. a zero-length body) to
// the traces URL, with OTEL_EXPORTER_OTLP_(TRACES_)HEADERS applied. A
// collector answers 2xx without storing anything, so this checks
// reachability and credentials without sending data.
func ProbeOTLP(ctx context.Context, cfg *config.TracingConfig) (string, error) {
	u := TracesURL(cfg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(""))
	if err != nil {
		return u, err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	for _, env := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS"} {
		for _, kv := range strings.Split(os.Getenv(env), ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(k) == "" {
				continue
			}
			uv, err := url.QueryUnescape(strings.TrimSpace(v))
			if err != nil {
				uv = strings.TrimSpace(v)
			}
			req.Header.Set(strings.TrimSpace(k), uv)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return u, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return u, fmt.Errorf("POST %s returned %d", u, resp.StatusCode)
	}
	return u, nil
}
