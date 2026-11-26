package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flappweb/internal/store"
	"gopkg.in/yaml.v3"
)

func newExportTestServer(t *testing.T, mutate func(*store.Config)) *Server {
	t.Helper()
	cfg, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg.ListenPort = 7890
	cfg.ListenPortB = 7891
	cfg.AuthUser = "flappuser"
	cfg.AuthPass = "s3cret"
	if mutate != nil {
		mutate(cfg)
	}
	return New(cfg, nil)
}

// exportMux 装配生产路由，让 {port}/{token} 正确落到 PathValue。
func exportMux(s *Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sub/{port}/{token}", s.handleClashExport)
	return mux
}

func fetchExport(s *Server, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	exportMux(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

type exportDoc struct {
	Proxies []exportNode `yaml:"proxies"`
	Groups  []struct {
		Name    string   `yaml:"name"`
		Type    string   `yaml:"type"`
		Proxies []string `yaml:"proxies"`
	} `yaml:"proxy-groups"`
	Rules []string `yaml:"rules"`
}

func decodeExport(t *testing.T, rec *httptest.ResponseRecorder) exportDoc {
	t.Helper()
	var doc exportDoc
	if err := yaml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("yaml decode: %v", err)
	}
	return doc
}

func enableExport(t *testing.T, s *Server, port, name string) string {
	t.Helper()
	body := strings.NewReader(`{"port":"` + port + `","name":"` + name + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/sub/export", body)
	req.Header.Set("Content-Type", "application/json")
	req.Host = "proxy.example.com:8080"
	rec := httptest.NewRecorder()
	s.handleClashExportLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable %s: code=%d body=%s", port, rec.Code, rec.Body.String())
	}
	var out struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode enable response: %v", err)
	}
	if !strings.HasPrefix(out.Path, "/sub/"+port+"/") {
		t.Fatalf("unexpected path %q", out.Path)
	}
	return out.Path
}

func TestExportTargetEndpoints(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })

	a, ok := s.exportTarget("a", "127.0.0.1:8080")
	if !ok || a.Port != 7890 || a.Server != "proxy.example.com" {
		t.Fatalf("A 口 target wrong: %+v ok=%v", a, ok)
	}
	b, ok := s.exportTarget("b", "127.0.0.1:8080")
	if !ok || b.Port != 7891 {
		t.Fatalf("B 口 must use the chain port, got %+v ok=%v", b, ok)
	}
	if b.Label != "B" || a.Label != "A" {
		t.Fatalf("unexpected labels: %q %q", a.Label, b.Label)
	}
}

func TestExportTargetFallsBackToRequestHost(t *testing.T) {
	s := newExportTestServer(t, nil)
	for _, host := range []string{"203.0.113.9:8080", "proxy.example.com", "[2001:db8::1]:8080"} {
		got, ok := s.exportTarget("a", host)
		if !ok {
			t.Fatalf("%s: expected usable target", host)
		}
		if strings.HasSuffix(got.Server, ":8080") || strings.ContainsAny(got.Server, "[]") {
			t.Fatalf("%s: server should be a bare host without port/brackets, got %q", host, got.Server)
		}
	}
}

func TestExportTargetRejectsUnusableConfig(t *testing.T) {
	cases := map[string]func(*store.Config){
		"unspecified host": func(c *store.Config) { c.PublicHost = "0.0.0.0" },
		"invalid domain":   func(c *store.Config) { c.PublicHost = "bad host/../x" },
		"no auth":          func(c *store.Config) { c.AuthPass = "" },
		"port out of range": func(c *store.Config) {
			c.ListenPort = 70000
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := newExportTestServer(t, mutate)
			if _, ok := s.exportTarget("a", "127.0.0.1:8080"); ok {
				t.Fatal("expected target to be rejected")
			}
		})
	}
}

func TestExportTokenDependsOnCredentialsAndPort(t *testing.T) {
	target := exportTarget{Port: 7890, User: "u", Pass: "p"}
	token := exportToken("key", "a", target)

	if token != exportToken("key", "a", target) {
		t.Fatal("token must be stable for identical input")
	}
	if token == exportToken("other-key", "a", target) {
		t.Fatal("token must change with the signing key")
	}
	if token == exportToken("key", "b", target) {
		t.Fatal("A 口 and B 口 must not share a token")
	}
	rotated := target
	rotated.Pass = "p2"
	if token == exportToken("key", "a", rotated) {
		t.Fatal("token must change when the proxy password changes")
	}
	if strings.ContainsAny(token, "/+") {
		t.Fatalf("token must be URL safe, got %q", token)
	}
}

