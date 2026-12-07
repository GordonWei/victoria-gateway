package main

import (
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/alertsource"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// allowed_sources is validated against config's source names, while the
// handler stamps alertsource's; they have to be the same strings.
func TestBuiltinSourceIDsMatchConfig(t *testing.T) {
	pairs := [][2]string{
		{alertsource.SourceCloudWatch, config.SourceCloudWatch},
		{alertsource.SourceGCPMonitoring, config.SourceGCPMonitoring},
		{alertsource.SourceAzureMonitor, config.SourceAzureMonitor},
		{alertsource.SourcePagerDuty, config.SourcePagerDuty},
		{alertsource.SourcePagerDutyV3, config.SourcePagerDutyV3},
	}
	for _, p := range pairs {
		if p[0] != p[1] {
			t.Errorf("alertsource %q != config %q", p[0], p[1])
		}
		if got := alertSourceID(p[0]); got != p[1] {
			t.Errorf("alertSourceID(%q) = %q, want %q", p[0], got, p[1])
		}
	}
}
