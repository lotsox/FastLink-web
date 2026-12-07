package webui

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"

	"flappweb/internal/store"
	"flappweb/internal/subparse"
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
	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"`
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
	key, name, _, _, _, _, _, a, b := store.ExportConfig()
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
	_, rawName, user, pass, publicHost, portA, portB, _, _ := store.ExportConfig()
	label := "A"
	listenPort := portA
	if port == "b" {
		label = "B"
		listenPort = portB
	}
	host := strings.TrimSpace(publicHost)
	name := strings.TrimSpace(rawName)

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
	if listenPort < 1 || listenPort > 65535 || (user == "") != (pass == "") {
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
		if !checkSameOrigin(w, r) {
			return
		}
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "请使用 JSON 请求"})
			return
		}
		var in struct {
			Port string `json:"port"`
			Name string `json:"name"`
		}
		if !decodeJSONBody(w, r, &in) {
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

type customNodePayload struct {
	Name   string                 `json:"name"`
	Type   string                 `json:"type"`
	Server string                 `json:"server"`
	Port   int                    `json:"port"`
	Raw    map[string]interface{} `json:"raw"`
}

func cloneRawMap(src map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	if len(src) > 0 {
		if b, err := json.Marshal(src); err == nil {
			_ = json.Unmarshal(b, &out)
		}
	}
	return out
}

func buildCustomNode(p customNodePayload) (store.Node, error) {
	name := strings.TrimSpace(p.Name)
	typ := strings.TrimSpace(p.Type)
	server := strings.TrimSpace(p.Server)
	if name == "" {
		return store.Node{}, fmt.Errorf("节点名称不能为空")
	}
	if typ == "" {
		return store.Node{}, fmt.Errorf("节点类型不能为空")
	}
	if server == "" {
		return store.Node{}, fmt.Errorf("服务器地址不能为空")
	}
	if p.Port < 1 || p.Port > 65535 {
		return store.Node{}, fmt.Errorf("端口必须在 1-65535 之间")
	}
	raw := cloneRawMap(p.Raw)
	raw["name"] = name
	raw["type"] = typ
	raw["server"] = server
	raw["port"] = p.Port
	return store.Node{
		Name:   name,
		Type:   typ,
		Server: server,
		Port:   p.Port,
		Custom: true,
		Raw:    raw,
	}, nil
}

func parseCustomYAML(text string) ([]store.Node, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, fmt.Errorf("YAML 内容不能为空")
	}
	if nodes, _, err := subparse.ParseClash([]byte(trimmed)); err == nil && len(nodes) > 0 {
		return nodes, nil
	}
	var list []map[string]interface{}
	if err := yaml.Unmarshal([]byte(trimmed), &list); err == nil && len(list) > 0 {
		if wrapped, err := yaml.Marshal(map[string]interface{}{"proxies": list}); err == nil {
			if nodes, _, err := subparse.ParseClash(wrapped); err == nil && len(nodes) > 0 {
				return nodes, nil
			}
		}
	}
	var single map[string]interface{}
	if err := yaml.Unmarshal([]byte(trimmed), &single); err == nil && len(single) > 0 {
		if _, hasProxies := single["proxies"]; !hasProxies {
			if wrapped, err := yaml.Marshal(map[string]interface{}{"proxies": []map[string]interface{}{single}}); err == nil {
				if nodes, _, err := subparse.ParseClash(wrapped); err == nil && len(nodes) > 0 {
					return nodes, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("未能从 YAML 解析出有效节点")
}

func uniqueNodeName(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s#%d", base, i)
		if !used[cand] {
			return cand
		}
	}
}

func (s *Server) restartIfRunning(baseMsg string) string {
	if s.eng == nil || !s.eng.Status().Running {
		return baseMsg
	}
	if err := s.restart(); err != nil {
		return baseMsg + "，但重启内核失败: " + err.Error()
	}
	return baseMsg + "并重启内核"
}

// handleCustomNode 管理用户自定义节点：POST 新增（表单/分享链接/YAML），PUT 编辑，DELETE 删除。
func (s *Server) handleCustomNode(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		if !checkSameOrigin(w, r) {
			return
		}
		s.handleCustomNodePost(w, r)
	case http.MethodPut:
		if !checkSameOrigin(w, r) {
			return
		}
		s.handleCustomNodePut(w, r)
	case http.MethodDelete:
		if !checkSameOrigin(w, r) {
			return
		}
		s.handleCustomNodeDelete(w, r)
	default:
		w.Header().Set("Allow", "POST, PUT, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "请求方法不支持"})
	}
}

func (s *Server) handleCustomNodePost(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode  string            `json:"mode"`
		Node  customNodePayload `json:"node"`
		Links string            `json:"links"`
		YAML  string            `json:"yaml"`
		Text  string            `json:"text"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" && strings.TrimSpace(in.Node.Name) != "" {
		mode = "form"
	}

	var parsed []store.Node
	switch mode {
	case "form":
		n, err := buildCustomNode(in.Node)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		parsed = []store.Node{n}
	case "links":
		linksText := in.Links
		if strings.TrimSpace(linksText) == "" {
			linksText = in.Text
		}
		nodes, errs := subparse.ParseShareLinks(linksText)
		if len(nodes) == 0 {
			errMsg := "未解析到任何有效节点"
			if len(errs) > 0 {
				errMsg += ": " + strings.Join(errs, "; ")
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": errMsg})
			return
		}
		parsed = nodes
	case "yaml":
		yamlText := in.YAML
		if strings.TrimSpace(yamlText) == "" {
			yamlText = in.Text
		}
		nodes, err := parseCustomYAML(yamlText)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		parsed = nodes
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的导入模式"})
		return
	}

	s.cfg.Mu.Lock()
	used := make(map[string]bool, len(s.cfg.Nodes))
	for _, n := range s.cfg.Nodes {
		used[n.Name] = true
	}
	added := make([]store.Node, 0, len(parsed))
	for _, n := range parsed {
		n.Custom = true
		if mode == "form" {
			if used[n.Name] {
				s.cfg.Mu.Unlock()
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "节点名称已存在: " + n.Name})
				return
			}
		} else {
			n.Name = uniqueNodeName(n.Name, used)
			if n.Raw == nil {
				n.Raw = map[string]interface{}{}
			}
			n.Raw["name"] = n.Name
		}
		used[n.Name] = true
		added = append(added, n)
	}
	s.cfg.Nodes = append(s.cfg.Nodes, added...)
	total := len(s.cfg.Nodes)
	s.cfg.Mu.Unlock()

	if err := store.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存配置失败: " + err.Error()})
		return
	}
	msg := s.restartIfRunning(fmt.Sprintf("已添加 %d 个自定义节点", len(added)))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"added":   len(added),
		"nodes":   added,
		"total":   total,
		"message": msg,
	})
}

func (s *Server) handleCustomNodePut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode         string            `json:"mode"`
		OrigName     string            `json:"orig_name"`
		OriginalName string            `json:"original_name"`
		Node         customNodePayload `json:"node"`
		ManagedKeys  []string          `json:"managed_keys"`
		YAML         string            `json:"yaml"`
		Text         string            `json:"text"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	origName := strings.TrimSpace(in.OrigName)
	if origName == "" {
		origName = strings.TrimSpace(in.OriginalName)
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		if strings.TrimSpace(in.Node.Name) == "" && (strings.TrimSpace(in.YAML) != "" || strings.TrimSpace(in.Text) != "") {
			mode = "yaml"
		} else {
			mode = "form"
		}
	}

	var (
		parsedNode store.Node
		err        error
	)
	switch mode {
	case "form":
		parsedNode, err = buildCustomNode(in.Node)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	case "yaml":
		yamlText := in.YAML
		if strings.TrimSpace(yamlText) == "" {
			yamlText = in.Text
		}
		nodes, perr := parseCustomYAML(yamlText)
		if perr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": perr.Error()})
			return
		}
		if len(nodes) != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "YAML 模式下请提供单个节点"})
			return
		}
		parsedNode = nodes[0]
		parsedNode.Custom = true
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的编辑模式"})
		return
	}

	if origName == "" {
		origName = parsedNode.Name
	}

	s.cfg.Mu.Lock()
	idx := -1
	for i, n := range s.cfg.Nodes {
		if n.Name == origName {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.cfg.Mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "节点不存在"})
		return
	}
	if origName != parsedNode.Name {
		for i, n := range s.cfg.Nodes {
			if i != idx && n.Name == parsedNode.Name {
				s.cfg.Mu.Unlock()
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "节点名称已存在: " + parsedNode.Name})
				return
			}
		}
		for i, e := range s.cfg.EntryNodes {
			if e == origName {
				s.cfg.EntryNodes[i] = parsedNode.Name
			}
		}
		if s.cfg.ExitNode == origName {
			s.cfg.ExitNode = parsedNode.Name
		}
	}

	updated := parsedNode
	if mode == "form" {
		existing := s.cfg.Nodes[idx]
		merged := cloneRawMap(existing.Raw)
		if len(in.ManagedKeys) > 0 {
			for _, k := range in.ManagedKeys {
				if v, ok := in.Node.Raw[k]; ok {
					merged[k] = v
				} else {
					delete(merged, k)
				}
			}
		} else {
			for k, v := range in.Node.Raw {
				merged[k] = v
			}
		}
		merged["name"] = updated.Name
		merged["type"] = updated.Type
		merged["server"] = updated.Server
		merged["port"] = updated.Port
		updated.Raw = merged
	}
	s.cfg.Nodes[idx] = updated
	s.cfg.Mu.Unlock()

	if err := store.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存配置失败: " + err.Error()})
		return
	}
	msg := s.restartIfRunning("已更新节点")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "node": updated})
}

