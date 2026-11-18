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
	var frag string
	if i := strings.Index(rest, "#"); i >= 0 {
		frag = rest[i+1:]
		rest = rest[:i]
	}
	body := rest
	if i := strings.Index(body, "?"); i >= 0 {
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
	return &store.Node{Name: name, Type: "ss", Server: host, Port: port, Raw: map[string]interface{}{
		"name": name, "type": "ss", "server": host, "port": port,
		"cipher": parts[0], "password": parts[1], "udp": true,
	}}, nil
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
	p := map[string]interface{}{
		"name": name, "type": "vmess", "server": host, "port": port,
		"uuid": str(v["id"]), "alterId": toInt(v["aid"]), "cipher": "auto", "udp": true,
	}
	if str(v["tls"]) == "tls" {
		p["tls"] = true
	}
	if sn := str(v["sni"]); sn != "" {
		p["servername"] = sn
	}
	if net := str(v["net"]); net != "" && net != "tcp" {
		p["network"] = net
		if net == "ws" {
			opts := map[string]interface{}{"path": str(v["path"])}
			if h := str(v["host"]); h != "" {
				opts["headers"] = map[string]interface{}{"Host": h}
			}
			p["ws-opts"] = opts
		}
		if net == "grpc" {
			p["grpc-opts"] = map[string]interface{}{"grpc-service-name": str(v["path"])}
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
	p := map[string]interface{}{
		"name": name, "type": "trojan", "server": host, "port": port,
		"password": u.User.Username(), "udp": true, "skip-cert-verify": true,
	}
	q := u.Query()
	if sni := q.Get("sni"); sni != "" {
		p["sni"] = sni
	}
	if q.Get("type") == "ws" {
		p["network"] = "ws"
		p["ws-opts"] = map[string]interface{}{"path": q.Get("path"), "headers": map[string]interface{}{"Host": q.Get("host")}}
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
	p := map[string]interface{}{
		"name": name, "type": "vless", "server": host, "port": port,
		"uuid": u.User.Username(), "udp": true, "skip-cert-verify": true,
	}
	if q.Get("security") == "tls" || q.Get("security") == "reality" {
		p["tls"] = true
	}
	if sni := q.Get("sni"); sni != "" {
		p["servername"] = sni
	}
	if q.Get("pbk") != "" {
		p["reality-opts"] = map[string]interface{}{"public-key": q.Get("pbk"), "short-id": q.Get("sid")}
	}
	if fl := q.Get("flow"); fl != "" {
		p["flow"] = fl
	}
	switch q.Get("type") {
	case "ws":
		p["network"] = "ws"
		p["ws-opts"] = map[string]interface{}{"path": q.Get("path"), "headers": map[string]interface{}{"Host": q.Get("host")}}
	case "grpc":
		p["network"] = "grpc"
		p["grpc-opts"] = map[string]interface{}{"grpc-service-name": q.Get("serviceName")}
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
	name := nameFromHash(u, host)
	p := map[string]interface{}{
		"name": name, "type": "hysteria2", "server": host, "port": port,
		"password": u.User.Username(), "skip-cert-verify": true,
	}
	if sni := u.Query().Get("sni"); sni != "" {
		p["sni"] = sni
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
	name := nameFromHash(u, host)
	pw, _ := u.User.Password()
	p := map[string]interface{}{
		"name": name, "type": "tuic", "server": host, "port": port,
		"uuid": u.User.Username(), "password": pw, "skip-cert-verify": true,
		"alpn": []string{"h3"},
	}
	return &store.Node{Name: name, Type: "tuic", Server: host, Port: port, Raw: p}, nil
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
