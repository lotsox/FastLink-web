package webui

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
	defaultExportName = "Flapp"
	exportSocks5Type  = "socks5"
	exportHTTPType    = "http"
)

var clashDomain = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?\.?$`)

// exportNode 是订阅里的一个代理条目。socks5 带 udp，客户端可走 UDP
// （mihomo 的 mixed 入口同时接受 HTTP 与 SOCKS5）。
type exportNode struct {
	Name     string `yaml:"name"`
	Type     string `yaml:"type"`
	Server   string `yaml:"server"`
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	UDP      bool   `yaml:"udp,omitempty"`
}

type exportTarget struct {
	Port   int
	Label  string // 端口标签：A / B
	Server string
	User   string
	Pass   string
	Name   string
}

// exportInfo 给 /api/state 用：前端据此决定按钮可用性
func exportInfo() map[string]any {
	key, name, a, b := store.ExportState()
	if name == "" {
		name = defaultExportName
	}
	return map[string]any{"enabled_a": key != "" && a, "enabled_b": key != "" && b, "name": name}
}

// exportPort 校验端口参数
func normalizeExportPort(p string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "a", "7890":
		return "a", true
	case "b", "7891":
		return "b", true
	}
	return "", false
}

// exportTarget 根据 PublicHost / 请求 Host 和端口配置组装目标
func (s *Server) exportTarget(port, requestHost string) (exportTarget, bool) {
	cfg := s.cfg
	cfg.Mu.Lock()
	label := "A"
	listenPort := cfg.ListenPort
	if port == "b" {
		label = "B"
		listenPort = cfg.ListenPortB
	}
	host := strings.TrimSpace(cfg.PublicHost)
	user, pass := cfg.AuthUser, cfg.AuthPass
	name := strings.TrimSpace(cfg.ExportName)
	cfg.Mu.Unlock()

	if host == "" {
		host = requestHost
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() {
			return exportTarget{}, false
		}
	} else if !clashDomain.MatchString(host) {
		return exportTarget{}, false
	}
	if listenPort < 1 || listenPort > 65535 || user == "" || pass == "" {
		return exportTarget{}, false
	}
	if name == "" {
		name = defaultExportName
	}
	return exportTarget{Port: listenPort, Label: label, Server: host, User: user, Pass: pass, Name: name}, true
}

func (t exportTarget) nodes() []exportNode {
	base := fmt.Sprintf("%s %s口", t.Name, t.Label)
	return []exportNode{
		{Name: base + " · SOCKS5", Type: exportSocks5Type, Server: t.Server, Port: t.Port,
			Username: t.User, Password: t.Pass, UDP: true},
		{Name: base + " · HTTP", Type: exportHTTPType, Server: t.Server, Port: t.Port,
			Username: t.User, Password: t.Pass},
	}
}

func (t exportTarget) groupName() string { return fmt.Sprintf("%s %s口", t.Name, t.Label) }

// exportToken 由密钥 + 端口 + 账号口令派生；改口令或换密钥都会让旧链接失效。
func exportToken(key, port string, t exportTarget) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = fmt.Fprintf(mac, "flapp-sub-export-v2:%s:%q:%q:%d", port, t.User, t.Pass, t.Port)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// handleClashExportLink 管理订阅链接：POST 开启并返回路径，DELETE 撤销。
func (s *Server) handleClashExportLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var (
		port   string
		ok     bool
		name   string
		target exportTarget
	)
	switch r.Method {
	case http.MethodPost, http.MethodDelete:
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "请使用 JSON 请求"})
			return
		}
		var in struct {
			Port string `json:"port"`
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
			return
		}
		port, ok = normalizeExportPort(in.Port)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "端口只能是 a 或 b"})
			return
		}
		name = strings.TrimSpace(in.Name)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "请求方法不支持"})
		return
	}

	if r.Method == http.MethodDelete {
		if _, err := store.SetExport(port, false, name); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "撤销订阅链接失败"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	if target, ok = s.exportTarget(port, r.Host); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请先在「代理入口」设置有效的对外地址、端口和鉴权"})
		return
	}
	key, err := store.SetExport(port, true, name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存订阅链接失败"})
		return
	}
	// 名字可能刚被更新，重新取一次目标
	if target, ok = s.exportTarget(port, r.Host); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "配置不完整"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"path": fmt.Sprintf("/sub/%s/%s", port, exportToken(key, port, target)),
		"name": target.groupName(),
	})
}

// handleClashExport 输出 Clash 配置。凭据在 URL 路径里，不依赖后台会话。
func (s *Server) handleClashExport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	port, ok := normalizeExportPort(r.PathValue("port"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	key, _, enabledA, enabledB := store.ExportState()
	if key == "" || (port == "a" && !enabledA) || (port == "b" && !enabledB) {
		http.NotFound(w, r)
		return
	}
	target, ok := s.exportTarget(port, r.Host)
	if !ok || !hmac.Equal([]byte(r.PathValue("token")), []byte(exportToken(key, port, target))) {
		http.NotFound(w, r)
		return
	}

	nodes := target.nodes()
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.Name)
	}
	doc := map[string]any{
		"mode":    "rule",
		"proxies": nodes,
		"proxy-groups": []map[string]any{{
			"name":    target.groupName(),
			"type":    "select",
			"proxies": names,
		}},
		"rules": []string{"MATCH," + target.groupName()},
	}
	body, err := yaml.Marshal(doc)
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
