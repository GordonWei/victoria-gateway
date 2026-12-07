// Package snstest fakes the AWS side of an SNS HTTPS subscription for
// tests: a throwaway CA and signing certificate generated at run time, an
// http.Client whose transport answers the certificate URL and the
// SubscribeURL without touching the network, and a signer that builds
// envelopes the way SNS does. Nothing here talks to AWS.
package snstest

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // SignatureVersion 1 is SHA1withRSA
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fake is one fake SNS region.
type Fake struct {
	Region  string
	CertURL string

	roots   *x509.CertPool
	key     *rsa.PrivateKey
	certPEM []byte

	mu       sync.Mutex
	requests []string
}

// New generates a CA and a signing certificate it issued, valid now.
func New(t testing.TB, region string) *Fake {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "snstest root CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "sns.amazonaws.com"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return &Fake{
		Region:  region,
		CertURL: "https://sns." + region + ".amazonaws.com/SimpleNotificationService-0000000000000000000000000000test.pem",
		roots:   roots,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
	}
}

// Roots is the pool that trusts the fake CA.
func (f *Fake) Roots() *x509.CertPool { return f.roots }

// Requests lists every URL the client was asked for, in order.
func (f *Fake) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// Client answers CertURL with the certificate and any
// Action=ConfirmSubscription URL with 200; everything else is 404.
func (f *Fake) Client() *http.Client {
	return &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		u := r.URL.String()
		f.mu.Lock()
		f.requests = append(f.requests, u)
		f.mu.Unlock()
		resp := &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}
		switch {
		case u == f.CertURL:
			resp.StatusCode = http.StatusOK
			resp.Body = io.NopCloser(bytes.NewReader(f.certPEM))
		case r.URL.Query().Get("Action") == "ConfirmSubscription":
			resp.StatusCode = http.StatusOK
			resp.Body = io.NopCloser(strings.NewReader("<ConfirmSubscriptionResponse/>"))
		}
		return resp, nil
	})}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (rt roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

// TopicARN is an example topic in this region.
func (f *Fake) TopicARN(name string) string {
	return "arn:aws:sns:" + f.Region + ":123456789012:" + name
}

// Notification returns a signed Notification envelope.
func (f *Fake) Notification(topic, subject, message, sigVersion string) map[string]string {
	m := map[string]string{
		"Type":             "Notification",
		"MessageId":        "22b80b92-fdea-4c2c-8f9d-bdfb0c7bf324",
		"TopicArn":         topic,
		"Message":          message,
		"Timestamp":        "2026-12-07T03:20:47.123Z",
		"SignatureVersion": sigVersion,
		"SigningCertURL":   f.CertURL,
		"UnsubscribeURL":   "https://sns." + f.Region + ".amazonaws.com/?Action=Unsubscribe&SubscriptionArn=" + topic + ":c9135db0",
	}
	if subject != "" {
		m["Subject"] = subject
	}
	f.Sign(m)
	return m
}

// Confirmation returns a signed SubscriptionConfirmation or
// UnsubscribeConfirmation envelope.
func (f *Fake) Confirmation(typ, topic string) map[string]string {
	m := map[string]string{
		"Type":             typ,
		"MessageId":        "165545c9-2a5c-472c-8df2-7ff2be2b3b1b",
		"Token":            "2336412f37fb687f5d51e6e241d09c805a5a57b30d712f794cc5f6a988666d92768dd60a747ba6f3beb71854e285d6ad02428b09ceece29417f1f02d609c582afbacc99c583a916b9981dd2728f4ae6fdb82efd087cc3b7849e05798d2d2785c03b0879594eeac82c01f235d0e717736",
		"TopicArn":         topic,
		"Message":          "You have chosen to subscribe to the topic " + topic + ".\nTo confirm the subscription, visit the SubscribeURL included in this message.",
		"SubscribeURL":     "https://sns." + f.Region + ".amazonaws.com/?Action=ConfirmSubscription&TopicArn=" + topic + "&Token=2336412f37",
		"Timestamp":        "2026-12-07T03:00:00.000Z",
		"SignatureVersion": "2",
		"SigningCertURL":   f.CertURL,
	}
	f.Sign(m)
	return m
}

// Sign (re)computes m["Signature"] over the fields SNS signs for m's
// Type, with SHA1 or SHA256 per m["SignatureVersion"]. It is written
// from the AWS documentation independently of the code under test.
func (f *Fake) Sign(m map[string]string) {
	keys := []string{"Message", "MessageId", "Subject", "Timestamp", "TopicArn", "Type"}
	if m["Type"] != "Notification" {
		keys = []string{"Message", "MessageId", "SubscribeURL", "Timestamp", "Token", "TopicArn", "Type"}
	}
	var b strings.Builder
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		b.WriteString(k + "\n" + v + "\n")
	}
	var digest []byte
	h := crypto.SHA256
	if m["SignatureVersion"] == "1" {
		h = crypto.SHA1
		d := sha1.Sum([]byte(b.String())) //nolint:gosec
		digest = d[:]
	} else {
		d := sha256.Sum256([]byte(b.String()))
		digest = d[:]
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, h, digest)
	if err != nil {
		panic(err)
	}
	m["Signature"] = base64.StdEncoding.EncodeToString(sig)
}

// Body marshals an envelope the way SNS sends it.
func Body(m map[string]string) []byte {
	b, _ := json.Marshal(m)
	return b
}
