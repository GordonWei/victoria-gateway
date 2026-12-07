package alertsource

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // SNS SignatureVersion 1 is SHA1withRSA; the version is chosen by the topic, not by us.
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// snsMessage is the JSON envelope SNS POSTs to an HTTP/S subscriber.
// Shapes and the signing procedure from
// https://docs.aws.amazon.com/sns/latest/dg/http-subscription-confirmation-json.html,
// https://docs.aws.amazon.com/sns/latest/dg/http-notification-json.html and
// https://docs.aws.amazon.com/sns/latest/dg/sns-verify-signature-of-message.html
// (checked 2026-12-07).
type snsMessage struct {
	Type             string `json:"Type"`
	MessageID        string `json:"MessageId"`
	Token            string `json:"Token"`
	TopicArn         string `json:"TopicArn"`
	Subject          string `json:"Subject"`
	Message          string `json:"Message"`
	SubscribeURL     string `json:"SubscribeURL"`
	UnsubscribeURL   string `json:"UnsubscribeURL"`
	Timestamp        string `json:"Timestamp"`
	SignatureVersion string `json:"SignatureVersion"`
	Signature        string `json:"Signature"`
	SigningCertURL   string `json:"SigningCertURL"`
}

const (
	snsTypeNotification = "Notification"
	snsTypeSubscribe    = "SubscriptionConfirmation"
	snsTypeUnsubscribe  = "UnsubscribeConfirmation"
)

