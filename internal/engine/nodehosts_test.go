package engine

import "testing"

func TestNormalizeHostIP(t *testing.T) {
	cases := map[string]string{
		"203.0.113.7":        "203.0.113.7",
		" 203.0.113.7 ":      "203.0.113.7",
		"::ffff:203.0.113.7": "203.0.113.7", // v4-mapped 归一为 v4
		"2001:db8::1":        "2001:db8::1",
		"2001:db8:0:0::20":   "2001:db8::20", // 规范压缩
		"127.0.0.5":          "",             // 回环
		"10.1.2.3":           "",             // 私网
		"192.168.1.5":        "",
		"172.16.0.9":         "",
		"169.254.1.1":        "", // link-local
		"fe80::1":            "", // link-local v6
		"fd00::1":            "", // ULA
		"::1":                "",
		"not-an-ip":          "",
		"":                   "",
	}
	for in, want := range cases {
		if got := normalizeHostIP(in); got != want {
			t.Errorf("normalizeHostIP(%q)=%q want %q", in, got, want)
		}
	}
}

func TestSamplePorts(t *testing.T) {
	ports := make([]int, 0, 56)
	for p := 14101; p <= 14156; p++ {
		ports = append(ports, p)
	}
	got := samplePorts(ports, 6)
	if len(got) != 6 {
		t.Fatalf("len=%d want 6: %v", len(got), got)
	}
	if got[0] != 14101 || got[len(got)-1] != 14156 {
		t.Fatalf("must include endpoints: %v", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("not strictly increasing: %v", got)
		}
	}
	small := []int{14101, 14102}
	if s := samplePorts(small, 6); len(s) != 2 || s[0] != 14101 || s[1] != 14102 {
		t.Fatalf("short list should be returned as-is: %v", s)
	}
	if s := samplePorts(ports, 1); len(s) != 1 || s[0] != 14101 {
		t.Fatalf("max=1: %v", s)
	}
	if s := samplePorts(nil, 6); s != nil {
		t.Fatalf("nil input: %v", s)
	}
}
