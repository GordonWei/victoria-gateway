package alertsource

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/alertsource/snstest"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// cloudwatch_alarm.json follows the metric-alarm notification schema in
// https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Notify_Users_Alarm_Changes.html
// (field for field, including AlarmTags from tag propagation; the page
// documents the schema with "string" placeholders, the values here are
// illustrative). The SNS envelope around it follows
// https://docs.aws.amazon.com/sns/latest/dg/http-notification-json.html.

func newCW(t *testing.T, fake *snstest.Fake, mutate func(*config.CloudWatchSourceConfig)) *CloudWatch {
	t.Helper()
	cfg := config.CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{fake.TopicARN("vg-alarms")}}
	if mutate != nil {
		mutate(&cfg)
	}
	return &CloudWatch{Cfg: cfg, Verifier: &SNSVerifier{HTTP: fake.Client(), Roots: fake.Roots()}}
}

func alarmJSON(t *testing.T, mutate func(map[string]any)) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(readFixture(t, "cloudwatch_alarm.json"), &m); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(m)
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestCloudWatch_AlarmAndOK(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	topic := fake.TopicARN("vg-alarms")
	for _, ver := range []string{"1", "2"} {
		p, err := cw.Parse(snstest.Body(fake.Notification(topic, `ALARM: "web-1 CPU high" in US East (N. Virginia)`, alarmJSON(t, nil), ver)))
		if err != nil {
			t.Fatalf("SignatureVersion %s: %v", ver, err)
		}
		if len(p.Alerts) != 1 {
			t.Fatalf("alerts = %+v", p.Alerts)
		}
		a := p.Alerts[0]
		want := map[string]string{
			"alertname": "web-1 CPU high", "host": "i-0123456789abcdef0", "InstanceId": "i-0123456789abcdef0",
			"aws_account_id": "123456789012", "aws_region": "us-east-1", "aws_namespace": "AWS/EC2",
			"metric_name": "CPUUtilization", "severity": "critical", "aws_cloudformation_stack_name": "web",
		}
		for k, v := range want {
			if a.Labels[k] != v {
				t.Errorf("label %s = %q, want %q (all: %v)", k, a.Labels[k], v, a.Labels)
			}
		}
		if a.Status != "firing" || a.StartsAt != "2026-12-07T03:20:46Z" {
			t.Errorf("status/startsAt = %s %s", a.Status, a.StartsAt)
		}
		if a.Fingerprint != "cloudwatch:arn:aws:cloudwatch:us-east-1:123456789012:alarm:web-1 CPU high" {
			t.Errorf("fingerprint = %q", a.Fingerprint)
		}
		if a.Annotations["summary"] != "CPU above 80% for 5 minutes on web-1" || !strings.HasPrefix(a.Annotations["description"], "Threshold Crossed") {
			t.Errorf("annotations = %v", a.Annotations)
		}
		if !strings.Contains(a.GeneratorURL, "us-east-1.console.aws.amazon.com/cloudwatch") {
			t.Errorf("generatorURL = %q", a.GeneratorURL)
		}
	}
	// The certificate is fetched once and cached.
	if n := len(fake.Requests()); n != 1 {
		t.Errorf("certificate fetched %d times, want 1: %v", n, fake.Requests())
	}

	ok := alarmJSON(t, func(m map[string]any) { m["NewStateValue"], m["OldStateValue"] = "OK", "ALARM" })
	p, err := cw.Parse(snstest.Body(fake.Notification(topic, "", ok, "2")))
	if err != nil {
		t.Fatal(err)
	}
	if p.Alerts[0].Status != "resolved" || p.Status != "resolved" || p.Alerts[0].Fingerprint != "cloudwatch:arn:aws:cloudwatch:us-east-1:123456789012:alarm:web-1 CPU high" {
		t.Errorf("OK should resolve the same fingerprint: %+v", p.Alerts[0])
	}
}

