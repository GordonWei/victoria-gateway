package main

import (
	"context"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/observe"
)

// observabilityChecks reports log_format and tracing, only when either is
// set, so a config without them prints the same report as before.
func observabilityChecks(cfg *config.Config) []checkResult {
	var out []checkResult
	if cfg.LogFormat == "json" {
		out = append(out, checkResult{Category: "config", Name: "log_format", Status: statusOK,
			Detail: "json: one JSON object per log line (time, level, component, msg)"})
	}
	if t := cfg.Tracing; t != nil && t.Enabled {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		u, err := observe.ProbeOTLP(ctx, t)
		r := checkResult{Category: "tracing", Name: "otlp", Took: time.Since(start)}
		if err != nil {
			r.Status, r.Detail = statusFail, "empty OTLP export to "+u+" failed: "+err.Error()+" (spans would be dropped; the gateway itself keeps working)"
		} else {
			r.Status, r.Detail = statusOK, "empty OTLP export to "+u+" accepted"
		}
		out = append(out, r)
	}
	return out
}
