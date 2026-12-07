package subparse

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"flappweb/internal/store"
	"gopkg.in/yaml.v3"
)

// Subscription 是 Clash / mihomo 订阅的关键字段
type Subscription struct {
	Proxies     []map[string]interface{} `yaml:"proxies"`
	ProxyGroups []map[string]interface{} `yaml:"proxy-groups"`
	Rules       []string                 `yaml:"rules"`
	MixedPort   int                      `yaml:"mixed-port"`
}

// ParseClash 解析 mihomo / clash 订阅，返回节点列表
func ParseClash(raw []byte) ([]store.Node, *Subscription, error) {
	sub := &Subscription{}
	// 有些面板会在 YAML 前塞注释/空行，yaml.v3 可以处理
	if err := yaml.Unmarshal(raw, sub); err != nil {
		return nil, nil, err
	}
	if len(sub.Proxies) == 0 {
		return nil, sub, fmt.Errorf("订阅中没有 proxies 字段")
	}
	nodes := make([]store.Node, 0, len(sub.Proxies))
	seen := map[string]int{}
	for _, p := range sub.Proxies {
		name, _ := p["name"].(string)
		typ, _ := p["type"].(string)
		server, _ := p["server"].(string)
		port := toInt(p["port"])
		if name == "" || typ == "" {
			continue
		}
		// 去掉订阅里可能存在的 dialer-proxy，避免和我们生成的链路冲突
		delete(p, "dialer-proxy")
		delete(p, "dialer-proxy-name")
		if _, dup := seen[name]; dup {
			seen[name]++
			name = fmt.Sprintf("%s#%d", name, seen[name])
			p["name"] = name
		} else {
			seen[name] = 1
		}
		nodes = append(nodes, store.Node{Name: name, Type: typ, Server: server, Port: port, Raw: p})
	}
	if len(nodes) == 0 {
		return nil, sub, fmt.Errorf("订阅中没有有效代理节点")
	}
	return nodes, sub, nil
}

func toInt(v interface{}) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(t)
		return n
	}
	return 0
}

// ParseShareLinks 解析一行一条的分享链接（vless/vmess/ss/trojan/hysteria2/tuic/socks5/http）
func ParseShareLinks(text string) ([]store.Node, []string) {
	var nodes []store.Node
	var errs []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		n, err := ParseShareLink(line)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%.48s…: %v", line, err))
			continue
		}
		nodes = append(nodes, *n)
	}
	return nodes, errs
}

func ParseShareLink(link string) (*store.Node, error) {
	switch {
	case strings.HasPrefix(link, "ss://"):
		return parseSS(link)
	case strings.HasPrefix(link, "vmess://"):
		return parseVMess(link)
	case strings.HasPrefix(link, "trojan://"):
		return parseTrojan(link)
	case strings.HasPrefix(link, "vless://"):
		return parseVless(link)
	case strings.HasPrefix(link, "hysteria2://"), strings.HasPrefix(link, "hy2://"):
		return parseHy2(link)
	case strings.HasPrefix(link, "tuic://"):
		return parseTuic(link)
	case strings.HasPrefix(link, "anytls://"):
		return parseAnyTLS(link)
	case strings.HasPrefix(link, "socks5://"), strings.HasPrefix(link, "socks://"):
		return parseSocks(link)
	case strings.HasPrefix(link, "http://"), strings.HasPrefix(link, "https://"):
		return parseHTTP(link)
	}
	return nil, fmt.Errorf("不支持的链接类型")
}

func nameFromHash(u *url.URL, fallback string) string {
	if u.Fragment != "" {
		if s, err := url.QueryUnescape(u.Fragment); err == nil && s != "" {
			return s
		}
		return u.Fragment
	}
	return fallback
}

func parseSS(link string) (*store.Node, error) {
	rest := strings.TrimPrefix(link, "ss://")
	// ss://BASE64(method:pass@host:port)#name  或 ss://method:pass@host:port?plugin=..#name
	var frag, queryStr string
	if i := strings.Index(rest, "#"); i >= 0 {
		frag = rest[i+1:]
		rest = rest[:i]
	}
	body := rest
	if i := strings.Index(body, "?"); i >= 0 {
		queryStr = body[i+1:]
		body = body[:i]
	}
	decoded := body
	if !strings.Contains(body, "@") {
		if b, err := b64Decode(body); err == nil {
			decoded = string(b)
		}
	} else if i := strings.Index(body, "@"); i > 0 {
		head := body[:i]
		if b, err := b64Decode(head); err == nil {
			decoded = string(b) + body[i:]
		}
	}
	at := strings.LastIndex(decoded, "@")
	if at < 0 {
		return nil, fmt.Errorf("ss 链接格式错误")
	}
	cred, hostport := decoded[:at], decoded[at+1:]
	parts := strings.SplitN(cred, ":", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("ss 缺少加密方式")
	}
	host, port, err := splitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	name := frag
	if name == "" {
		name = host + ":" + strconv.Itoa(port)
	} else if s, e := url.QueryUnescape(frag); e == nil {
		name = s
	}
	p := map[string]interface{}{
		"name": name, "type": "ss", "server": host, "port": port,
		"cipher": parts[0], "password": parts[1], "udp": true,
	}
	if queryStr != "" {
		if q, err := url.ParseQuery(queryStr); err == nil {
			if plug := q.Get("plugin"); plug != "" {
				applySSPlugin(p, plug)
			}
		}
	}
	return &store.Node{Name: name, Type: "ss", Server: host, Port: port, Raw: p}, nil
}