func TestExportServesClashConfig(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s, "a", "测试")

	rec := fetchExport(s, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch export: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/yaml") {
		t.Fatalf("unexpected content type %q", ct)
	}

	doc := decodeExport(t, rec)
	if len(doc.Proxies) != 2 {
		t.Fatalf("want socks5 + http, got %d proxies", len(doc.Proxies))
	}
	var socks, httpNode *exportNode
	for i := range doc.Proxies {
		switch doc.Proxies[i].Type {
		case exportSocks5Type:
			socks = &doc.Proxies[i]
		case exportHTTPType:
			httpNode = &doc.Proxies[i]
		}
	}
	if socks == nil || httpNode == nil {
		t.Fatalf("missing node types: %+v", doc.Proxies)
	}
	if !socks.UDP {
		t.Fatal("socks5 node must advertise udp so clients can carry UDP")
	}
	for _, n := range doc.Proxies {
		if n.Server != "proxy.example.com" || n.Port != 7890 {
			t.Fatalf("node must point at the A port, got %s:%d", n.Server, n.Port)
		}
		if n.Username != "flappuser" || n.Password != "s3cret" {
			t.Fatalf("node must carry inbound credentials, got %q/%q", n.Username, n.Password)
		}
		if !strings.Contains(n.Name, "测试") {
			t.Fatalf("custom name not applied: %q", n.Name)
		}
	}
	if len(doc.Groups) != 1 || len(doc.Groups[0].Proxies) != 2 {
		t.Fatalf("group must hold both nodes: %+v", doc.Groups)
	}
	if len(doc.Rules) != 1 || !strings.HasSuffix(doc.Rules[0], ","+doc.Groups[0].Name) {
		t.Fatalf("unexpected rules: %v", doc.Rules)
	}
}

func TestExportBPortUsesChainPort(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s, "b", "")

	doc := decodeExport(t, fetchExport(s, path))
	for _, n := range doc.Proxies {
		if n.Port != 7891 {
			t.Fatalf("B 口 link must point at 7891, got %d", n.Port)
		}
	}
	if !strings.Contains(doc.Proxies[0].Name, "B口") {
		t.Fatalf("B 口 node should be labelled, got %q", doc.Proxies[0].Name)
	}
}

func TestExportRejectsWrongTokenAndDisabledPort(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s, "a", "")
	enableExport(t, s, "b", "")

	if rec := fetchExport(s, "/sub/a/forged"); rec.Code != http.StatusNotFound {
		t.Fatalf("forged token must 404, got %d", rec.Code)
	}
	if rec := fetchExport(s, "/sub/c/anything"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown port must 404, got %d", rec.Code)
	}

	// A 口撤销后，A 链接失效但 B 仍可用
	if rec := deleteExport(t, s, "a", ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke A: code=%d", rec.Code)
	}
	if rec := fetchExport(s, path); rec.Code != http.StatusNotFound {
		t.Fatalf("revoked A link must 404, got %d", rec.Code)
	}
	bPath := strings.Replace(path, "/sub/a/", "/sub/b/", 1)
	if rec := fetchExport(s, bPath); rec.Code != http.StatusNotFound {
		// token 与端口绑定，A 的 token 不能拿去取 B
		t.Fatalf("A token must not unlock B, got %d", rec.Code)
	}

	// 全部撤销后密钥清空
	if _, err := store.SetExport("b", false, ""); err != nil {
		t.Fatalf("revoke B: %v", err)
	}
	if key, _, _, _ := store.ExportState(); key != "" {
		t.Fatal("key must be cleared once no port is exported")
	}
}

func TestExportTokenInvalidatedByPasswordChange(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s, "a", "")

	s.cfg.AuthPass = "rotated"
	if rec := fetchExport(s, path); rec.Code != http.StatusNotFound {
		t.Fatalf("old link must die after a password rotation, got %d", rec.Code)
	}
}

func TestExportLinkMethods(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })

	req := httptest.NewRequest(http.MethodPost, "/api/sub/export", strings.NewReader(`{"port":"a"}`))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	s.handleClashExportLink(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON POST must be rejected, got %d", rec.Code)
	}

	badPort := httptest.NewRequest(http.MethodPost, "/api/sub/export", strings.NewReader(`{"port":"z"}`))
	badPort.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	s.handleClashExportLink(rec, badPort)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad port must be rejected, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleClashExportLink(rec, httptest.NewRequest(http.MethodGet, "/api/sub/export", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET must be rejected, got %d", rec.Code)
	}
}

func deleteExport(t *testing.T, s *Server, port, name string) *httptest.ResponseRecorder {
	t.Helper()
	body := strings.NewReader(`{"port":"` + port + `","name":"` + name + `"}`)
	req := httptest.NewRequest(http.MethodDelete, "/api/sub/export", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleClashExportLink(rec, req)
	return rec
}
