package webui

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"

	"flappweb/internal/store"
	"gopkg.in/yaml.v3"
)

const (
	clashANodeName  = "A 口 · 自动选线"
	clashAGroupName = "Flapp A"
)

var clashDomain = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?\.?$`)

type clashAProxy struct {
	Name     string `yaml:"name"`
	Type     string `yaml:"type"`
	Server   string `yaml:"server"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

func (s *Server) handleClashAExportLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodPost:
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "请使用 JSON 请求"})
			return
		}
		proxy, ok := s.clashAProxy(r.Host)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请先在「代理入口」设置有效的对外地址、A 口端口和鉴权"})
			return
		}
		key, err := store.SetClashAExport(true)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存订阅链接失败"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": "/sub/" + clashAToken(key, proxy)})
	case http.MethodDelete:
		if _, err := store.SetClashAExport(false); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "撤销订阅链接失败"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "请求方法不支持"})
	}
}

func (s *Server) handleClashAExport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	key := store.ClashAExportKey()
	if key == "" {
		http.NotFound(w, r)
		return
	}
	proxy, ok := s.clashAProxy(r.Host)
	if !ok || !hmac.Equal([]byte(r.PathValue("token")), []byte(clashAToken(key, proxy))) {
		http.NotFound(w, r)
		return
	}

	body, err := yaml.Marshal(map[string]any{
		"mode":    "rule",
		"proxies": []clashAProxy{proxy},
		"proxy-groups": []map[string]any{{
			"name":    clashAGroupName,
			"type":    "select",
			"proxies": []string{proxy.Name},
		}},
		"rules": []string{"MATCH," + clashAGroupName},
	})
	if err != nil {
		http.Error(w, "订阅生成失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) clashAProxy(requestHost string) (clashAProxy, bool) {
	cfg := s.cfg
	cfg.Mu.Lock()
	defer cfg.Mu.Unlock()

	host := strings.TrimSpace(cfg.PublicHost)
	if host == "" {
		host = requestHost
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() {
			return clashAProxy{}, false
		}
	} else if !clashDomain.MatchString(host) {
		return clashAProxy{}, false
	}
	if cfg.ListenPort < 1 || cfg.ListenPort > 65535 || cfg.AuthUser == "" || cfg.AuthPass == "" {
		return clashAProxy{}, false
	}
	return clashAProxy{
		Name: clashANodeName, Type: "http", Server: host, Port: cfg.ListenPort,
		Username: cfg.AuthUser, Password: cfg.AuthPass,
	}, true
}

// 更新代理账号或口令后，旧链接无法下载含新凭据的配置。
func clashAToken(key string, proxy clashAProxy) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "flapp-clash-a:%q:%q", proxy.Username, proxy.Password)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