func TestCloudWatch_InsufficientData(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	topic := fake.TopicARN("vg-alarms")
	body := alarmJSON(t, func(m map[string]any) { m["NewStateValue"] = "INSUFFICIENT_DATA" })
	for mode, want := range map[string]string{"": "", "ignore": "", "firing": "firing", "resolved": "resolved"} {
		cw := newCW(t, fake, func(c *config.CloudWatchSourceConfig) { c.InsufficientData = mode })
		p, err := cw.Parse(snstest.Body(fake.Notification(topic, "", body, "2")))
		if err != nil {
			t.Fatalf("%q: %v", mode, err)
		}
		if want == "" {
			if len(p.Alerts) != 0 {
				t.Errorf("%q: INSUFFICIENT_DATA should be ignored, got %+v", mode, p.Alerts)
			}
			continue
		}
		if len(p.Alerts) != 1 || p.Alerts[0].Status != want {
			t.Errorf("%q: got %+v", mode, p.Alerts)
		}
	}
}

func TestCloudWatch_DimensionMapping(t *testing.T) {
	fake := snstest.New(t, "eu-west-1")
	topic := fake.TopicARN("vg-alarms")
	dims := func(pairs ...string) func(map[string]any) {
		return func(m map[string]any) {
			var d []map[string]string
			for i := 0; i+1 < len(pairs); i += 2 {
				d = append(d, map[string]string{"name": pairs[i], "value": pairs[i+1]})
			}
			m["Trigger"].(map[string]any)["Dimensions"] = d
			m["AlarmTags"] = nil
		}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
		cfg    func(*config.CloudWatchSourceConfig)
		want   map[string]string
	}{
		{"rds", dims("DBInstanceIdentifier", "orders-db"), nil, map[string]string{"host": "orders-db"}},
		{"ecs service beats cluster", dims("ClusterName", "prod", "ServiceName", "checkout"), nil, map[string]string{"host": "checkout", "ClusterName": "prod"}},
		{"eks pod", dims("ClusterName", "prod", "Namespace", "shop", "PodName", "cart-7d9f"), nil, map[string]string{"namespace": "shop", "pod": "cart-7d9f"}},
		{"operator mapping wins", dims("InstanceId", "i-0abc", "Hostname", "web-1"), func(c *config.CloudWatchSourceConfig) {
			c.DimensionLabels = map[string]string{"Hostname": "host"}
		}, map[string]string{"host": "web-1"}},
		{"operator disables built-in", dims("ClusterName", "prod"), func(c *config.CloudWatchSourceConfig) {
			c.DimensionLabels = map[string]string{"ClusterName": ""}
		}, map[string]string{"host": ""}},
		{"labels path override", dims("InstanceId", "i-0abc"), func(c *config.CloudWatchSourceConfig) {
			c.Labels = map[string]string{"host": "AlarmDescription", "team": "Trigger.Namespace"}
			c.StaticLabels = map[string]string{"env": "prod"}
		}, map[string]string{"host": "CPU above 80% for 5 minutes on web-1", "team": "AWS/EC2", "env": "prod"}},
	}
	for _, tc := range cases {
		cw := newCW(t, fake, tc.cfg)
		p, err := cw.Parse(snstest.Body(fake.Notification(topic, "", alarmJSON(t, tc.mutate), "2")))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for k, v := range tc.want {
			if got := p.Alerts[0].Labels[k]; got != v {
				t.Errorf("%s: label %s = %q, want %q", tc.name, k, got, v)
			}
		}
	}
}

// A composite alarm (and a log alarm) has no Trigger, so no dimension to
// take a host from. It is accepted, not refused: it reaches the
// notification channels as an error entry downstream.
func TestCloudWatch_CompositeAlarmAcceptedWithoutIdentity(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	composite := `{"AlarmName":"checkout degraded","AWSAccountId":"123456789012","NewStateValue":"ALARM",
	 "NewStateReason":"arn:aws:cloudwatch:us-east-1:123456789012:alarm:latency transitioned to ALARM",
	 "StateChangeTime":"2026-12-07T03:20:46.138+0000","Region":"US East (N. Virginia)",
	 "AlarmArn":"arn:aws:cloudwatch:us-east-1:123456789012:alarm:checkout degraded","OldStateValue":"OK",
	 "AlarmRule":"ALARM(latency) AND ALARM(errors)","TriggeringChildren":[]}`
	p, err := cw.Parse(snstest.Body(fake.Notification(fake.TopicARN("vg-alarms"), "", composite, "2")))
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	if _, _, ok := a.AffectedIdentity(); ok {
		t.Errorf("composite alarm should have no identity: %v", a.Labels)
	}
	if a.Annotations["cloudwatch_alarm_rule"] != "ALARM(latency) AND ALARM(errors)" {
		t.Errorf("alarm rule annotation missing: %v", a.Annotations)
	}
}