func applySSPlugin(p map[string]interface{}, raw string) {
	segs := strings.Split(raw, ";")
	if len(segs) == 0 {
		return
	}
	plugName := strings.TrimSpace(segs[0])
	opts := map[string]interface{}{}
	for _, s := range segs[1:] {
		if k, v, ok := strings.Cut(s, "="); ok {
			opts[strings.TrimSpace(k)] = strings.TrimSpace(v)
		} else if strings.TrimSpace(s) != "" {
			opts[strings.TrimSpace(s)] = true
		}
	}
	switch plugName {
	case "obfs-local", "simple-obfs":
		p["plugin"] = "obfs"
		m := map[string]interface{}{}
		if v, ok := opts["obfs"]; ok {
			m["mode"] = v
		}
		if v, ok := opts["obfs-host"]; ok {
			m["host"] = v
		}
		if len(m) > 0 {
			p["plugin-opts"] = m
		}
	case "v2ray-plugin":
		p["plugin"] = "v2ray-plugin"
		if len(opts) > 0 {
			p["plugin-opts"] = opts
		}
	default:
		if plugName != "" {
			p["plugin"] = plugName
			if len(opts) > 0 {
				p["plugin-opts"] = opts
			}
		}
	}
}

func parseVMess(link string) (*store.Node, error) {
	b, err := b64Decode(strings.TrimPrefix(link, "vmess://"))
	if err != nil {
		return nil, err
	}
	var v map[string]interface{}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	name, _ := v["ps"].(string)
	host, _ := v["add"].(string)
	if name == "" {
		name = host
	}
	port := toInt(v["port"])
	cipher := str(v["scy"])
	if cipher == "" {
		cipher = "auto"
	}
	p := map[string]interface{}{
		"name": name, "type": "vmess", "server": host, "port": port,
		"uuid": str(v["id"]), "alterId": toInt(v["aid"]), "cipher": cipher, "udp": true,
	}
	if str(v["tls"]) == "tls" {
		p["tls"] = true
	}
	if sn := str(v["sni"]); sn != "" {
		p["servername"] = sn
	}
	if alpn := splitCSV(str(v["alpn"])); len(alpn) > 0 {
		p["alpn"] = alpn
	}
	if fp := str(v["fp"]); fp != "" {
		p["client-fingerprint"] = fp
	}
	if str(v["skip-cert-verify"]) == "true" || str(v["insecure"]) == "1" {
		p["skip-cert-verify"] = true
	}
	if net := str(v["net"]); net != "" && net != "tcp" {
		p["network"] = net
		switch net {
		case "ws":
			opts := map[string]interface{}{"path": str(v["path"])}
			if h := str(v["host"]); h != "" {
				opts["headers"] = map[string]interface{}{"Host": h}
			}
			p["ws-opts"] = opts
		case "grpc":
			p["grpc-opts"] = map[string]interface{}{"grpc-service-name": str(v["path"])}
		case "h2":
			opts := map[string]interface{}{"path": str(v["path"])}
			if h := splitCSV(str(v["host"])); len(h) > 0 {
				opts["host"] = h
			}
			p["h2-opts"] = opts
		}
	}
	return &store.Node{Name: name, Type: "vmess", Server: host, Port: port, Raw: p}, nil
}

