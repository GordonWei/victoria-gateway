package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

func newTestTrustedProxy(t *testing.T, cidrs ...string) *trustedProxy {
	t.Helper()
	tp := newTrustedProxy(&config.TrustedProxyConfig{CIDRs: cidrs})
	if tp == nil || len(tp.prefixes) != len(cidrs) {
		t.Fatalf("newTrustedProxy(%v) = %+v", cidrs, tp)
	}
	return tp
}

func TestTrustedProxy_HeaderFromTrustedSourceIsTheActor(t *testing.T) {
	h := &handler{trustedProxy: newTestTrustedProxy(t, "198.51.100.0/24")}
	req := httptest.NewRequest("POST", "/pending/1", nil)
	req.RemoteAddr = "198.51.100.7:40000"
	req.Header.Set("X-Forwarded-Email", "alice@example.com")
	if got := h.actor(req, false); got != "alice@example.com" {
		t.Errorf("actor = %q, want alice@example.com", got)
	}
}

// The header from anywhere outside the trusted ranges is exactly what a
// forger would send: it must be ignored, falling back to the remote IP.
func TestTrustedProxy_ForgedHeaderFromUntrustedSourceIsIgnored(t *testing.T) {
	h := &handler{trustedProxy: newTestTrustedProxy(t, "198.51.100.0/24")}
	req := httptest.NewRequest("POST", "/pending/1", nil)
	req.RemoteAddr = "192.0.2.50:40000"
	req.Header.Set("X-Forwarded-Email", "admin@example.com")
	req.Header.Set("X-Forwarded-User", "admin")
	req.Header.Set("X-Forwarded-For", "198.51.100.7") // must not be used to pass the source check
	if got := h.actor(req, false); got != "ip:192.0.2.50" {
		t.Errorf("actor = %q, want ip:192.0.2.50 (header from an untrusted source ignored)", got)
	}
}

func TestTrustedProxy_FallsBackToSecondHeaderThenBasicAuth(t *testing.T) {
	h := &handler{trustedProxy: newTestTrustedProxy(t, "203.0.113.5")}
	req := httptest.NewRequest("POST", "/pending/1", nil)
	req.RemoteAddr = "203.0.113.5:1"
	req.Header.Set("X-Forwarded-User", "bob")
	if got := h.actor(req, false); got != "bob" {
		t.Errorf("actor = %q, want bob (X-Forwarded-User when the email header is absent)", got)
	}

	req = httptest.NewRequest("POST", "/pending/1", nil)
	req.RemoteAddr = "203.0.113.5:1"
	req.SetBasicAuth("ops", "x")
	if got := h.actor(req, true); got != "ops" {
		t.Errorf("actor = %q, want ops (no proxy identity: verified Basic Auth as before)", got)
	}
}

func TestTrustedProxy_RejectsOddIdentityValues(t *testing.T) {
	h := &handler{trustedProxy: newTestTrustedProxy(t, "203.0.113.0/24")}
	for _, v := range []string{"two words", "a\tb", strings.Repeat("x", maxProxyIdentity+1)} {
		req := httptest.NewRequest("POST", "/pending/1", nil)
		req.RemoteAddr = "203.0.113.33:1"
		req.Header.Set("X-Forwarded-Email", v)
		if got := h.actor(req, false); got != "ip:203.0.113.33" {
			t.Errorf("identity %q: actor = %q, want the IP fallback", v, got)
		}
	}
}

func TestTrustedProxy_CustomHeaders(t *testing.T) {
	tp := newTrustedProxy(&config.TrustedProxyConfig{CIDRs: []string{"203.0.113.0/24"}, Headers: []string{"X-Auth-Request-Email"}})
	h := &handler{trustedProxy: tp}
	req := httptest.NewRequest("POST", "/pending/1", nil)
	req.RemoteAddr = "203.0.113.9:1"
	req.Header.Set("X-Forwarded-Email", "ignored@example.com")
	req.Header.Set("X-Auth-Request-Email", "carol@example.com")
	if got := h.actor(req, false); got != "carol@example.com" {
		t.Errorf("actor = %q, want carol@example.com (only the configured headers count)", got)
	}
}

// Unset, nothing changes: the same request that a trusted proxy would
// have identified is recorded by its IP, as in v1.19.
func TestTrustedProxy_UnsetKeepsOldBehavior(t *testing.T) {
	h := &handler{}
	req := httptest.NewRequest("POST", "/pending/1", nil)
	req.RemoteAddr = "198.51.100.7:40000"
	req.Header.Set("X-Forwarded-Email", "alice@example.com")
	if got, want := h.actor(req, false), actorFromRequest(req, false); got != want || got != "ip:198.51.100.7" {
		t.Errorf("actor = %q, want %q", got, want)
	}
}

func TestSecurityWarnings_TrustedProxyReplacesWebUIAuthWarning(t *testing.T) {
	cfg := &config.Config{RAG: &config.RAGConfig{Enabled: true, MaskLogExcerpt: true}}
	has := func() bool {
		for _, w := range securityWarnings(cfg) {
			if strings.Contains(w, "webui_auth is not set") {
				return true
			}
		}
		return false
	}
	if !has() {
		t.Fatal("rag on without webui_auth should warn")
	}
	cfg.WebUITrustedProxy = &config.TrustedProxyConfig{CIDRs: []string{"198.51.100.0/24"}}
	if has() {
		t.Error("with webui_trusted_proxy set the web UI is guarded by the proxy; the warning should go")
	}
}