// stringToSign builds the canonical string SNS signs: "Key\nValue\n" for
// a fixed, type-dependent list of keys in byte order. Subject is only
// part of it when the notification has one.
func (m snsMessage) stringToSign() (string, error) {
	var kv [][2]string
	switch m.Type {
	case snsTypeNotification:
		kv = append(kv, [2]string{"Message", m.Message}, [2]string{"MessageId", m.MessageID})
		if m.Subject != "" {
			kv = append(kv, [2]string{"Subject", m.Subject})
		}
		kv = append(kv, [2]string{"Timestamp", m.Timestamp}, [2]string{"TopicArn", m.TopicArn}, [2]string{"Type", m.Type})
	case snsTypeSubscribe, snsTypeUnsubscribe:
		kv = [][2]string{
			{"Message", m.Message}, {"MessageId", m.MessageID}, {"SubscribeURL", m.SubscribeURL},
			{"Timestamp", m.Timestamp}, {"Token", m.Token}, {"TopicArn", m.TopicArn}, {"Type", m.Type},
		}
	default:
		return "", fmt.Errorf("unknown SNS message Type %q", m.Type)
	}
	var b strings.Builder
	for _, p := range kv {
		b.WriteString(p[0])
		b.WriteByte('\n')
		b.WriteString(p[1])
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// snsHost matches the only hosts the gateway will fetch a signing
// certificate from or confirm a subscription at: the regional SNS
// endpoints, including the China partition's amazonaws.com.cn. Anything
// else (another domain, an IP, a look-alike such as
// sns.us-east-1.amazonaws.com.attacker.example) is refused before any
// request is made, so a forged message can't turn the gateway into a
// client for an arbitrary URL.
var snsHost = regexp.MustCompile(`^sns\.[a-z0-9-]+\.amazonaws\.com(\.cn)?$`)

// checkSNSURL validates a SigningCertURL or SubscribeURL taken from a
// message: https, a regional SNS host, no userinfo, no explicit port.
func checkSNSURL(raw, what string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || !snsHost.MatchString(u.Hostname()) {
		return nil, fmt.Errorf("%s %q is not an https://sns.<region>.amazonaws.com/ URL; refusing to fetch it", what, raw)
	}
	return u, nil
}

// aiaHost is where an SNS certificate's issuing CA certificate may be
// fetched from when the PEM at SigningCertURL holds only the leaf.
var aiaHost = regexp.MustCompile(`(^|\.)amazontrust\.com$`)

// SNSVerifier checks SNS message signatures. Certificates are fetched
// once per SigningCertURL and kept for the life of the process (SNS
// rotates them rarely; a new one arrives under a new URL).
type SNSVerifier struct {
	// HTTP fetches certificates. Nil means a client with a 10s timeout.
	HTTP *http.Client
	// Roots validates the certificate chain. Nil means the system roots.
	Roots *x509.CertPool
	// Now is the time the chain is validated at. Nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	cache map[string]*x509.Certificate
}

const (
	snsCertCacheMax   = 64
	snsCertMaxBytes   = 64 << 10
	snsDefaultTimeout = 10 * time.Second
)

func (v *SNSVerifier) client() *http.Client {
	if v.HTTP != nil {
		return v.HTTP
	}
	// No redirects: the URL was checked, wherever it redirects to was not.
	return &http.Client{
		Timeout:       snsDefaultTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Verify checks m's signature. A bad or missing signature, an unsupported
// version or a certificate URL off the SNS hosts is a 403 StatusError; a
// certificate that couldn't be downloaded is a 502 so SNS retries.
func (v *SNSVerifier) Verify(m snsMessage) error {
	var hash crypto.Hash
	switch m.SignatureVersion {
	case "1":
		hash = crypto.SHA1
	case "2":
		hash = crypto.SHA256
	default:
		return forbidden("SNS SignatureVersion %q is not supported (want 1 or 2)", m.SignatureVersion)
	}
	if _, err := checkSNSURL(m.SigningCertURL, "SigningCertURL"); err != nil {
		return forbidden("%v", err)
	}
	sig, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil || len(sig) == 0 {
		return forbidden("SNS Signature is missing or not base64")
	}
	canonical, err := m.stringToSign()
	if err != nil {
		return forbidden("%v", err)
	}
	cert, err := v.cert(m.SigningCertURL)
	if err != nil {
		return err
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return forbidden("SNS signing certificate does not hold an RSA key")
	}
	var digest []byte
	if hash == crypto.SHA1 {
		d := sha1.Sum([]byte(canonical)) //nolint:gosec // see import
		digest = d[:]
	} else {
		d := sha256.Sum256([]byte(canonical))
		digest = d[:]
	}
	if err := rsa.VerifyPKCS1v15(pub, hash, digest, sig); err != nil {
		return forbidden("SNS signature does not verify: %v", err)
	}
	return nil
}

// cert returns the validated signing certificate at certURL.
func (v *SNSVerifier) cert(certURL string) (*x509.Certificate, error) {
	v.mu.Lock()
	c, ok := v.cache[certURL]
	v.mu.Unlock()
	if ok {
		return c, nil
	}
	body, err := v.fetch(certURL)
	if err != nil {
		return nil, badGateway("fetch SNS signing certificate: %v", err)
	}
	var certs []*x509.Certificate
	for rest := body; ; {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, forbidden("SNS signing certificate: %v", err)
		}
		certs = append(certs, parsed)
	}
	if len(certs) == 0 {
		return nil, forbidden("SNS signing certificate URL returned no PEM certificate")
	}
	leaf := certs[0]
	if err := v.verifyChain(leaf, certs[1:]); err != nil {
		return nil, forbidden("SNS signing certificate chain: %v", err)
	}
	v.mu.Lock()
	if v.cache == nil || len(v.cache) >= snsCertCacheMax {
		v.cache = map[string]*x509.Certificate{}
	}
	v.cache[certURL] = leaf
	v.mu.Unlock()
	return leaf, nil
}

// verifyChain validates leaf against the roots, using any intermediates
// that came with it. If that fails only for want of the issuing CA, and
// the leaf names one on an amazontrust.com host (Authority Information
// Access), that one certificate is fetched and the check repeated; it is
// still the roots that decide.
func (v *SNSVerifier) verifyChain(leaf *x509.Certificate, extra []*x509.Certificate) error {
	inter := x509.NewCertPool()
	for _, c := range extra {
		inter.AddCert(c)
	}
	now := nowFn(v.Now)
	opts := x509.VerifyOptions{Roots: v.Roots, Intermediates: inter, CurrentTime: now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	_, err := leaf.Verify(opts)
	var unknown x509.UnknownAuthorityError
	if err == nil || !errors.As(err, &unknown) {
		return err
	}
	for _, issuer := range leaf.IssuingCertificateURL {
		u, perr := url.Parse(issuer)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || !aiaHost.MatchString(u.Hostname()) {
			continue
		}
		body, ferr := v.fetch(issuer)
		if ferr != nil {
			continue
		}
		der := body
		if blk, _ := pem.Decode(body); blk != nil {
			der = blk.Bytes
		}
		ic, perr := x509.ParseCertificate(der)
		if perr != nil {
			continue
		}
		inter.AddCert(ic)
		if _, err2 := leaf.Verify(opts); err2 == nil {
			return nil
		}
	}
	return err
}

func (v *SNSVerifier) fetch(raw string) ([]byte, error) {
	resp, err := v.client().Get(raw)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", raw, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, snsCertMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > snsCertMaxBytes {
		return nil, fmt.Errorf("GET %s: response larger than %d bytes", raw, snsCertMaxBytes)
	}
	return body, nil
}

// confirm visits a SubscriptionConfirmation's SubscribeURL, which is what
// completes an SNS HTTPS subscription.
func (v *SNSVerifier) confirm(subscribeURL string) error {
	if _, err := checkSNSURL(subscribeURL, "SubscribeURL"); err != nil {
		return forbidden("%v", err)
	}
	resp, err := v.client().Get(subscribeURL)
	if err != nil {
		return badGateway("confirm SNS subscription: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, snsCertMaxBytes))
	if resp.StatusCode != http.StatusOK {
		return badGateway("confirm SNS subscription: HTTP %d", resp.StatusCode)
	}
	return nil
}
