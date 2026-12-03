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
		"partial auth":     func(c *store.Config) { c.AuthPass = "" },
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
	t.Run("empty auth allowed", func(t *testing.T) {
		s := newExportTestServer(t, func(c *store.Config) {
			c.AuthUser = ""
			c.AuthPass = ""
		})
		target, ok := s.exportTarget("a", "127.0.0.1:8080")
		if !ok {
			t.Fatal("expected empty auth target to be accepted")
		}
		for _, n := range target.nodes() {
			if n.Username != "" || n.Password != "" {
				t.Fatalf("expected empty credentials, got %+v", n)
			}
		}
	})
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

func authedReq(s *Server, method, target, body string) *http.Request {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.AddCookie(&http.Cookie{Name: "flapp_sess", Value: s.newSession()})
	return r
}

func TestCustomNodeCRUDAndModes(t *testing.T) {
	s := newExportTestServer(t, nil)
	h := s.Handler()

	// Unauthenticated request must be rejected
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodPost, "/api/nodes/custom", strings.NewReader(`{}`)))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session, got %d", unauth.Code)
	}

	// 1. Form mode: add node with extra raw fields
	formBody := `{
		"mode": "form",
		"node": {
			"name": "my-socks",
			"type": "socks5",
			"server": "1.2.3.4",
			"port": 1080,
			"raw": {"username": "u", "password": "p", "udp": true}
		}
	}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/custom", formBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("form POST failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var postResp struct {
		OK    bool         `json:"ok"`
		Added int          `json:"added"`
		Total int          `json:"total"`
		Nodes []store.Node `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &postResp); err != nil {
		t.Fatalf("decode form POST: %v", err)
	}
	if !postResp.OK || postResp.Added != 1 || postResp.Total != 1 || len(postResp.Nodes) != 1 || !postResp.Nodes[0].Custom {
		t.Fatalf("unexpected form POST response: %+v", postResp)
	}

	// Duplicate name in form mode must fail with 400
	dupRec := httptest.NewRecorder()
	h.ServeHTTP(dupRec, authedReq(s, http.MethodPost, "/api/nodes/custom", formBody))
	if dupRec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate form POST must 400, got %d", dupRec.Code)
	}

	// 2. Links mode including anytls:// and duplicate name suffixing
	linksBody, _ := json.Marshal(map[string]any{
		"mode":  "links",
		"links": "anytls://secret@any.example.com:443?sni=any.example.com&alpn=h2,http/1.1&fp=chrome#my-socks\nss://YWVzLTI1Ni1nY206cGFzcw@ss.example.com:8388#my-ss",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/custom", string(linksBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("links POST failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &postResp); err != nil {
		t.Fatalf("decode links POST: %v", err)
	}
	if postResp.Added != 2 || postResp.Total != 3 {
		t.Fatalf("expected added=2 total=3, got added=%d total=%d", postResp.Added, postResp.Total)
	}
	if postResp.Nodes[0].Name != "my-socks#2" || postResp.Nodes[0].Type != "anytls" || !postResp.Nodes[0].Custom {
		t.Fatalf("expected deduplicated anytls node my-socks#2, got %+v", postResp.Nodes[0])
	}

	// Invalid links mode must 400
	badLinks := httptest.NewRecorder()
	h.ServeHTTP(badLinks, authedReq(s, http.MethodPost, "/api/nodes/custom", `{"mode":"links","links":"not-a-valid-link"}`))
	if badLinks.Code != http.StatusBadRequest {
		t.Fatalf("invalid links must 400, got %d", badLinks.Code)
	}

	// 3. YAML mode: single proxy snippet without proxies: wrapper
	singleYAML, _ := json.Marshal(map[string]any{
		"mode": "yaml",
		"yaml": "name: yaml-one\ntype: vless\nserver: vless.example.com\nport: 443\nuuid: 11111111-1111-1111-1111-111111111111\nsni: vless.example.com\nclient-fingerprint: chrome\nreality-opts:\n  public-key: pub123\n  short-id: abcd\n",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/custom", string(singleYAML)))
	if rec.Code != http.StatusOK {
		t.Fatalf("single yaml POST failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// YAML mode: proxy list without proxies: wrapper
	listYAML, _ := json.Marshal(map[string]any{
		"mode": "yaml",
		"yaml": "- name: yaml-one\n  type: trojan\n  server: tr.example.com\n  port: 443\n  password: pw\n",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/custom", string(listYAML)))
	if rec.Code != http.StatusOK {
		t.Fatalf("list yaml POST failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &postResp); err != nil {
		t.Fatalf("decode list yaml POST: %v", err)
	}
	if postResp.Nodes[0].Name != "yaml-one#2" || postResp.Total != 5 {
		t.Fatalf("expected yaml-one#2 and total=5, got %+v total=%d", postResp.Nodes[0], postResp.Total)
	}

	// 4. PUT rename must update EntryNodes and ExitNode references
	s.cfg.EntryNodes = []string{"my-socks", "my-ss"}
	s.cfg.ExitNode = "my-socks"
	putBody := `{
		"orig_name": "my-socks",
		"node": {
			"name": "my-socks-renamed",
			"type": "socks5",
			"server": "1.2.3.5",
			"port": 1081,
			"raw": {"username": "u2"}
		}
	}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPut, "/api/nodes/custom", putBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if s.cfg.ExitNode != "my-socks-renamed" {
		t.Fatalf("ExitNode not updated on rename: %q", s.cfg.ExitNode)
	}
	if s.cfg.EntryNodes[0] != "my-socks-renamed" || s.cfg.EntryNodes[1] != "my-ss" {
		t.Fatalf("EntryNodes not updated on rename: %v", s.cfg.EntryNodes)
	}

	// 5. DELETE removes node and calls fixChain
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodDelete, "/api/nodes/custom", `{"name":"my-socks-renamed"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if s.cfg.ExitNode != "" {
		t.Fatalf("expected ExitNode cleared after delete, got %q", s.cfg.ExitNode)
	}
	if len(s.cfg.EntryNodes) != 1 || s.cfg.EntryNodes[0] != "my-ss" {
		t.Fatalf("expected EntryNodes=[my-ss] after delete, got %v", s.cfg.EntryNodes)
	}

	// DELETE via query parameter
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodDelete, "/api/nodes/custom?name=my-ss", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE by query failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(s.cfg.EntryNodes) != 0 {
		t.Fatalf("expected EntryNodes empty after delete, got %v", s.cfg.EntryNodes)
	}
}

func TestMergeCustomNodesPreservesUnreferencedCustomNodes(t *testing.T) {
	cfg := &store.Config{
		ExitNode: "sub-referenced",
		Nodes: []store.Node{
			{Name: "custom-unreferenced", Type: "socks5", Server: "1.1.1.1", Port: 1080, Custom: true},
			{Name: "sub-referenced", Type: "ss", Server: "2.2.2.2", Port: 8388, Custom: false},
			{Name: "sub-stale", Type: "ss", Server: "3.3.3.3", Port: 8388, Custom: false},
		},
	}
	fresh := []store.Node{
		{Name: "sub-new", Type: "trojan", Server: "4.4.4.4", Port: 443},
	}
	merged := mergeCustomNodes(cfg, fresh)

	got := map[string]bool{}
	for _, n := range merged {
		got[n.Name] = true
	}
	if !got["sub-new"] {
		t.Fatal("fresh node missing")
	}
	if !got["custom-unreferenced"] {
		t.Fatal("Custom: true node must be preserved even when not referenced by chain")
	}
	if !got["sub-referenced"] {
		t.Fatal("chain-referenced node must be preserved")
	}
	if got["sub-stale"] {
		t.Fatal("unreferenced non-custom node should not be preserved")
	}
}

func TestNodesClashExportPreservesRawFields(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) {
		c.Nodes = []store.Node{
			{
				Name:   "anytls-custom",
				Type:   "anytls",
				Server: "any.example.com",
				Port:   443,
				Custom: true,
				Raw: map[string]interface{}{
					"name":                       "anytls-custom",
					"type":                       "anytls",
					"server":                     "any.example.com",
					"port":                       443,
					"password":                   "pw",
					"sni":                        "sni.example.com",
					"alpn":                       []string{"h2", "http/1.1"},
					"client-fingerprint":         "chrome",
					"idle-session-check-interval": 30,
					"dialer-proxy":               "should-be-stripped",
				},
			},
			{
				Name:   "vless-sub",
				Type:   "vless",
				Server: "vless.example.com",
				Port:   443,
				Custom: false,
				Raw: map[string]interface{}{
					"name":               "vless-sub",
					"type":               "vless",
					"server":             "vless.example.com",
					"port":               443,
					"uuid":               "11111111-1111-1111-1111-111111111111",
					"client-fingerprint": "firefox",
					"reality-opts": map[string]interface{}{
						"public-key": "pk-xyz",
						"short-id":   "01ab",
					},
				},
			},
		}
	})
	h := s.Handler()

	// GET with custom_only=1, group=CustomGroup, download=1
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodGet, "/api/nodes/clash?custom_only=1&group=CustomGroup&download=1", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/nodes/clash failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/yaml") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="nodes-clash.yaml"` {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}
	var parsed struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
		Groups  []struct {
			Name    string   `yaml:"name"`
			Proxies []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("yaml unmarshal GET: %v", err)
	}
	if len(parsed.Proxies) != 1 || parsed.Proxies[0]["name"] != "anytls-custom" {
		t.Fatalf("expected only anytls-custom, got %+v", parsed.Proxies)
	}
	p0 := parsed.Proxies[0]
	if p0["sni"] != "sni.example.com" || p0["client-fingerprint"] != "chrome" || p0["idle-session-check-interval"] != 30 {
		t.Fatalf("raw fields not preserved in GET export: %+v", p0)
	}
	if _, hasDialer := p0["dialer-proxy"]; hasDialer {
		t.Fatal("dialer-proxy should be stripped on export")
	}
	if len(parsed.Groups) != 1 || parsed.Groups[0].Name != "CustomGroup" {
		t.Fatalf("unexpected proxy-groups: %+v", parsed.Groups)
	}

	// POST exporting all nodes (no names, custom_only=false)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/clash", `{"group":"AllNodes"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/nodes/clash failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != "" {
		t.Fatalf("expected no Content-Disposition when download=false, got %q", cd)
	}
	if err := yaml.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("yaml unmarshal POST: %v", err)
	}
	if len(parsed.Proxies) != 2 {
		t.Fatalf("expected 2 proxies, got %d", len(parsed.Proxies))
	}
	p1 := parsed.Proxies[1]
	ro, ok := p1["reality-opts"].(map[string]interface{})
	if !ok || ro["public-key"] != "pk-xyz" || ro["short-id"] != "01ab" {
		t.Fatalf("reality-opts not preserved in POST export: %+v", p1)
	}
}
