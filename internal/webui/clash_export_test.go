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
	cfg.AuthUser = "flappuser"
	cfg.AuthPass = "s3cret"
	if mutate != nil {
		mutate(cfg)
	}
	return New(cfg, nil)
}

func TestClashAProxyUsesPublicHost(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })

	got, ok := s.clashAProxy("127.0.0.1:8080")
	if !ok {
		t.Fatal("expected usable proxy config")
	}
	if got.Server != "proxy.example.com" || got.Port != 7890 {
		t.Fatalf("unexpected endpoint: %s:%d", got.Server, got.Port)
	}
	if got.Type != "http" || got.Username != "flappuser" || got.Password != "s3cret" {
		t.Fatalf("unexpected auth/type: %+v", got)
	}
}

func TestClashAProxyFallsBackToRequestHost(t *testing.T) {
	s := newExportTestServer(t, nil)

	for _, host := range []string{"203.0.113.9:8080", "proxy.example.com", "[2001:db8::1]:8080"} {
		got, ok := s.clashAProxy(host)
		if !ok {
			t.Fatalf("%s: expected usable config", host)
		}
		if strings.HasSuffix(got.Server, ":8080") || strings.Contains(got.Server, "[") {
			t.Fatalf("%s: server should be a bare host, got %q", host, got.Server)
		}
	}
}

func TestClashAProxyRejectsUnusableEndpoint(t *testing.T) {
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
			if _, ok := s.clashAProxy("127.0.0.1:8080"); ok {
				t.Fatal("expected config to be rejected")
			}
		})
	}
}

func TestClashATokenDependsOnCredentials(t *testing.T) {
	proxy := clashAProxy{Username: "u", Password: "p"}
	first := clashAToken("key", proxy)
	if first != clashAToken("key", proxy) {
		t.Fatal("token must be stable for identical input")
	}
	if first == clashAToken("other-key", proxy) {
		t.Fatal("token must change with the signing key")
	}
	if first == clashAToken("key", clashAProxy{Username: "u", Password: "p2"}) {
		t.Fatal("token must change when the proxy password changes")
	}
	if strings.Contains(first, "/") || strings.Contains(first, "+") {
		t.Fatalf("token must be URL safe, got %q", first)
	}
}

// subMux 装配生产路由，让 {token} 正确落到 PathValue。
func subMux(s *Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sub/{token}", s.handleClashAExport)
	return mux
}

func fetchExport(s *Server, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	subMux(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// enableExport 走真实接口开启导出，返回可访问的路径。
func enableExport(t *testing.T, s *Server) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/sub/export-a", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "proxy.example.com:8080"
	rec := httptest.NewRecorder()
	s.handleClashAExportLink(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable export: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode enable response: %v", err)
	}
	if !strings.HasPrefix(out.Path, "/sub/") {
		t.Fatalf("unexpected path %q", out.Path)
	}
	return out.Path
}

func TestClashAExportServesClashConfig(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s)

	rec := fetchExport(s, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch export: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/yaml") {
		t.Fatalf("unexpected content type %q", ct)
	}

	var doc struct {
		Proxies []clashAProxy `yaml:"proxies"`
		Groups  []struct {
			Name    string   `yaml:"name"`
			Type    string   `yaml:"type"`
			Proxies []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
		Rules []string `yaml:"rules"`
	}
	if err := yaml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("yaml decode: %v", err)
	}
	if len(doc.Proxies) != 1 {
		t.Fatalf("want exactly one proxy (A 口), got %d", len(doc.Proxies))
	}
	node := doc.Proxies[0]
	if node.Server != "proxy.example.com" || node.Port != 7890 {
		t.Fatalf("node must point at the A port, got %s:%d", node.Server, node.Port)
	}
	if node.Username != "flappuser" || node.Password != "s3cret" {
		t.Fatalf("node must carry the inbound credentials, got %q/%q", node.Username, node.Password)
	}
	if len(doc.Groups) != 1 || len(doc.Rules) != 1 || !strings.HasSuffix(doc.Rules[0], ","+clashAGroupName) {
		t.Fatalf("unexpected groups/rules: %+v %v", doc.Groups, doc.Rules)
	}
}

func TestClashAExportRejectsWrongTokenAndDisabledExport(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s)

	if rec := fetchExport(s, "/sub/forged-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("forged token must 404, got %d", rec.Code)
	}
	if rec := fetchExport(s, "/sub/"); rec.Code != http.StatusNotFound {
		t.Fatalf("empty token must 404, got %d", rec.Code)
	}

	if _, err := store.SetClashAExport(false); err != nil {
		t.Fatalf("disable export: %v", err)
	}
	if rec := fetchExport(s, path); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled export must 404, got %d", rec.Code)
	}
}

func TestClashAExportTokenInvalidatedByPasswordChange(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })
	path := enableExport(t, s)

	s.cfg.AuthPass = "rotated"
	if rec := fetchExport(s, path); rec.Code != http.StatusNotFound {
		t.Fatalf("old link must stop working after a password rotation, got %d", rec.Code)
	}
}

func TestClashAExportLinkMethods(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) { c.PublicHost = "proxy.example.com" })

	req := httptest.NewRequest(http.MethodPost, "/api/sub/export-a", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	s.handleClashAExportLink(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON POST must be rejected, got %d", rec.Code)
	}

	path := enableExport(t, s)

	rec = httptest.NewRecorder()
	s.handleClashAExportLink(rec, httptest.NewRequest(http.MethodDelete, "/api/sub/export-a", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := fetchExport(s, path); rec.Code != http.StatusNotFound {
		t.Fatalf("link must die after revoke, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleClashAExportLink(rec, httptest.NewRequest(http.MethodGet, "/api/sub/export-a", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET must be rejected, got %d", rec.Code)
	}
}
