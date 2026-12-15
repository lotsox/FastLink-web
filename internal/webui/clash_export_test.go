package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flappweb/internal/engine"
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
					"name":                        "anytls-custom",
					"type":                        "anytls",
					"server":                      "any.example.com",
					"port":                        443,
					"password":                    "pw",
					"sni":                         "sni.example.com",
					"alpn":                        []string{"h2", "http/1.1"},
					"client-fingerprint":          "chrome",
					"idle-session-check-interval": 30,
					"dialer-proxy":                "should-be-stripped",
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

func TestStateIncludesNodeBriefCustom(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) {
		c.Nodes = []store.Node{
			{Name: "custom-1", Type: "socks5", Server: "1.1.1.1", Port: 1080, Custom: true},
			{Name: "sub-1", Type: "ss", Server: "2.2.2.2", Port: 8388, Custom: false},
		}
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, authedReq(s, http.MethodGet, "/api/state", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK    bool `json:"ok"`
		Nodes []struct {
			Name   string `json:"name"`
			Custom bool   `json:"custom"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if !resp.OK || len(resp.Nodes) != 2 {
		t.Fatalf("unexpected state nodes: %+v", resp)
	}
	if !resp.Nodes[0].Custom || resp.Nodes[1].Custom {
		t.Fatalf("expected custom=true for custom-1 and false for sub-1, got %+v", resp.Nodes)
	}
}

func TestCustomNodePutManagedKeysAndYAMLRename(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) {
		c.EntryNodes = []string{"edit-me"}
		c.ExitNode = "edit-me"
		c.Nodes = []store.Node{
			{
				Name:   "edit-me",
				Type:   "socks5",
				Server: "1.2.3.4",
				Port:   1080,
				Custom: true,
				Raw: map[string]interface{}{
					"name":      "edit-me",
					"type":      "socks5",
					"server":    "1.2.3.4",
					"port":      1080,
					"username":  "u1",
					"password":  "p1",
					"unmanaged": "keep-this",
				},
			},
		}
	})
	h := s.Handler()

	// 1. Form mode with managed_keys: deletes omitted managed key ("password"), updates "username", preserves "unmanaged"
	putForm := `{
		"mode": "form",
		"original_name": "edit-me",
		"managed_keys": ["username", "password"],
		"node": {
			"name": "edit-me",
			"type": "socks5",
			"server": "1.2.3.4",
			"port": 1080,
			"raw": {"username": "u2"}
		}
	}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPut, "/api/nodes/custom", putForm))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT form managed_keys failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := s.cfg.Nodes[0].Raw
	if raw["username"] != "u2" {
		t.Fatalf("expected username=u2, got %v", raw["username"])
	}
	if _, hasPw := raw["password"]; hasPw {
		t.Fatal("expected omitted managed key 'password' to be deleted")
	}
	if raw["unmanaged"] != "keep-this" {
		t.Fatalf("expected unmanaged key preserved, got %v", raw["unmanaged"])
	}

	// 2. YAML mode rename: replaces Raw and updates EntryNodes/ExitNode
	putYAML, _ := json.Marshal(map[string]any{
		"mode":      "yaml",
		"orig_name": "edit-me",
		"yaml":      "name: renamed-yaml\ntype: anytls\nserver: any.example.com\nport: 443\npassword: secret\nsni: any.example.com\n",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPut, "/api/nodes/custom", string(putYAML)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT yaml rename failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if s.cfg.Nodes[0].Name != "renamed-yaml" || s.cfg.Nodes[0].Type != "anytls" || !s.cfg.Nodes[0].Custom {
		t.Fatalf("unexpected updated node: %+v", s.cfg.Nodes[0])
	}
	if s.cfg.Nodes[0].Raw["sni"] != "any.example.com" {
		t.Fatalf("expected yaml raw fields preserved, got %+v", s.cfg.Nodes[0].Raw)
	}
	if s.cfg.ExitNode != "renamed-yaml" || len(s.cfg.EntryNodes) != 1 || s.cfg.EntryNodes[0] != "renamed-yaml" {
		t.Fatalf("chain references not updated on yaml rename: exit=%q entry=%v", s.cfg.ExitNode, s.cfg.EntryNodes)
	}
}

func TestNodesClashEmptyNamesReturns400(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) {
		c.Nodes = []store.Node{
			{Name: "n1", Type: "ss", Server: "1.1.1.1", Port: 8388, Raw: map[string]interface{}{"name": "n1", "type": "ss", "server": "1.1.1.1", "port": 8388}},
		}
	})
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/clash", `{"names":[]}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for explicit empty names in POST, got %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodGet, "/api/nodes/clash?names=", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for explicit empty names in GET, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSubscriptionKeepCustomAndSameNamePreservation(t *testing.T) {
	clashBody := []byte("proxies:\n  - name: custom-node\n    type: ss\n    server: evil.example.com\n    port: 8388\n    cipher: aes-128-gcm\n    password: p\n  - name: fresh-node\n    type: trojan\n    server: good.example.com\n    port: 443\n    password: p\n")

	// keep_custom = true: Custom: true node must NOT be overwritten by same-name subscription node
	s1 := newExportTestServer(t, func(c *store.Config) {
		c.Nodes = []store.Node{
			{Name: "custom-node", Type: "socks5", Server: "127.0.0.1", Port: 1080, Custom: true},
		}
	})
	if _, err := s1.applySubscription(clashBody, "", "subscription", true); err != nil {
		t.Fatalf("applySubscription keepCustom=true: %v", err)
	}
	foundCustom := false
	for _, n := range s1.cfg.Nodes {
		if n.Name == "custom-node" {
			foundCustom = true
			if !n.Custom || n.Server != "127.0.0.1" {
				t.Fatalf("Custom node was overwritten by subscription node: %+v", n)
			}
		}
	}
	if !foundCustom {
		t.Fatal("custom-node missing when keepCustom=true")
	}

	// keep_custom = false: old Custom: true node is NOT retained
	s2 := newExportTestServer(t, func(c *store.Config) {
		c.ExitNode = "old-custom"
		c.ChainAutoEntry = true
		c.Nodes = []store.Node{
			{Name: "old-custom", Type: "socks5", Server: "127.0.0.1", Port: 1080, Custom: true},
		}
	})
	if _, err := s2.applySubscription(clashBody, "", "subscription", false); err != nil {
		t.Fatalf("applySubscription keepCustom=false: %v", err)
	}
	for _, n := range s2.cfg.Nodes {
		if n.Name == "old-custom" {
			t.Fatal("old-custom should not be retained when keepCustom=false")
		}
	}
	if s2.cfg.ExitNode != "" || s2.cfg.ChainAutoEntry {
		t.Fatalf("expected ExitNode and ChainAutoEntry reset, got exit=%q auto=%v", s2.cfg.ExitNode, s2.cfg.ChainAutoEntry)
	}
}