func parseTrojan(link string) (*store.Node, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 443
	}
	name := nameFromHash(u, host)
	q := u.Query()
	skipVerify := true
	if q.Get("allowInsecure") == "0" || q.Get("insecure") == "0" {
		skipVerify = false
	}
	p := map[string]interface{}{
		"name": name, "type": "trojan", "server": host, "port": port,
		"password": u.User.Username(), "udp": true, "skip-cert-verify": skipVerify,
	}
	if sni := q.Get("sni"); sni != "" {
		p["sni"] = sni
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		p["alpn"] = alpn
	}
	if fp := q.Get("fp"); fp != "" {
		p["client-fingerprint"] = fp
	}
	switch q.Get("type") {
	case "ws":
		p["network"] = "ws"
		opts := map[string]interface{}{"path": q.Get("path")}
		if h := q.Get("host"); h != "" {
			opts["headers"] = map[string]interface{}{"Host": h}
		}
		p["ws-opts"] = opts
	case "grpc":
		p["network"] = "grpc"
		p["grpc-opts"] = map[string]interface{}{"grpc-service-name": q.Get("serviceName")}
	}
	return &store.Node{Name: name, Type: "trojan", Server: host, Port: port, Raw: p}, nil
}

func parseVless(link string) (*store.Node, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 443
	}
	q := u.Query()
	name := nameFromHash(u, host)
	skipVerify := true
	if q.Get("allowInsecure") == "0" || q.Get("insecure") == "0" {
		skipVerify = false
	}
	p := map[string]interface{}{
		"name": name, "type": "vless", "server": host, "port": port,
		"uuid": u.User.Username(), "udp": true, "skip-cert-verify": skipVerify,
	}
	if q.Get("security") == "tls" || q.Get("security") == "reality" {
		p["tls"] = true
	}
	if sni := q.Get("sni"); sni != "" {
		p["servername"] = sni
	}
	if q.Get("pbk") != "" {
		ro := map[string]interface{}{"public-key": q.Get("pbk")}
		if sid := q.Get("sid"); sid != "" {
			ro["short-id"] = sid
		}
		p["reality-opts"] = ro
	}
	if fl := q.Get("flow"); fl != "" {
		p["flow"] = fl
	}
	if fp := q.Get("fp"); fp != "" {
		p["client-fingerprint"] = fp
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		p["alpn"] = alpn
	}
	if enc := q.Get("encryption"); enc != "" && enc != "none" {
		p["encryption"] = enc
	}
	if pe := q.Get("packetEncoding"); pe != "" {
		p["packet-encoding"] = pe
	}
	switch q.Get("type") {
	case "ws":
		p["network"] = "ws"
		opts := map[string]interface{}{"path": q.Get("path")}
		if h := q.Get("host"); h != "" {
			opts["headers"] = map[string]interface{}{"Host": h}
		}
		p["ws-opts"] = opts
	case "grpc":
		p["network"] = "grpc"
		p["grpc-opts"] = map[string]interface{}{"grpc-service-name": q.Get("serviceName")}
	case "h2":
		p["network"] = "h2"
		opts := map[string]interface{}{"path": q.Get("path")}
		if h := splitCSV(q.Get("host")); len(h) > 0 {
			opts["host"] = h
		}
		p["h2-opts"] = opts
	}
	return &store.Node{Name: name, Type: "vless", Server: host, Port: port, Raw: p}, nil
}

func parseHy2(link string) (*store.Node, error) {
	u, err := url.Parse(strings.Replace(link, "hy2://", "hysteria2://", 1))
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 443
	}
	name := nameFromHash(u, host)
	q := u.Query()
	skipVerify := true
	if q.Get("insecure") == "0" {
		skipVerify = false
	}
	p := map[string]interface{}{
		"name": name, "type": "hysteria2", "server": host, "port": port,
		"password": u.User.Username(), "skip-cert-verify": skipVerify,
	}
	if sni := q.Get("sni"); sni != "" {
		p["sni"] = sni
	}
	if obfs := q.Get("obfs"); obfs != "" && obfs != "none" {
		p["obfs"] = obfs
		if opw := q.Get("obfs-password"); opw != "" {
			p["obfs-password"] = opw
		}
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		p["alpn"] = alpn
	}
	if up := q.Get("up"); up != "" {
		p["up"] = up
	}
	if down := q.Get("down"); down != "" {
		p["down"] = down
	}
	if mport := q.Get("mport"); mport != "" {
		p["ports"] = mport
	}
	if pin := q.Get("pinSHA256"); pin != "" {
		p["fingerprint"] = pin
	}
	return &store.Node{Name: name, Type: "hysteria2", Server: host, Port: port, Raw: p}, nil
}