func TestCloudWatch_SubscriptionHandshake(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	p, err := cw.Parse(snstest.Body(fake.Confirmation("SubscriptionConfirmation", fake.TopicARN("vg-alarms"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Alerts) != 0 {
		t.Errorf("confirmation produced alerts: %+v", p.Alerts)
	}
	reqs := fake.Requests()
	if len(reqs) != 2 || !strings.Contains(reqs[1], "Action=ConfirmSubscription") {
		t.Errorf("want cert fetch then SubscribeURL visit, got %v", reqs)
	}

	p, err = cw.Parse(snstest.Body(fake.Confirmation("UnsubscribeConfirmation", fake.TopicARN("vg-alarms"))))
	if err != nil || len(p.Alerts) != 0 {
		t.Fatalf("unsubscribe: %v %+v", err, p)
	}
	if n := len(fake.Requests()); n != 2 {
		t.Errorf("unsubscribe must not visit any URL (no auto re-subscribe): %v", fake.Requests())
	}
}

// A confirmation for a topic not in the allowlist is refused before any
// URL is fetched, however valid its signature: anyone can create a topic
// and point it at the gateway.
func TestCloudWatch_TopicNotAllowed(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	for _, m := range []map[string]string{
		fake.Confirmation("SubscriptionConfirmation", fake.TopicARN("someone-elses-topic")),
		fake.Notification(fake.TopicARN("someone-elses-topic"), "", alarmJSON(t, nil), "2"),
	} {
		_, err := cw.Parse(snstest.Body(m))
		if HTTPStatus(err) != http.StatusForbidden || !strings.Contains(err.Error(), "allowed_topic_arns") {
			t.Errorf("want 403 for a topic outside the allowlist, got %v", err)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Errorf("nothing should be fetched for a refused topic: %v", fake.Requests())
	}
}

func TestCloudWatch_SignatureFailures(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	topic := fake.TopicARN("vg-alarms")
	cases := map[string]func(map[string]string){
		"tampered message": func(m map[string]string) { m["Message"] = strings.Replace(m["Message"], "ALARM", "OK", 1) },
		"tampered subject": func(m map[string]string) { m["Subject"] = "changed" },
		"no signature":     func(m map[string]string) { delete(m, "Signature") },
		"bad base64":       func(m map[string]string) { m["Signature"] = "!!!" },
		"version 3":        func(m map[string]string) { m["SignatureVersion"] = "3" },
		"version swapped":  func(m map[string]string) { m["SignatureVersion"] = "1" }, // signed as SHA256, claimed SHA1
	}
	for name, mutate := range cases {
		cw := newCW(t, fake, nil)
		m := fake.Notification(topic, "subject", alarmJSON(t, nil), "2")
		mutate(m)
		_, err := cw.Parse(snstest.Body(m))
		if HTTPStatus(err) != http.StatusForbidden {
			t.Errorf("%s: want 403, got %v", name, err)
		}
	}
}

// The certificate URL is checked before anything is fetched: only
// https://sns.<region>.amazonaws.com[.cn]/ is allowed. These would
// otherwise make the gateway request an attacker-chosen URL.
func TestCloudWatch_SigningCertURLMustBeSNS(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	topic := fake.TopicARN("vg-alarms")
	for _, u := range []string{
		"https://attacker.example.com/cert.pem",
		"https://sns.us-east-1.amazonaws.com.attacker.example/cert.pem",
		"https://evil-sns.us-east-1.amazonaws.com/cert.pem",
		"https://s3.amazonaws.com/cert.pem",
		"http://sns.us-east-1.amazonaws.com/cert.pem",
		"https://sns.us-east-1.amazonaws.com:8443/cert.pem",
		"https://user@sns.us-east-1.amazonaws.com/cert.pem",
		"https://192.0.2.10/cert.pem",
		"file:///etc/passwd",
	} {
		cw := newCW(t, fake, nil)
		m := fake.Notification(topic, "", alarmJSON(t, nil), "2")
		m["SigningCertURL"] = u
		fake.Sign(m)
		_, err := cw.Parse(snstest.Body(m))
		if HTTPStatus(err) != http.StatusForbidden || !strings.Contains(err.Error(), "refusing to fetch") {
			t.Errorf("%s: want 403 refusal, got %v", u, err)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Errorf("no URL may be fetched for a refused SigningCertURL, got %v", fake.Requests())
	}
	if _, err := checkSNSURL("https://sns.cn-north-1.amazonaws.com.cn/x.pem", "u"); err != nil {
		t.Errorf("China partition host should be allowed: %v", err)
	}
}

func TestCloudWatch_SubscribeURLMustBeSNS(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	m := fake.Confirmation("SubscriptionConfirmation", fake.TopicARN("vg-alarms"))
	m["SubscribeURL"] = "https://internal.example.com/?Action=ConfirmSubscription"
	fake.Sign(m)
	_, err := cw.Parse(snstest.Body(m))
	if HTTPStatus(err) != http.StatusForbidden {
		t.Fatalf("want 403, got %v", err)
	}
	for _, r := range fake.Requests() {
		if strings.Contains(r, "internal.example.com") {
			t.Errorf("SubscribeURL off the SNS hosts was visited: %v", fake.Requests())
		}
	}
}

// A certificate that does not chain to the trusted roots is refused.
func TestCloudWatch_UntrustedCertificate(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	other := snstest.New(t, "us-east-1")
	cw := &CloudWatch{
		Cfg:      config.CloudWatchSourceConfig{AllowedTopicARNs: []string{fake.TopicARN("vg-alarms")}},
		Verifier: &SNSVerifier{HTTP: fake.Client(), Roots: other.Roots()},
	}
	_, err := cw.Parse(snstest.Body(fake.Notification(fake.TopicARN("vg-alarms"), "", alarmJSON(t, nil), "2")))
	if HTTPStatus(err) != http.StatusForbidden || !strings.Contains(err.Error(), "chain") {
		t.Errorf("want 403 chain error, got %v", err)
	}
	// And an expired one.
	cw = newCW(t, fake, nil)
	cw.Verifier.Now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	_, err = cw.Parse(snstest.Body(fake.Notification(fake.TopicARN("vg-alarms"), "", alarmJSON(t, nil), "2")))
	if HTTPStatus(err) != http.StatusForbidden {
		t.Errorf("expired certificate: want 403, got %v", err)
	}
}

func TestCloudWatch_CertFetchFailureIs502(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	m := fake.Notification(fake.TopicARN("vg-alarms"), "", alarmJSON(t, nil), "2")
	m["SigningCertURL"] = "https://sns.us-east-1.amazonaws.com/SimpleNotificationService-missing.pem"
	fake.Sign(m)
	_, err := cw.Parse(snstest.Body(m))
	if HTTPStatus(err) != http.StatusBadGateway {
		t.Errorf("want 502 so SNS retries, got %v", err)
	}
}

func TestCloudWatch_Rejects(t *testing.T) {
	fake := snstest.New(t, "us-east-1")
	cw := newCW(t, fake, nil)
	topic := fake.TopicARN("vg-alarms")
	for name, body := range map[string][]byte{
		"not json":          []byte("ALARM web-1"),
		"raw delivery":      []byte(alarmJSON(t, nil)),
		"not an alarm":      snstest.Body(fake.Notification(topic, "", "Hello world!", "2")),
		"json, not alarm":   snstest.Body(fake.Notification(topic, "", `{"detail-type":"EC2 Instance State-change Notification"}`, "2")),
		"unknown state":     snstest.Body(fake.Notification(topic, "", alarmJSON(t, func(m map[string]any) { m["NewStateValue"] = "PENDING" }), "2")),
		"unknown sns type":  []byte(`{"Type":"Whatever","TopicArn":"` + topic + `"}`),
		"missing alarmname": snstest.Body(fake.Notification(topic, "", alarmJSON(t, func(m map[string]any) { delete(m, "AlarmName") }), "2")),
	} {
		_, err := cw.Parse(body)
		if err == nil || HTTPStatus(err) != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %v", name, err)
		}
	}
}

func TestHTTPStatus(t *testing.T) {
	if HTTPStatus(errors.New("x")) != http.StatusBadRequest {
		t.Error("plain errors are 400")
	}
}
