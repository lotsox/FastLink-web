package panel

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	HTTP      *http.Client
	UA        string
	FetchProx string // 拉取订阅时的上游代理
	Prefix    string // API 前缀，默认 /api/v1

	// RemoteConfigSources / RemoteXorKeys 由调用方从 config.json 注入，
	// 源码不再内置特定的第三方域名或候选密钥。
	RemoteConfigSources []string
	RemoteXorKeys       []string
}

func New(fetchProxy string) *Client {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: os.Getenv("FLAPP_PANEL_INSECURE") == "1"},
		MaxIdleConnsPerHost: 4,
		DialContext:         dialAnyIP,
		ForceAttemptHTTP2:   true,
	}
	if fetchProxy != "" {
		if pu, err := url.Parse(fetchProxy); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &Client{
		HTTP: &http.Client{
			Transport: tr,
			Timeout:   45 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return nil
			},
		},
		UA:        "mihomo/1.19.0",
		FetchProx: fetchProxy,
		Prefix:    "/api/v1",
	}
}

// dialAnyIP 逐个尝试域名解析出的所有 IP，避免某个 CDN 节点被墙导致整体失败
func dialAnyIP(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
	}
	if ip := net.ParseIP(host); ip != nil {
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
	}
	rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(rctx, host)
	if err != nil || len(ips) == 0 {
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
	}
	var lastErr error
	for _, ip := range ips {
		d := &net.Dialer{Timeout: 6 * time.Second}
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no reachable address for %s", host)
	}
	return nil, lastErr
}

func (c *Client) prefix() string {
	if c.Prefix == "" {
		return "/api/v1"
	}
	p := c.Prefix
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

func (c *Client) do(req *http.Request) ([]byte, int, http.Header, error) {
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.UA)
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return b, resp.StatusCode, resp.Header, err
}

type LoginResult struct {
	Token string `json:"token"`
	Email string `json:"email"`
}

type apiEnvelope struct {
	Data    json.RawMessage `json:"data"`
	Message string          `json:"message"`
	Errors  string          `json:"errors"`
	Code    interface{}     `json:"code"`
}