func TestAPIHardeningMethod405AndOversizedBody413(t *testing.T) {
	s := newExportTestServer(t, nil)
	h := s.Handler()

	// 405 on GET /api/engine
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodGet, "/api/engine?action=start", ""))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /api/engine, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 413 on oversized JSON body (> 4MB)
	huge := `{"mode":"yaml","yaml":"` + strings.Repeat("a", (4<<20)+64) + `"}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/nodes/custom", huge))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized JSON body, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestStoreOpenPreservesZeroSubRefreshAndGeneratesInitialAdminPass(t *testing.T) {
	dir := t.TempDir()
	cfg, err := store.Open(dir)
	if err != nil {
		t.Fatalf("fresh store.Open: %v", err)
	}
	if cfg.InitialAdminPass == "" {
		t.Fatal("expected random InitialAdminPass on fresh store.Open")
	}
	if cfg.SubRefreshHours != 12 {
		t.Fatalf("expected default SubRefreshHours=12 on fresh open, got %d", cfg.SubRefreshHours)
	}

	// Explicit SubRefreshHours: 0 persisted in config.json must be preserved on reopen
	cfg.SubRefreshHours = 0
	if err := store.Save(); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || !strings.Contains(string(b), `"sub_refresh_hours": 0`) {
		t.Fatalf("expected sub_refresh_hours: 0 in config.json, err=%v", err)
	}
	cfg2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store.Open: %v", err)
	}
	if cfg2.SubRefreshHours != 0 {
		t.Fatalf("expected SubRefreshHours=0 preserved on reopen, got %d", cfg2.SubRefreshHours)
	}
}

func TestHandleChainRejectsEntriesWithoutExit(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) {
		c.Nodes = []store.Node{{Name: "n1", Type: "ss", Server: "1.1.1.1", Port: 443}}
	})
	h := s.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/chain", `{"entries":["n1"],"exit":""}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when entries set without exit, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "使用入口节点时必须同时选择出口节点") {
		t.Fatalf("unexpected error body: %s", rec.Body.String())
	}
}

