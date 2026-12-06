package metrics

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The starter rules for monitored services must reach the gateway with
// something it can search logs by and words it can put in the prompt.
func TestServiceAlertRules_IdentityAndAnnotations(t *testing.T) {
	for _, path := range []string{"../../deploy/service-alert-rules.yaml", "../../deploy/service-alert-rules.loki.yaml"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var rf ruleFile
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(&rf); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		n := 0
		for _, g := range rf.Groups {
			for _, r := range g.Rules {
				n++
				where := path + " " + r.Alert
				if strings.HasPrefix(r.Alert, "VictoriaGateway") {
					t.Errorf("%s: self-monitoring rules belong in prometheus-rules.yaml", where)
				}
				if r.Annotations["summary"] == "" || r.Annotations["description"] == "" {
					t.Errorf("%s: summary and description are what the model reads; both are required", where)
				}
				hostLabel := strings.Contains(r.Expr, `"host"`) || strings.Contains(r.Expr, "by (host)")
				k8sLabels := strings.Contains(r.Expr, "kube_")
				if !hostLabel && !k8sLabels {
					t.Errorf("%s: expr yields neither a host label nor namespace/pod labels — the gateway could not find its logs", where)
				}
			}
		}
		if n == 0 {
			t.Errorf("%s: no rules", path)
		}
	}
}