// Login 通过邮箱 + password 登录 XBoard / V2Board 面板
func (c *Client) Login(ctx context.Context, base, email, password string) (*LoginResult, error) {
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	u := strings.TrimRight(base, "/") + c.prefix() + "/passport/auth/login"
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	b, code, _, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("%s 返回 HTTP %d: %s", u, code, snippet(b))
	}
	var env apiEnvelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("登录响应解析失败: %s", snippet(b))
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		msg := env.Message
		if msg == "" {
			msg = env.Errors
		}
		if msg == "" {
			msg = snippet(b)
		}
		return nil, fmt.Errorf("登录失败: %s", msg)
	}
	var data struct {
		Token string `json:"token"`
		Auth  string `json:"auth_data"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, fmt.Errorf("登录数据解析失败: %s", snippet(env.Data))
	}
	tok := data.Token
	if tok == "" {
		tok = data.Auth
	}
	if tok == "" {
		return nil, fmt.Errorf("登录成功但未返回 token")
	}
	return &LoginResult{Token: tok, Email: email}, nil
}

// GetSubscribeURL 用已登录 token 获取订阅地址
func (c *Client) GetSubscribeURL(ctx context.Context, base, token string) (string, error) {
	paths := []string{c.prefix() + "/user/subscribe", c.prefix() + "/user/getSubscribe"}
	var lastErr error
	for _, p := range paths {
		u := strings.TrimRight(base, "/") + p
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", token)
		b, code, _, err := c.do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if code != 200 {
			lastErr = fmt.Errorf("%s -> HTTP %d", u, code)
			continue
		}
		var env apiEnvelope
		if err := json.Unmarshal(b, &env); err != nil || len(env.Data) == 0 {
			lastErr = fmt.Errorf("%s 响应异常: %s", u, snippet(b))
			continue
		}
		var d struct {
			SubscribeURL string `json:"subscribe_url"`
		}
		if err := json.Unmarshal(env.Data, &d); err != nil {
			lastErr = err
			continue
		}
		if d.SubscribeURL != "" {
			return d.SubscribeURL, nil
		}
		lastErr = fmt.Errorf("%s 未返回 subscribe_url", u)
	}
	return "", lastErr
}

// UserInfo 读取账号流量与到期信息
func (c *Client) UserInfo(ctx context.Context, base, token string) (map[string]interface{}, error) {
	u := strings.TrimRight(base, "/") + c.prefix() + "/user/info"
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", token)
	b, code, _, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("user/info HTTP %d", code)
	}
	var env apiEnvelope
	if err := json.Unmarshal(b, &env); err != nil || len(env.Data) == 0 {
		return nil, fmt.Errorf("user/info 响应异常: %s", snippet(b))
	}
	var m map[string]interface{}
	_ = json.Unmarshal(env.Data, &m)
	return m, nil
}

// Subscription 是拉取到的订阅内容
type Subscription struct {
	Body        []byte
	UserInfo    string
	FinalURL    string
	HTTPCode    int
	ContentType string
}

// FetchSubscription 拉取订阅内容（clash 格式）
func (c *Client) FetchSubscription(ctx context.Context, subURL, ua string) (*Subscription, error) {
	if ua == "" {
		ua = c.UA
	}
	req, err := http.NewRequestWithContext(ctx, "GET", subURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	b, code, hdr, err := c.do(req)
	if err != nil {
		return nil, err
	}
	info := hdr.Get("subscription-userinfo")
	if code != 200 {
		return nil, fmt.Errorf("订阅返回 HTTP %d: %s", code, snippet(b))
	}
	ct := hdr.Get("Content-Type")
	// 面板可能返回 base64 或普通节点列表
	if looksLikeLinks(string(b)) {
		decoded, derr := decodeMaybeBase64(string(b))
		if derr == nil {
			b = decoded
		}
	}
	return &Subscription{Body: b, UserInfo: info, FinalURL: subURL, HTTPCode: code, ContentType: ct}, nil
}

func looksLikeLinks(s string) bool {
	t := strings.TrimSpace(s)
	return strings.HasPrefix(t, "ss://") || strings.HasPrefix(t, "vmess://") ||
		strings.HasPrefix(t, "trojan://") || strings.HasPrefix(t, "vless://") ||
		strings.HasPrefix(t, "hysteria2://") || strings.HasPrefix(t, "tuic://")
}

func decodeMaybeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(s)
}

// ParseUserInfo 解析 subscription-userinfo 头
func ParseUserInfo(h string) (upload, download, total, expire int64) {
	for _, part := range strings.Split(h, ";") {
		part = strings.TrimSpace(part)
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		v, _ := strconv.ParseInt(strings.TrimSpace(kv[1]), 10, 64)
		switch strings.TrimSpace(kv[0]) {
		case "upload":
			upload = v
		case "download":
			download = v
		case "total":
			total = v
		case "expire":
			expire = v
		}
	}
	return
}

// IsPlaceholderHost 判断订阅地址的主机是否为占位值。
// 客户端 SharedPreferences 里存的订阅地址是 https://api.example.com/api/v1/client/subscribe?token=…，
// 真实主机要由面板域名在运行时替换。
func IsPlaceholderHost(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return true
	}
	h := strings.ToLower(u.Hostname())
	return h == "example.com" || strings.HasSuffix(h, ".example.com")
}

// ReplaceHost 把订阅地址的占位主机替换成 base（面板域名）的主机，保留路径与查询串。
// 非占位地址原样返回，避免把用户填写的真实订阅地址改坏。
func ReplaceHost(raw, base string) string {
	if !IsPlaceholderHost(raw) {
		return raw
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return raw
	}
	b, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || b.Host == "" {
		return raw
	}
	u.Scheme = b.Scheme
	u.Host = b.Host
	return u.String()
}

// Probe 探测域名是否为可用面板
func (c *Client) Probe(ctx context.Context, base string) error {
	u := strings.TrimRight(base, "/") + c.prefix() + "/guest/comm/config"
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	b, code, _, err := c.do(req)
	if err != nil {
		return err
	}
	if code == 200 && (strings.Contains(string(b), "data") || strings.Contains(string(b), "is_email_verify")) {
		return nil
	}
	return fmt.Errorf("HTTP %d", code)
}

// RemoteConfig 是远程下发的域名配置（XOR+Base64 或明文 JSON）
type RemoteConfig struct {
	Domains   []string `json:"domains"`
	PanelType string   `json:"panel_type"`
	APIPrefix string   `json:"api_prefix"`
	UpdateURL string   `json:"update_url"`
	Raw       string   `json:"-"`
}

// DiscoverDomains 按客户端 remote_config_manager 的做法，逐个请求配置源
// （附 ?t= 时间戳、Dart UA），解码 XOR+Base64 载荷后返回面板域名与 API 前缀。
// 返回第二个值记录每个源失败的原因。
func (c *Client) DiscoverDomains(ctx context.Context, xorKey string) (*RemoteConfig, map[string]string) {
	errs := map[string]string{}
	if len(c.RemoteConfigSources) == 0 {
		errs["panel_config_sources"] = "未配置远程配置源（panel_config_sources）"
		return nil, errs
	}
	for _, src := range c.RemoteConfigSources {
		u := src
		if strings.Contains(u, "?") {
			u += "&"
		} else {
			u += "?"
		}
		u += "t=" + strconv.FormatInt(time.Now().UnixMilli(), 10)
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			errs[src] = err.Error()
			continue
		}
		req.Header.Set("User-Agent", "Dart/3.9 (dart:io)")
		b, code, _, err := c.do(req)
		if err != nil {
			errs[src] = err.Error()
			continue
		}
		if code != 200 || len(b) < 8 {
			errs[src] = fmt.Sprintf("HTTP %d (%d 字节)", code, len(b))
			continue
		}
		rc, derr := decodeRemoteConfig(b, c.xorKeys(xorKey))
		if derr != nil {
			errs[src] = derr.Error()
			continue
		}
		rc.Raw = src
		return rc, errs
	}
	return nil, errs
}

// FetchRemoteConfig 尝试从 CDN 配置源获取域名列表
func (c *Client) FetchRemoteConfig(ctx context.Context, xorKey string) (*RemoteConfig, error) {
	if len(c.RemoteConfigSources) == 0 {
		return nil, fmt.Errorf("未配置远程配置源（panel_config_sources）")
	}
	var lastErr error
	for _, src := range c.RemoteConfigSources {
		req, err := http.NewRequestWithContext(ctx, "GET", src, nil)
		if err != nil {
			lastErr = err
			continue
		}
		b, code, _, err := c.do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if code != 200 || len(b) < 8 {
			lastErr = fmt.Errorf("%s HTTP %d", src, code)
			continue
		}
		rc, err := decodeRemoteConfig(b, c.xorKeys(xorKey))
		if err != nil {
			lastErr = err
			continue
		}
		rc.Raw = src
		return rc, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("无可用配置源")
	}
	return nil, lastErr
}

func (c *Client) xorKeys(extra string) []string {
	keys := make([]string, 0, len(c.RemoteXorKeys)+1)
	if strings.TrimSpace(extra) != "" {
		keys = append(keys, extra)
	}
	keys = append(keys, c.RemoteXorKeys...)
	return keys
}

func decodeRemoteConfig(b []byte, xorKeys []string) (*RemoteConfig, error) {
	text := strings.TrimSpace(string(b))
	candidates := [][]byte{}
	if strings.HasPrefix(text, "{") {
		candidates = append(candidates, []byte(text))
	}
	for _, kb := range keyCandidates(xorKeys) {
		if dec, err := decodeMaybeBase64(text); err == nil {
			candidates = append(candidates, xorBytes(dec, kb))
		}
		candidates = append(candidates, xorBytes(b, kb))
	}
	for _, cand := range candidates {
		var rc RemoteConfig
		if err := json.Unmarshal(cand, &rc); err == nil && len(rc.Domains) > 0 {
			return &rc, nil
		}
	}
	return nil, fmt.Errorf("远程配置解密失败（%d 字节；如载荷为 XOR+Base64 请在 config.json 配置 panel_xor_keys）", len(b))
}

func keyCandidates(in []string) [][]byte {
	seen := map[string]bool{}
	keys := [][]byte{}
	for _, raw := range in {
		k := strings.TrimSpace(raw)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, []byte(k))
	}
	return keys
}

func xorBytes(in, key []byte) []byte {
	if len(key) == 0 {
		return in
	}
	out := make([]byte, len(in))
	for i := range in {
		out[i] = in[i] ^ key[i%len(key)]
	}
	return out
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}