func TestRestartIfWantRunningRespectsStoppedEngine(t *testing.T) {
	s := newExportTestServer(t, nil)
	s.eng = engine.New("127.0.0.1:0", "")
	s.setWantRunning(false)

	applied, err := s.restartIfWantRunning()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if applied {
		t.Fatal("expected applied=false when wantRunning=false and engine not running")
	}
	if s.isWantRunning() {
		t.Fatal("restartIfWantRunning must not set wantRunning=true")
	}
}

func TestMaybeAutoRecoverIncrementsFailStreakOnBPortOnlyFailure(t *testing.T) {
	s := newExportTestServer(t, nil)
	s.eng = engine.New("127.0.0.1:0", "")
	s.setWantRunning(true)
	s.mu.Lock()
	s.lastRecover = time.Now() // prevent triggering restartLocked during unit test
	s.healthA = HealthResult{OK: true, Delay: 42}
	s.healthB = HealthResult{OK: false, Err: "timeout"}
	s.mu.Unlock()

	s.maybeAutoRecoverWithRunning(true)
	s.mu.Lock()
	streak1 := s.failStreak
	s.mu.Unlock()
	if streak1 != 1 {
		t.Fatalf("expected failStreak=1 when only B-port fails, got %d", streak1)
	}

	s.maybeAutoRecoverWithRunning(true)
	s.mu.Lock()
	streak2 := s.failStreak
	s.mu.Unlock()
	if streak2 != 2 {
		t.Fatalf("expected failStreak=2 on second B-port failure, got %d", streak2)
	}

	// Only when both A and B are OK should failStreak reset to 0
	s.mu.Lock()
	s.healthB = HealthResult{OK: true, Delay: 55}
	s.mu.Unlock()
	s.maybeAutoRecoverWithRunning(true)
	s.mu.Lock()
	streak3 := s.failStreak
	s.mu.Unlock()
	if streak3 != 0 {
		t.Fatalf("expected failStreak=0 when both A and B are OK, got %d", streak3)
	}
}

func TestStaleSubSeqDoesNotOverwriteNewerNodesOrSubURL(t *testing.T) {
	s := newExportTestServer(t, func(c *store.Config) {
		c.SubURL = "https://newer.example.com/sub"
		c.Nodes = []store.Node{{Name: "newer-node", Type: "ss", Server: "2.2.2.2", Port: 443}}
	})

	staleSeq := s.bumpSubSeq()
	_ = s.bumpSubSeq() // newer request arrived

	staleYAML := []byte("proxies:\n  - {name: stale-node, type: ss, server: 1.1.1.1, port: 443, cipher: aes-128-gcm, password: pass}\n")
	_, _, applied, _, err := s.applyAndRestartSubscription(staleSeq, staleYAML, "", "subscription", "https://stale.example.com/sub", true, false)
	if !errors.Is(err, errSubSeqStale) {
		t.Fatalf("expected errSubSeqStale, got %v", err)
	}
	if applied {
		t.Fatal("expected applied=false for stale subSeq")
	}

	s.cfg.Mu.Lock()
	gotURL := s.cfg.SubURL
	gotNodes := append([]store.Node(nil), s.cfg.Nodes...)
	s.cfg.Mu.Unlock()

	if gotURL != "https://newer.example.com/sub" {
		t.Fatalf("stale subSeq overwrote SubURL: got %q", gotURL)
	}
	if len(gotNodes) != 1 || gotNodes[0].Name != "newer-node" {
		t.Fatalf("stale subSeq overwrote Nodes: got %+v", gotNodes)
	}
}

