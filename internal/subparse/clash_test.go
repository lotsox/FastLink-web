package subparse

import (
	"strings"
	"testing"

	"flappweb/internal/store"
)

func TestParseShareLinkPreservesFields(t *testing.T) {
	cases := []struct {
		name  string
		link  string
		typ   string
		check func(t *testing.T, n *store.Node)
	}{
		{
			name: "anytls",
			link: "anytls://secret123@edge.example.com:8443?sni=cdn.example.com&alpn=h2,http/1.1&insecure=1&fp=chrome#HK-AnyTLS",
			typ:  "anytls",
			check: func(t *testing.T, n *store.Node) {
				if n.Raw["password"] != "secret123" {
					t.Fatalf("password = %v", n.Raw["password"])
				}
				if n.Raw["sni"] != "cdn.example.com" {
					t.Fatalf("sni = %v", n.Raw["sni"])
				}
				if n.Raw["client-fingerprint"] != "chrome" {
					t.Fatalf("fp = %v", n.Raw["client-fingerprint"])
				}
				if n.Raw["skip-cert-verify"] != true {
					t.Fatalf("skip-cert-verify = %v", n.Raw["skip-cert-verify"])
				}
				alpn, ok := n.Raw["alpn"].([]string)
				if !ok || len(alpn) != 2 || alpn[0] != "h2" {
					t.Fatalf("alpn = %#v", n.Raw["alpn"])
				}
			},
		},
		{
			name: "vless-reality",
			link: "vless://11111111-1111-1111-1111-111111111111@v.example.com:443?security=reality&sni=www.apple.com&pbk=PUBKEY&sid=abcd&flow=xtls-rprx-vision&fp=safari&alpn=h2#US-Reality",
			typ:  "vless",
			check: func(t *testing.T, n *store.Node) {
				if n.Raw["flow"] != "xtls-rprx-vision" || n.Raw["client-fingerprint"] != "safari" {
					t.Fatalf("vless fields missing: %#v", n.Raw)
				}
				ro, _ := n.Raw["reality-opts"].(map[string]interface{})
				if ro["public-key"] != "PUBKEY" || ro["short-id"] != "abcd" {
					t.Fatalf("reality-opts = %#v", ro)
				}
			},
		},
		{
			name: "hysteria2-obfs",
			link: "hy2://pass@hy.example.com:443?sni=hy.example.com&obfs=salamander&obfs-password=opw&alpn=h3&mport=20000-30000#JP-Hy2",
			typ:  "hysteria2",
			check: func(t *testing.T, n *store.Node) {
				if n.Raw["obfs"] != "salamander" || n.Raw["obfs-password"] != "opw" || n.Raw["ports"] != "20000-30000" {
					t.Fatalf("hy2 fields missing: %#v", n.Raw)
				}
			},
		},
		{
			name: "ss-plugin",
			link: "ss://YWVzLTEyOC1nY206cGFzc3dvcmQ=@ss.example.com:8388?plugin=obfs-local%3Bobfs%3Dtls%3Bobfs-host%3Dbing.com#SS-Obfs",
			typ:  "ss",
			check: func(t *testing.T, n *store.Node) {
				if n.Raw["plugin"] != "obfs" {
					t.Fatalf("plugin = %v", n.Raw["plugin"])
				}
				opts, _ := n.Raw["plugin-opts"].(map[string]interface{})
				if opts["mode"] != "tls" || opts["host"] != "bing.com" {
					t.Fatalf("plugin-opts = %#v", opts)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := ParseShareLink(tc.link)
			if err != nil {
				t.Fatalf("ParseShareLink error: %v", err)
			}
			if n.Type != tc.typ {
				t.Fatalf("type = %s, want %s", n.Type, tc.typ)
			}
			tc.check(t, n)
		})
	}
}

func TestNodesToClashYAMLPreservesRawFields(t *testing.T) {
	inputYAML := `
proxies:
  - name: SG-AnyTLS
    type: anytls
    server: 1.2.3.4
    port: 443
    password: pw1
    sni: cdn.example.com
    alpn: [h2, http/1.1]
    client-fingerprint: chrome
    idle-session-check-interval: 30
    idle-session-timeout: 30
    min-idle-session: 0
    udp: true
    dialer-proxy: OLD_GROUP
  - name: clean
    type: socks5
    server: 5.6.7.8
    port: 1080
    username: u1
    password: p1
    udp: true
`
	nodes, _, err := ParseClash([]byte(inputYAML))
	if err != nil {
		t.Fatalf("ParseClash error: %v", err)
	}
	out, err := NodesToClashYAML(nodes, "MyExport")
	if err != nil {
		t.Fatalf("NodesToClashYAML error: %v", err)
	}
	text := string(out)
	for _, want := range []string{"idle-session-check-interval: 30", "client-fingerprint: chrome", "username: u1", "MyExport"} {
		if !strings.Contains(text, want) {
			t.Fatalf("exported YAML missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "dialer-proxy") {
		t.Fatalf("expected dialer-proxy stripped:\n%s", text)
	}
	roundTrip, _, err := ParseClash(out)
	if err != nil {
		t.Fatalf("round-trip ParseClash error: %v", err)
	}
	if len(roundTrip) != 2 {
		t.Fatalf("round-trip count = %d, want 2", len(roundTrip))
	}
}

func TestParseClashZeroValidNodes(t *testing.T) {
	inputYAML := `
proxies:
  - name: ""
    type: ss
  - name: MissingType
    server: 1.2.3.4
`
	nodes, sub, err := ParseClash([]byte(inputYAML))
	if err == nil {
		t.Fatalf("expected error for zero valid nodes, got nodes=%d", len(nodes))
	}
	if !strings.Contains(err.Error(), "订阅中没有有效代理节点") {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub == nil {
		t.Fatalf("expected non-nil subscription metadata")
	}
}