func (s *Server) handleCustomNodeDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" && r.Body != nil {
		var in struct {
			Name string `json:"name"`
		}
		if err := requireBody(r, &in); err != nil {
			if errors.Is(err, errBodyTooLarge) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": err.Error()})
				return
			}
		} else {
			name = strings.TrimSpace(in.Name)
		}
	}
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请指定节点名称"})
		return
	}

	s.cfg.Mu.Lock()
	idx := -1
	for i, n := range s.cfg.Nodes {
		if n.Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.cfg.Mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "节点不存在"})
		return
	}
	s.cfg.Nodes = append(s.cfg.Nodes[:idx], s.cfg.Nodes[idx+1:]...)
	fixChain(s.cfg)
	s.cfg.Mu.Unlock()

	if err := store.Save(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存配置失败: " + err.Error()})
		return
	}
	msg := s.restartIfRunning("已删除节点")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

// handleNodesClash 导出选中或全部节点为完整 Clash YAML。
func (s *Server) handleNodesClash(w http.ResponseWriter, r *http.Request) {
	var (
		names      []string
		customOnly bool
		group      string
		download   bool
	)
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		hasNames := q.Has("names")
		if raw := strings.TrimSpace(q.Get("names")); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if p := strings.TrimSpace(part); p != "" {
					names = append(names, p)
				}
			}
		}
		if hasNames && len(names) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未选中任何节点"})
			return
		}
		co := strings.ToLower(strings.TrimSpace(q.Get("custom_only")))
		customOnly = co == "1" || co == "true"
		group = strings.TrimSpace(q.Get("group"))
		if group == "" {
			group = strings.TrimSpace(q.Get("group_name"))
		}
		dl := strings.ToLower(strings.TrimSpace(q.Get("download")))
		download = dl == "1" || dl == "true"
	case http.MethodPost:
		if !checkSameOrigin(w, r) {
			return
		}
		var in struct {
			Names      *[]string `json:"names"`
			CustomOnly bool      `json:"custom_only"`
			Group      string    `json:"group"`
			GroupName  string    `json:"group_name"`
			Download   bool      `json:"download"`
		}
		if !decodeJSONBody(w, r, &in) {
			return
		}
		if in.Names != nil {
			for _, n := range *in.Names {
				if t := strings.TrimSpace(n); t != "" {
					names = append(names, t)
				}
			}
			if len(names) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未选中任何节点"})
				return
			}
		}
		customOnly = in.CustomOnly
		group = strings.TrimSpace(in.Group)
		if group == "" {
			group = strings.TrimSpace(in.GroupName)
		}
		download = in.Download
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "请求方法不支持"})
		return
	}

	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}

	s.cfg.Mu.Lock()
	selected := make([]store.Node, 0, len(s.cfg.Nodes))
	for _, n := range s.cfg.Nodes {
		if customOnly && !n.Custom {
			continue
		}
		if len(want) > 0 && !want[n.Name] {
			continue
		}
		selected = append(selected, n)
	}
	s.cfg.Mu.Unlock()

	if len(selected) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "没有可导出的节点"})
		return
	}

	body, err := subparse.NodesToClashYAML(selected, group)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "生成 Clash YAML 失败: " + err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if download {
		w.Header().Set("Content-Disposition", `attachment; filename="nodes-clash.yaml"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