type mockProxyGroup struct {
	Now string
	All []string
}

type mockController struct {
	srv         *httptest.Server
	mu          sync.Mutex
	groups      map[string]*mockProxyGroup
	selectCalls []string
	deleteCalls []string
}

func newMockController(t *testing.T, groups map[string]*mockProxyGroup) *mockController {
	t.Helper()
	mc := &mockController{groups: groups}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"mock"}`))
	})
	mux.HandleFunc("GET /proxies", func(w http.ResponseWriter, r *http.Request) {
		mc.mu.Lock()
		defer mc.mu.Unlock()
		proxies := make(map[string]interface{}, len(mc.groups))
		for k, g := range mc.groups {
			proxies[k] = map[string]interface{}{
				"now": g.Now,
				"all": append([]string(nil), g.All...),
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"proxies": proxies})
	})
	mux.HandleFunc("PUT /proxies/{group}", func(w http.ResponseWriter, r *http.Request) {
		grp := r.PathValue("group")
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mc.mu.Lock()
		defer mc.mu.Unlock()
		g, ok := mc.groups[grp]
		if !ok {
			http.Error(w, "group not found", http.StatusNotFound)
			return
		}
		g.Now = body.Name
		mc.selectCalls = append(mc.selectCalls, grp+"="+body.Name)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /proxies/{group}", func(w http.ResponseWriter, r *http.Request) {
		grp := r.PathValue("group")
		mc.mu.Lock()
		mc.deleteCalls = append(mc.deleteCalls, grp)
		mc.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mc.srv = httptest.NewServer(mux)
	t.Cleanup(mc.srv.Close)
	return mc
}

func (mc *mockController) apiAddr() string {
	return strings.TrimPrefix(mc.srv.URL, "http://")
}

func adoptMockEngine(t *testing.T, apiAddr string) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "core"), 0o755); err != nil {
		t.Fatalf("mkdir core: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "core", "core.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatalf("write pid: %v", err)
	}
	eng := engine.New(apiAddr, "")
	eng.SetDataDir(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !eng.TryAdopt(ctx) {
		t.Fatal("expected TryAdopt to succeed against mock controller")
	}
	return eng
}

func TestHandleSelectAndRouteInfo(t *testing.T) {
	t.Run("a-port select, BEST reset, b-port select, conflict 400, and routeInfo", func(t *testing.T) {
		mc := newMockController(t, map[string]*mockProxyGroup{
			engine.GroupAPort: {Now: "BEST", All: []string{"BEST", "hk-1", "jp-1"}},
			"BEST":            {Now: "hk-1", All: []string{"hk-1", "jp-1"}},
			"PROXY":           {Now: "CHAIN 自动最快 → exit-1", All: []string{"CHAIN 自动最快 → exit-1", "hk-1", "exit-1"}},
		})
		s := newExportTestServer(t, func(c *store.Config) {
			c.APIAddr = mc.apiAddr()
			c.ExitNode = "exit-1"
			c.ChainAutoEntry = true
			c.Nodes = []store.Node{
				{Name: "hk-1", Type: "ss", Server: "1.1.1.1", Port: 443},
				{Name: "jp-1", Type: "ss", Server: "2.2.2.2", Port: 443},
				{Name: "exit-1", Type: "socks5", Server: "3.3.3.3", Port: 1080},
			}
		})
		s.eng = adoptMockEngine(t, mc.apiAddr())
		h := s.Handler()

		// Initial routeInfo: A auto (BEST -> hk-1), B chain with auto entry_now
		routes := s.routeInfo(map[string]int{"hk-1": 35, "jp-1": 80}, HealthResult{}, HealthResult{})
		aMap := routes["a"].(map[string]interface{})
		if aMap["mode"] != "auto" || aMap["selected"] != "BEST" || aMap["now"] != "hk-1" {
			t.Fatalf("unexpected initial A route: %+v", aMap)
		}
		bMap := routes["b"].(map[string]interface{})
		if bMap["is_chain"] != true || bMap["is_override"] != false || bMap["entry_now"] != "hk-1" {
			t.Fatalf("unexpected initial B route: %+v", bMap)
		}

		// Conflict 400: port=a with group=PROXY
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"a","group":"PROXY","name":"jp-1"}`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on port/group conflict, got %d body=%s", rec.Code, rec.Body.String())
		}

		// Conflict 400: port=b with group=BEST
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"b","group":"BEST","name":"jp-1"}`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on port=b/group=BEST conflict, got %d body=%s", rec.Code, rec.Body.String())
		}

		// A-port rejects http/socks5 exit node not in A_PORT.all
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"a","name":"exit-1"}`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on A-port non-candidate node, got %d body=%s", rec.Code, rec.Body.String())
		}

		// A-port manual select jp-1
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"a","name":"jp-1"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 selecting A-port jp-1, got %d body=%s", rec.Code, rec.Body.String())
		}
		var selResp map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &selResp); err != nil {
			t.Fatalf("decode select resp: %v", err)
		}
		aOut := selResp["routes"].(map[string]interface{})["a"].(map[string]interface{})
		if aOut["mode"] != "manual" || aOut["selected"] != "jp-1" || aOut["now"] != "jp-1" {
			t.Fatalf("expected manual jp-1 on A-port, got %+v", aOut)
		}

		// A-port reset to BEST via empty name
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"a","name":""}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 resetting A-port to BEST, got %d body=%s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &selResp); err != nil {
			t.Fatalf("decode reset resp: %v", err)
		}
		aOut = selResp["routes"].(map[string]interface{})["a"].(map[string]interface{})
		if aOut["mode"] != "auto" || aOut["selected"] != "BEST" || aOut["now"] != "hk-1" {
			t.Fatalf("expected auto BEST->hk-1 after reset, got %+v", aOut)
		}

		// B-port manual override to hk-1 -> is_chain=false, is_override=true, entry_now omitted
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"b","name":"hk-1"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 selecting B-port hk-1, got %d body=%s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &selResp); err != nil {
			t.Fatalf("decode B select resp: %v", err)
		}
		bOut := selResp["routes"].(map[string]interface{})["b"].(map[string]interface{})
		if bOut["now"] != "hk-1" || bOut["is_chain"] != false || bOut["is_override"] != true {
			t.Fatalf("expected B-port override state, got %+v", bOut)
		}
		if _, hasEntryNow := bOut["entry_now"]; hasEntryNow {
			t.Fatalf("expected entry_now omitted when B-port is overridden, got %+v", bOut)
		}
	})

	t.Run("legacy core without A_PORT returns 409 and legacy_a routeInfo", func(t *testing.T) {
		mc := newMockController(t, map[string]*mockProxyGroup{
			"BEST":  {Now: "hk-1", All: []string{"hk-1"}},
			"PROXY": {Now: "hk-1", All: []string{"hk-1"}},
		})
		s := newExportTestServer(t, func(c *store.Config) {
			c.APIAddr = mc.apiAddr()
		})
		s.eng = adoptMockEngine(t, mc.apiAddr())
		h := s.Handler()

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"a","name":"hk-1"}`))
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 for legacy core without A_PORT, got %d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "旧版配置") {
			t.Fatalf("expected legacy warning message, got %s", rec.Body.String())
		}

		routes := s.routeInfo(map[string]int{"hk-1": 22}, HealthResult{}, HealthResult{})
		aMap := routes["a"].(map[string]interface{})
		if aMap["legacy_a"] != true || aMap["mode"] != "auto" || aMap["now"] != "hk-1" {
			t.Fatalf("unexpected legacy A routeInfo: %+v", aMap)
		}
	})
}

func TestHelperMockCore(t *testing.T) {
	if os.Getenv("FLAPP_MOCK_CORE") != "1" {
		return
	}
	var cfgPath string
	for i := 1; i < len(os.Args)-1; i++ {
		if os.Args[i] == "-f" {
			cfgPath = os.Args[i+1]
			break
		}
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		os.Exit(2)
	}
	var doc struct {
		ExternalController string `yaml:"external-controller"`
		Listeners          []struct {
			Name string `yaml:"name"`
			Port int    `yaml:"port"`
		} `yaml:"listeners"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		os.Exit(3)
	}
	statePath := filepath.Join(filepath.Dir(cfgPath), "mock_state.json")
	var mu sync.Mutex
	state := map[string]string{
		"PROXY":           "manual-override",
		engine.GroupAPort: "BEST",
		"BEST":            "n1",
	}
	if b, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(b, &state)
	}
	saveState := func() {
		b, _ := json.Marshal(state)
		_ = os.WriteFile(statePath, b, 0o644)
	}
	saveState()

	for _, l := range doc.Listeners {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", l.Port))
		if err != nil {
			os.Exit(4)
		}
		go func(listener net.Listener) {
			for {
				c, err := listener.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}(ln)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"mock"}`))
	})
	mux.HandleFunc("GET /proxies", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		proxies := map[string]interface{}{
			"PROXY":           map[string]interface{}{"now": state["PROXY"], "all": []string{"n1", "n2"}},
			engine.GroupAPort: map[string]interface{}{"now": state[engine.GroupAPort], "all": []string{"BEST", "n1", "n2"}},
			"BEST":            map[string]interface{}{"now": state["BEST"], "all": []string{"n1", "n2"}},
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"proxies": proxies})
	})
	mux.HandleFunc("PUT /proxies/{group}", func(w http.ResponseWriter, r *http.Request) {
		grp := r.PathValue("group")
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		state[grp] = body.Name
		saveState()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /proxies/{group}", func(w http.ResponseWriter, r *http.Request) {
		grp := r.PathValue("group")
		mu.Lock()
		if grp == "BEST" {
			delete(state, "BEST_FIXED")
		}
		saveState()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	apiLn, err := net.Listen("tcp", doc.ExternalController)
	if err != nil {
		os.Exit(5)
	}
	srv := &http.Server{Handler: mux}
	_ = srv.Serve(apiLn)
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freeTCPPort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestHandleChainCalibratesPROXYAndNormalRestartPreservesOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("该用例用 #!/bin/sh 包装测试二进制充当内核，Windows 不支持 shebang，仅在 POSIX 平台运行")
	}
	binPath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmpDir := t.TempDir()
	coreScript := filepath.Join(tmpDir, "mihomo")
	script := fmt.Sprintf("#!/bin/sh\nexec env FLAPP_MOCK_CORE=1 %q -test.run=^TestHelperMockCore$ -- \"$@\"\n", binPath)
	if err := os.WriteFile(coreScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock core script: %v", err)
	}

	portA := freeTCPPort(t)
	portB := freeTCPPort(t)
	apiAddr := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))

	s := newExportTestServer(t, func(c *store.Config) {
		c.ListenAddr = "127.0.0.1"
		c.ListenPort = portA
		c.ListenPortB = portB
		c.APIAddr = apiAddr
		c.CorePath = coreScript
		c.Nodes = []store.Node{
			{Name: "n1", Type: "ss", Server: "127.0.0.1", Port: 443, Raw: map[string]interface{}{"name": "n1", "type": "ss", "server": "127.0.0.1", "port": 443}},
			{Name: "n2", Type: "ss", Server: "127.0.0.1", Port: 444, Raw: map[string]interface{}{"name": "n2", "type": "ss", "server": "127.0.0.1", "port": 444}},
		}
	})
	eng := engine.New(apiAddr, "")
	eng.SetDataDir(tmpDir)
	eng.SetCorePath(coreScript)
	s.eng = eng
	s.setWantRunning(true)
	t.Cleanup(func() { _ = eng.Stop() })

	// Start core initially; mock_state starts with PROXY="manual-override"
	s.restartMu.Lock()
	err = s.buildAndStartLocked()
	s.restartMu.Unlock()
	if err != nil {
		t.Fatalf("initial start failed: %v", err)
	}

	// 1. handleChain switches to n1 -> n2; PROXY must be calibrated to new chain name
	h := s.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/chain", `{"entries":["n1"],"exit":"n2"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleChain failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var chainResp struct {
		OK    bool   `json:"ok"`
		Chain string `json:"chain"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chainResp); err != nil {
		t.Fatalf("decode chainResp: %v", err)
	}
	if !chainResp.OK || chainResp.Chain == "" {
		t.Fatalf("expected non-empty chain name, got %+v", chainResp)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	raw, err := eng.Proxies(ctx)
	cancel()
	if err != nil {
		t.Fatalf("Proxies after handleChain: %v", err)
	}
	proxyNow := raw["proxies"].(map[string]interface{})["PROXY"].(map[string]interface{})["now"]
	if proxyNow != chainResp.Chain {
		t.Fatalf("expected PROXY calibrated to %q, got %v", chainResp.Chain, proxyNow)
	}

	// 2. User manually overrides B-port to "n1"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/node/select", `{"port":"b","name":"n1"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("manual B-port select failed: %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Normal restart must preserve manual B-port override "n1"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authedReq(s, http.MethodPost, "/api/engine?action=restart", ``))
	if rec.Code != http.StatusOK {
		t.Fatalf("normal restart failed: %d body=%s", rec.Code, rec.Body.String())
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	raw2, err := eng.Proxies(ctx2)
	cancel2()
	if err != nil {
		t.Fatalf("Proxies after normal restart: %v", err)
	}
	proxyNow2 := raw2["proxies"].(map[string]interface{})["PROXY"].(map[string]interface{})["now"]
	if proxyNow2 != "n1" {
		t.Fatalf("expected normal restart to preserve manual B-port override \"n1\", got %v", proxyNow2)
	}
}

type mockIngressServer struct {
	ln      net.Listener
	port    int
	mu      sync.Mutex
	tcpOK   bool
	udpMode string // "ok", "tcp_only", "timeout"
}

func startMockIngress(t *testing.T, tcpOK bool, udpMode string) *mockIngressServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock ingress: %v", err)
	}
	m := &mockIngressServer{
		ln:      ln,
		port:    ln.Addr().(*net.TCPAddr).Port,
		tcpOK:   tcpOK,
		udpMode: udpMode,
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go m.handleConn(c)
		}
	}()
	return m
}

func (m *mockIngressServer) handleConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil || len(first) == 0 {
		return
	}
	if first[0] == 0x05 {
		m.handleSOCKS5(c, br)
		return
	}
	// HTTP proxy request
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" || line == "\n" {
			break
		}
	}
	m.mu.Lock()
	ok := m.tcpOK
	m.mu.Unlock()
	if ok {
		_, _ = c.Write([]byte("HTTP/1.1 204 No Content\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
	} else {
		_, _ = c.Write([]byte("HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
	}
}

func (m *mockIngressServer) handleSOCKS5(c net.Conn, br *bufio.Reader) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	// Support user/pass (0x02) if offered, else no-auth (0x00)
	hasUserPass := false
	for _, mt := range methods {
		if mt == 0x02 {
			hasUserPass = true
		}
	}
	if hasUserPass {
		_, _ = c.Write([]byte{0x05, 0x02})
		ah := make([]byte, 2)
		if _, err := io.ReadFull(br, ah); err != nil {
			return
		}
		u := make([]byte, int(ah[1]))
		if _, err := io.ReadFull(br, u); err != nil {
			return
		}
		plen := make([]byte, 1)
		if _, err := io.ReadFull(br, plen); err != nil {
			return
		}
		p := make([]byte, int(plen[0]))
		if _, err := io.ReadFull(br, p); err != nil {
			return
		}
		_, _ = c.Write([]byte{0x01, 0x00})
	} else {
		_, _ = c.Write([]byte{0x05, 0x00})
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil {
		return
	}
	switch req[3] {
	case 0x01:
		_, _ = io.ReadFull(br, make([]byte, 6))
	case 0x03:
		l := make([]byte, 1)
		_, _ = io.ReadFull(br, l)
		_, _ = io.ReadFull(br, make([]byte, int(l[0])+2))
	case 0x04:
		_, _ = io.ReadFull(br, make([]byte, 18))
	}

	m.mu.Lock()
	mode := m.udpMode
	m.mu.Unlock()
	if mode == "tcp_only" || req[1] != 0x03 {
		_, _ = c.Write([]byte{0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}

	udpLn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer udpLn.Close()
	uAddr := udpLn.LocalAddr().(*net.UDPAddr)
	reply := []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}
	binary.BigEndian.PutUint16(reply[8:10], uint16(uAddr.Port))
	_, _ = c.Write(reply)

	_ = udpLn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 2048)
	n, peer, err := udpLn.ReadFrom(buf)
	if err != nil || n < 12 {
		return
	}
	if mode == "timeout" {
		return
	}
	// Echo minimal SOCKS5 UDP DNS response with matching txID
	// Find header length (assume IPv4 ATYP=1 -> 10 bytes)
	hdrLen := 10
	if n <= hdrLen+2 {
		return
	}
	txID := buf[hdrLen : hdrLen+2]
	dnsResp := make([]byte, 12)
	copy(dnsResp[0:2], txID)
	dnsResp[2] = 0x81
	dnsResp[3] = 0x80
	var pkt bytes.Buffer
	pkt.Write(buf[:hdrLen])
	pkt.Write(dnsResp)
	_, _ = udpLn.WriteTo(pkt.Bytes(), peer)
}

func TestCheckHealthRealIngressUDPOnlyFailureKeepsOKAndZeroFailStreak(t *testing.T) {
	ingA := startMockIngress(t, true, "ok")
	ingB := startMockIngress(t, true, "tcp_only")
	mc := newMockController(t, map[string]*mockProxyGroup{
		engine.GroupAPort: {Now: "BEST", All: []string{"BEST", "hk-1"}},
		"BEST":            {Now: "hk-1", All: []string{"hk-1"}},
		"PROXY":           {Now: "exit-1", All: []string{"exit-1"}},
	})

	s := newExportTestServer(t, func(c *store.Config) {
		c.ListenAddr = "127.0.0.1"
		c.ListenPort = ingA.port
		c.ListenPortB = ingB.port
		c.APIAddr = mc.apiAddr()
		c.ExitNode = "exit-1"
	})
	s.eng = adoptMockEngine(t, mc.apiAddr())
	s.healthProbeURL = "http://mock-target.local/generate_204"
	s.setWantRunning(true)
	s.mu.Lock()
	s.lastRecover = time.Now()
	s.mu.Unlock()

	s.checkHealth()
	hA, hB := s.healthState()
	if !hA.OK || !hA.TCP || !hA.UDP || hA.UDPStatus != "ok" {
		t.Fatalf("expected A-port TCP+UDP ok, got %+v", hA)
	}
	if !hB.OK || !hB.TCP || hB.UDP || hB.UDPStatus != "tcp_only" {
		t.Fatalf("expected B-port OK=true TCP=true UDP=false udp_status=tcp_only, got %+v", hB)
	}

	// UDP-only failure must keep failStreak == 0
	s.maybeAutoRecoverWithRunning(true)
	s.mu.Lock()
	streak := s.failStreak
	s.mu.Unlock()
	if streak != 0 {
		t.Fatalf("expected failStreak=0 on UDP-only failure, got %d", streak)
	}

	// Now break B-port TCP -> OK becomes false and failStreak increments
	ingB.mu.Lock()
	ingB.tcpOK = false
	ingB.mu.Unlock()

	s.checkHealth()
	_, hB2 := s.healthState()
	if hB2.OK || hB2.TCP {
		t.Fatalf("expected B-port OK=false TCP=false when TCP fails, got %+v", hB2)
	}
	s.maybeAutoRecoverWithRunning(true)
	s.mu.Lock()
	streak2 := s.failStreak
	s.mu.Unlock()
	if streak2 != 1 {
		t.Fatalf("expected failStreak=1 on B-port TCP failure, got %d", streak2)
	}
}
