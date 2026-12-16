package panel

import (
	"context"
	"encoding/base64"
	"testing"
)

func TestIsPlaceholderHost(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://api.example.com/api/v1/client/subscribe?token=T_x", true},
		{"https://example.com/x", true},
		{"https://panel1.example.org/api/v1/client/subscribe?token=T_x", false},
		{"", true},
	}
	for _, c := range cases {
		if got := IsPlaceholderHost(c.url); got != c.want {
			t.Errorf("IsPlaceholderHost(%q)=%v want %v", c.url, got, c.want)
		}
	}
}

func TestReplaceHost(t *testing.T) {
	cases := []struct{ sub, base, want string }{
		{
			"https://api.example.com/api/v1/client/subscribe?token=T_x",
			"https://panel1.example.org",
			"https://panel1.example.org/api/v1/client/subscribe?token=T_x",
		},
		{
			"https://api.example.com/api/v1/client/subscribe?token=T_x",
			"https://panel2.example.org/",
			"https://panel2.example.org/api/v1/client/subscribe?token=T_x",
		},
		{ // 非占位地址原样返回，避免把真实订阅地址改坏
			"https://real.example.org/sub?token=1",
			"https://panel1.example.org",
			"https://real.example.org/sub?token=1",
		},
	}
	for _, c := range cases {
		if got := ReplaceHost(c.sub, c.base); got != c.want {
			t.Errorf("ReplaceHost(%q,%q)=%q want %q", c.sub, c.base, got, c.want)
		}
	}
}

func TestDecodeRemoteConfigUsesInjectedKeyOnly(t *testing.T) {
	plain := []byte(`{"domains":["https://panel.example.org"],"api_prefix":"/api/v1"}`)
	key := []byte("test-only-key")
	enc := make([]byte, len(plain))
	for i := range plain {
		enc[i] = plain[i] ^ key[i%len(key)]
	}
	payload := []byte(base64.StdEncoding.EncodeToString(enc))

	if _, err := decodeRemoteConfig(payload, nil); err == nil {
		t.Fatal("expected failure without configured XOR key")
	}
	rc, err := decodeRemoteConfig(payload, []string{"test-only-key"})
	if err != nil {
		t.Fatalf("decode with configured key: %v", err)
	}
	if len(rc.Domains) != 1 || rc.Domains[0] != "https://panel.example.org" {
		t.Fatalf("unexpected domains: %+v", rc.Domains)
	}
}

func TestDiscoverDomainsRequiresConfiguredSources(t *testing.T) {
	c := New("")
	rc, errs := c.DiscoverDomains(context.Background(), "")
	if rc != nil {
		t.Fatalf("expected nil config without sources, got %+v", rc)
	}
	if len(errs) == 0 {
		t.Fatal("expected explanatory error when panel_config_sources is empty")
	}
}
