package config

import (
	"strings"
	"testing"
)

func TestParseTrustedCIDR(t *testing.T) {
	for in, want := range map[string]string{
		"198.51.100.0/24":  "198.51.100.0/24",
		"198.51.100.77/24": "198.51.100.0/24",
		"203.0.113.5":      "203.0.113.5/32",
		"::1":              "::1/128",
	} {
		p, err := ParseTrustedCIDR(in)
		if err != nil || p.String() != want {
			t.Errorf("ParseTrustedCIDR(%q) = %v, %v; want %s", in, p, err, want)
		}
	}
	if _, err := ParseTrustedCIDR("proxy.local"); err == nil {
		t.Error("a hostname must be refused")
	}
}

func TestValidate_TrustedProxy(t *testing.T) {
	for _, tc := range []struct {
		tp      *TrustedProxyConfig
		wantErr string
	}{
		{&TrustedProxyConfig{}, "cidrs is empty"},
		{&TrustedProxyConfig{CIDRs: []string{"nope"}}, "neither a CIDR"},
		{&TrustedProxyConfig{CIDRs: []string{"203.0.113.0/24"}, Headers: []string{"X Bad"}}, "not a header name"},
		{&TrustedProxyConfig{CIDRs: []string{"203.0.113.0/24"}}, ""},
	} {
		c := &Config{WebUITrustedProxy: tc.tp}
		err := c.validateWebUITrustedProxy()
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%+v: unexpected error %v", tc.tp, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%+v: error %v, want one containing %q", tc.tp, err, tc.wantErr)
		}
	}
}
