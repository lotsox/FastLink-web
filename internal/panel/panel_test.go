package panel

import "testing"

func TestIsPlaceholderHost(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://api.example.com/api/v1/client/subscribe?token=T_x", true},
		{"https://example.com/x", true},
		{"https://redacted.example.com/api/v1/client/subscribe?token=T_x", false},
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
			"https://redacted.example.com",
			"https://redacted.example.com/api/v1/client/subscribe?token=T_x",
		},
		{
			"https://api.example.com/api/v1/client/subscribe?token=T_x",
			"https://redacted.example.com/",
			"https://redacted.example.com/api/v1/client/subscribe?token=T_x",
		},
		{ // 非占位地址原样返回，避免把真实订阅地址改坏
			"https://real.example.org/sub?token=1",
			"https://redacted.example.com",
			"https://real.example.org/sub?token=1",
		},
	}
	for _, c := range cases {
		if got := ReplaceHost(c.sub, c.base); got != c.want {
			t.Errorf("ReplaceHost(%q,%q)=%q want %q", c.sub, c.base, got, c.want)
		}
	}
}
