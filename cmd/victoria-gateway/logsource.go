package main

import (
	"context"
	"fmt"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/cloudwatch"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/dockerlogs"
	"github.com/gordonwei/victoria-gateway/pkg/elasticsearch"
	"github.com/gordonwei/victoria-gateway/pkg/gcplogging"
)

// noLogSource is type "none": no log search at all. Each alert is
// analyzed from its own labels and annotations (and metrics_source, if
// set), the same as a search that found nothing.
type noLogSource struct{}

func (noLogSource) QueryRange(context.Context, aiops.LogIdentity, time.Time, time.Time, int) ([]aiops.LogEntry, error) {
	return nil, nil
}

// logSourceType returns cfg.LogSource.Type, defaulting to "loki" when the
// whole block (or just Type) is left unset — the pre-LogSource behavior.
func logSourceType(cfg *config.Config) string {
	if cfg.LogSource != nil && cfg.LogSource.Type != "" {
		return cfg.LogSource.Type
	}
	return "loki"
}

// buildLogSource constructs whichever backend cfg.LogSource.Type selects
// (the legacy single-source path, used when hybrid_routes is unset).
// cfg.Validate is assumed to have already rejected any type other than
// the types it knows and confirmed the matching block's
// required fields are present — this only returns an error for the
// "shouldn't happen" case of Validate not having been called, so callers
// that do call Validate first (runServe does) can treat that path as
// unreachable in practice.
//
// A loki block nested inside the legacy log_source is a log_sources
// feature that Validate rejects outright; it's still dropped here so a
// caller that skipped Validate can't end up querying an endpoint the
// startup banner (which prints loki.endpoint) doesn't mention.
func buildLogSource(cfg *config.Config) (aiops.LogSource, error) {
	ls := cfg.LogSource
	if ls != nil && ls.Loki != nil {
		cp := *ls
		cp.Loki = nil
		ls = &cp
	}
	return buildLogSourceEntry("log_source", ls, cfg.Loki.Endpoint)
}

// buildLogSourceEntry constructs one log backend from a single log source
// block — the legacy top-level log_source (label "log_source") or one
// named entry of log_sources (label "log_sources.<name>"). ls may be nil,
// which means type "loki". A type-"loki" entry uses its own
// loki.endpoint if set, otherwise defaultLokiEndpoint (the top-level
// loki.endpoint).
func buildLogSourceEntry(label string, ls *config.LogSourceConfig, defaultLokiEndpoint string) (aiops.LogSource, error) {
	typ := "loki"
	if ls != nil && ls.Type != "" {
		typ = ls.Type
	}
	switch typ {
	case "loki":
		endpoint := defaultLokiEndpoint
		if ls != nil && ls.Loki != nil && ls.Loki.Endpoint != "" {
			endpoint = ls.Loki.Endpoint
		}
		return aiops.NewLokiLogSource(aiops.NewClient(endpoint)), nil
	case "cloudwatch":
		cw := ls.CloudWatch
		if cw == nil {
			return nil, fmt.Errorf("%s.type is \"cloudwatch\" but %s.cloudwatch is not set", label, label)
		}
		return cloudwatch.NewClient(cloudwatch.ClientConfig{
			Region:        cw.Region,
			LogGroupNames: cw.LogGroupNames,
			QueryTemplate: cw.QueryTemplate,
			Timeout:       time.Duration(cw.TimeoutSec) * time.Second,
		}), nil
	case "gcp_logging":
		gl := ls.GCPLogging
		if gl == nil {
			return nil, fmt.Errorf("%s.type is \"gcp_logging\" but %s.gcp_logging is not set", label, label)
		}
		return gcplogging.NewClient(gcplogging.ClientConfig{
			ProjectID:      gl.ProjectID,
			FilterTemplate: gl.FilterTemplate,
			Timeout:        time.Duration(gl.TimeoutSec) * time.Second,
		}), nil
	case "docker":
		d := ls.Docker
		if d == nil {
			d = &config.DockerLogsConfig{}
		}
		return dockerlogs.NewClient(dockerlogs.ClientConfig{
			Endpoint:          d.Endpoint,
			Host:              d.Host,
			MaxContainers:     d.MaxContainers,
			ExcludeContainers: d.ExcludeContainers,
			CAFile:            d.CAFile,
			CertFile:          d.CertFile,
			KeyFile:           d.KeyFile,
			Timeout:           time.Duration(d.TimeoutSec) * time.Second,
		}), nil
	case "elasticsearch":
		es := ls.Elasticsearch
		if es == nil {
			return nil, fmt.Errorf("%s.type is \"elasticsearch\" but %s.elasticsearch is not set", label, label)
		}
		return elasticsearch.NewClient(elasticsearch.ClientConfig{
			Endpoint: es.Endpoint,
			Index:    es.Index,
			Username: es.Username,
			Password: es.Password,
			APIKey:   es.APIKey,
			CAFile:   es.CAFile,
			Fields: elasticsearch.Fields{
				Timestamp: es.Fields.Timestamp,
				Message:   es.Fields.Message,
				Host:      es.Fields.Host,
				Container: es.Fields.Container,
				Namespace: es.Fields.Namespace,
				Pod:       es.Fields.Pod,
			},
			Timeout: time.Duration(es.TimeoutSec) * time.Second,
		}), nil
	case "none":
		return noLogSource{}, nil
	default:
		return nil, fmt.Errorf("%s.type %q is not one of \"loki\", \"cloudwatch\", \"gcp_logging\", \"docker\", \"elasticsearch\", \"none\"", label, typ)
	}
}

// logSourceBanner is the startup line's description of the legacy log
// source: where its logs come from.
func logSourceBanner(cfg *config.Config, typ string) string {
	switch typ {
	case "loki":
		return cfg.Loki.Endpoint
	case "docker":
		ep := dockerlogs.DefaultEndpoint
		if d := cfg.LogSource.Docker; d != nil && d.Endpoint != "" {
			ep = d.Endpoint
		}
		return ep
	case "elasticsearch":
		es := cfg.LogSource.Elasticsearch
		return es.Endpoint + " index " + es.Index
	case "none":
		return "no log search (alert and metrics_source only)"
	}
	return typ
}