func parseTuic(link string) (*store.Node, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 443
	}
	name := nameFromHash(u, host)
	pw, _ := u.User.Password()
	q := u.Query()
	alpn := splitCSV(q.Get("alpn"))
	if len(alpn) == 0 {
		alpn = []string{"h3"}
	}
	skipVerify := true
	if q.Get("allow_insecure") == "0" || q.Get("insecure") == "0" {
		skipVerify = false
	}
	p := map[string]interface{}{
		"name": name, "type": "tuic", "server": host, "port": port,
		"uuid": u.User.Username(), "password": pw, "skip-cert-verify": skipVerify,
		"alpn": alpn,
	}
	if sni := q.Get("sni"); sni != "" {
		p["sni"] = sni
	}
	if cc := q.Get("congestion_control"); cc != "" {
		p["congestion-controller"] = cc
	}
	if urm := q.Get("udp_relay_mode"); urm != "" {
		p["udp-relay-mode"] = urm
	}
	if q.Get("disable_sni") == "1" || q.Get("disable_sni") == "true" {
		p["disable-sni"] = true
	}
	return &store.Node{Name: name, Type: "tuic", Server: host, Port: port, Raw: p}, nil
}

func parseAnyTLS(link string) (*store.Node, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = 443
	}
	name := nameFromHash(u, host)
	q := u.Query()
	skipVerify := q.Get("insecure") == "1" || q.Get("insecure") == "true" || q.Get("skip-cert-verify") == "true"
	p := map[string]interface{}{
		"name": name, "type": "anytls", "server": host, "port": port,
		"password": u.User.Username(), "udp": true,
	}
	if skipVerify {
		p["skip-cert-verify"] = true
	}
	if sni := q.Get("sni"); sni != "" {
		p["sni"] = sni
	}
	if alpn := splitCSV(q.Get("alpn")); len(alpn) > 0 {
		p["alpn"] = alpn
	}
	if fp := q.Get("fp"); fp != "" {
		p["client-fingerprint"] = fp
	}
	return &store.Node{Name: name, Type: "anytls", Server: host, Port: port, Raw: p}, nil
}

func parseSocks(link string) (*store.Node, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	name := nameFromHash(u, host+":"+strconv.Itoa(port))
	pw, _ := u.User.Password()
	p := map[string]interface{}{
		"name": name, "type": "socks5", "server": host, "port": port, "udp": true,
	}
	if u.User.Username() != "" {
		p["username"] = u.User.Username()
		p["password"] = pw
	}
	return &store.Node{Name: name, Type: "socks5", Server: host, Port: port, Raw: p}, nil
}

func parseHTTP(link string) (*store.Node, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		if u.Scheme == "https" {
			port = 443
		} else {
			port = 80
		}
	}
	name := nameFromHash(u, host+":"+strconv.Itoa(port))
	pw, _ := u.User.Password()
	p := map[string]interface{}{
		"name": name, "type": "http", "server": host, "port": port,
	}
	if u.User.Username() != "" {
		p["username"] = u.User.Username()
		p["password"] = pw
	}
	if u.Scheme == "https" {
		p["tls"] = true
		p["skip-cert-verify"] = true
	}
	return &store.Node{Name: name, Type: "http", Server: host, Port: port, Raw: p}, nil
}

func b64Decode(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(s)
}

func splitHostPort(hp string) (string, int, error) {
	i := strings.LastIndex(hp, ":")
	if i < 0 {
		return "", 0, fmt.Errorf("缺少端口")
	}
	host := strings.Trim(hp[:i], "[]")
	port, err := strconv.Atoi(hp[i+1:])
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func str(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ToClashProxyMap 将 store.Node 转换为保留完整协议/传输字段的 Clash proxy map。
func ToClashProxyMap(n store.Node, stripDialer bool) map[string]interface{} {
	out := map[string]interface{}{}
	if len(n.Raw) > 0 {
		if b, err := json.Marshal(n.Raw); err == nil {
			_ = json.Unmarshal(b, &out)
		}
	}
	if n.Name != "" {
		out["name"] = n.Name
	}
	if n.Type != "" {
		out["type"] = n.Type
	}
	if n.Server != "" {
		out["server"] = n.Server
	}
	if n.Port > 0 {
		out["port"] = n.Port
	}
	if stripDialer {
		delete(out, "dialer-proxy")
		delete(out, "dialer-proxy-name")
	}
	return out
}

// NodesToClashYAML 将节点列表导出为完整的 Clash YAML，保留每个节点的原始协议字段。
func NodesToClashYAML(nodes []store.Node, groupName string) ([]byte, error) {
	if strings.TrimSpace(groupName) == "" {
		groupName = "FlappNodes"
	}
	proxies := make([]map[string]interface{}, 0, len(nodes))
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		p := ToClashProxyMap(n, true)
		name, _ := p["name"].(string)
		if name == "" {
			continue
		}
		proxies = append(proxies, p)
		names = append(names, name)
	}
	doc := map[string]interface{}{
		"mode":    "rule",
		"proxies": proxies,
		"proxy-groups": []map[string]interface{}{{
			"name":    groupName,
			"type":    "select",
			"proxies": names,
		}},
		"rules": []string{"MATCH," + groupName},
	}
	return yaml.Marshal(doc)
}
