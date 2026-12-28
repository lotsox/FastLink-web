package store

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// Node 是订阅里解析出来或用户自定义的代理节点（保留 mihomo 原生字段）
type Node struct {
	Name   string                 `json:"name"`
	Type   string                 `json:"type"`
	Server string                 `json:"server"`
	Port   int                    `json:"port"`
	Custom bool                   `json:"custom,omitempty"`
	Raw    map[string]interface{} `json:"raw"`
}

type Account struct {
	Email       string  `json:"email"`
	PlanName    string  `json:"plan_name"`
	Upload      int64   `json:"upload"`
	Download    int64   `json:"download"`
	Total       int64   `json:"total"`
	ExpireUnix  int64   `json:"expire_unix"`
	LastRefresh int64   `json:"last_refresh"`
	Source      string  `json:"source"` // subscription | manual
	SubUserInfo string  `json:"sub_userinfo"`
	SpeedLimit  float64 `json:"speed_limit,omitempty"`
}

type Config struct {
	Mu sync.Mutex `json:"-"`

	// Web 管理端
	AdminUser        string `json:"admin_user"`
	AdminSalt        string `json:"admin_salt"`
	AdminPass        string `json:"admin_hash"`
	InitialAdminPass string `json:"-"`

	// 面板（XBoard / V2Board）
	PanelBase          string   `json:"panel_base"`
	PanelExtra         []string `json:"panel_extra_domains"`
	PanelConfigSources []string `json:"panel_config_sources,omitempty"` // 远程配置源列表（可选，不再内置）
	PanelXorKeys       []string `json:"panel_xor_keys,omitempty"`       // 远程配置 XOR 候选密钥（可选，不再内置）
	PanelEmail         string   `json:"panel_email"`
	PanelToken         string   `json:"panel_token"`
	PanelSecret        string   `json:"panel_secret"`       // 登录口令；仅手动登录时使用
	PanelAutoRelogin   bool     `json:"panel_auto_relogin"` // 是否允许后台自动重登面板（默认关闭，避免触发风控）
	LastPanelLogin     int64    `json:"last_panel_login"`   // 上次手动登录时间：用于冷却，防止连点触发风控
	SubURL             string   `json:"subscribe_url"`
	SubRefreshHours    int      `json:"sub_refresh_hours"`
	APIPrefix          string   `json:"api_prefix"`
	HealthMinutes      int      `json:"health_minutes"`
	SubUA              string   `json:"sub_ua"`
	FetchProxy         string   `json:"fetch_proxy"` // 拉取订阅时使用的上游代理（可选）

	// 代理入口
	ListenAddr   string `json:"listen_addr"`
	PublicHost   string `json:"public_host"`   // 对外展示用的地址（域名或公网 IP），留空则用浏览器地址
	ListenPort   int    `json:"listen_port"`   // A 口：自动选择最低延迟节点
	ListenPortB  int    `json:"listen_port_b"` // B 口：链式代理（用户自定义）
	SpeedMinutes int    `json:"speed_minutes"` // 自动测速间隔（分钟，0=关闭）
	AuthUser     string `json:"auth_user"`
	AuthPass     string `json:"auth_pass"`
	ExportKey    string `json:"export_key,omitempty"`  // 订阅链接签名密钥，留空时全部停用
	ExportName   string `json:"export_name,omitempty"` // 节点备注名
	ExportPortA  bool   `json:"export_port_a"`         // 导出 A 口链接
	ExportPortB  bool   `json:"export_port_b"`         // 导出 B 口链接

	// 线路与链式
	ExitNode   string   `json:"exit_node"`
	EntryNodes []string `json:"entry_nodes"`
	// ChainAutoEntry 为 true 时链式第一跳不用固定入口，而是走 BEST 组（自动最低延迟）
	ChainAutoEntry bool `json:"chain_auto_entry"`

	// 内核
	CorePath  string `json:"core_path"`
	APIAddr   string `json:"api_addr"`
	APISecret string `json:"api_secret"`
	LogLevel  string `json:"log_level"`

	// 数据
	Nodes   []Node  `json:"nodes"`
	Account Account `json:"account"`
	SubRaw  string  `json:"sub_raw"`

	// HostPins 手动把节点域名固定到指定 IP；留空则由内核配置生成时自动探测可达边缘
	HostPins map[string][]string `json:"host_pins"`
	// HostCache 是自动探测到「确实可用」的节点域名 IP，下次探测时作为候选（DNS 不再返回它时也能用）
	HostCache map[string][]string `json:"host_cache"`
}

var (
	mu      sync.Mutex
	path    string
	current *Config
	dataDir string
)

func DataDir() string { return dataDir }

func WorkDir(sub ...string) string {
	p := dataDir
	for _, s := range sub {
		p = filepath.Join(p, s)
	}
	_ = os.MkdirAll(p, 0o755)
	return p
}

func Open(dir string) (*Config, error) {
	mu.Lock()
	defer mu.Unlock()
	dataDir = dir
	_ = os.MkdirAll(dir, 0o755)
	path = filepath.Join(dir, "config.json")
	cfg := &Config{}
	b, err := os.ReadFile(path)
	fresh := false
	var raw map[string]json.RawMessage
	if err == nil {
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(b, &raw)
	} else if errors.Is(err, os.ErrNotExist) {
		fresh = true
	} else {
		return nil, err
	}
	_, hasSubRefresh := raw["sub_refresh_hours"]
	adminReset := defaults(cfg, fresh, hasSubRefresh)
	current = cfg
	if fresh || adminReset {
		if err := saveLocked(); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func defaults(c *Config, fresh, hasSubRefresh bool) (adminReset bool) {
	if c.AdminUser == "" {
		c.AdminUser = "admin"
	}
	if c.AdminSalt == "" {
		c.AdminSalt = randToken(16)
	}
	// 管理密码缺失（无论是首次启动还是旧配置缺少 admin_hash）都生成随机密码，
	// 不保留任何固定回退口令；生成结果由初始密码字段带回给启动日志提示。
	if c.AdminPass == "" {
		c.InitialAdminPass = randAlnum(12)
		c.AdminPass = HashPassword(c.InitialAdminPass, c.AdminSalt)
		adminReset = true
	}
	if c.ListenAddr == "" {
		c.ListenAddr = "0.0.0.0"
	}
	if c.ListenPort == 0 {
		c.ListenPort = 7890
	}
	if c.ListenPortB == 0 || c.ListenPortB == c.ListenPort {
		c.ListenPortB = c.ListenPort + 1
	}
	if c.SpeedMinutes == 0 {
		c.SpeedMinutes = 10
	}
	if fresh {
		if c.AuthUser == "" {
			c.AuthUser = "flapp"
		}
		if c.AuthPass == "" {
			c.AuthPass = randToken(10)
		}
	}
	if c.APIAddr == "" {
		c.APIAddr = "127.0.0.1:19090"
	}
	if c.APISecret == "" {
		c.APISecret = randToken(16)
	}
	if c.SubUA == "" {
		c.SubUA = "mihomo/1.19.0"
	}
	if (fresh || !hasSubRefresh) && c.SubRefreshHours == 0 {
		c.SubRefreshHours = 12
	}
	if c.APIPrefix == "" {
		c.APIPrefix = "/api/v1"
	}
	if c.HealthMinutes == 0 {
		c.HealthMinutes = 10
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.CorePath == "" {
		c.CorePath = filepath.Join(dataDir, "core", coreFileName())
	} else if _, err := os.Stat(c.CorePath); err != nil {
		localCore := filepath.Join(dataDir, "core", coreFileName())
		if _, lerr := os.Stat(localCore); lerr == nil {
			c.CorePath = localCore
		}
	}
	return adminReset
}

func Get() *Config { mu.Lock(); defer mu.Unlock(); return current }

// SetHostIPs 用本次探测到的可用节点域名 IP 整体替换缓存。
// 旧实现只增不删，历史死 IP 会无限累积（实测膨胀到 105 个、98% 不可达），
// 既拖慢探测又放大「全部不可达」误判。返回是否发生变化，调用方可据此决定是否落盘。
func (c *Config) SetHostIPs(m map[string][]string) bool {
	if len(m) == 0 {
		return false
	}
	next := make(map[string][]string, len(m))
	for host, ips := range m {
		if len(ips) > 0 {
			next[host] = append([]string(nil), ips...)
		}
	}
	if len(next) == 0 || equalHostIPs(c.HostCache, next) {
		return false
	}
	c.HostCache = next
	return true
}

func equalHostIPs(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for host, ips := range a {
		other, ok := b[host]
		if !ok || len(other) != len(ips) {
			return false
		}
		for i := range ips {
			if ips[i] != other[i] {
				return false
			}
		}
	}
	return true
}

func Save() error {
	mu.Lock()
	defer mu.Unlock()
	return saveLocked()
}

// ExportState 返回订阅导出的当前状态快照。
func ExportState() (key, name string, portA, portB bool) {
	mu.Lock()
	defer mu.Unlock()
	if current == nil {
		return "", "", false, false
	}
	return current.ExportKey, current.ExportName, current.ExportPortA, current.ExportPortB
}

// ExportConfig 返回订阅导出与入口配置的一致快照。
func ExportConfig() (key, name, user, pass, publicHost string, portA, portB int, enabledA, enabledB bool) {
	mu.Lock()
	defer mu.Unlock()
	if current == nil {
		return "", "", "", "", "", 0, 0, false, false
	}
	current.Mu.Lock()
	defer current.Mu.Unlock()
	return current.ExportKey, current.ExportName, current.AuthUser, current.AuthPass, current.PublicHost, current.ListenPort, current.ListenPortB, current.ExportPortA, current.ExportPortB
}

// SetExport 开启或关闭某个端口的订阅导出，返回（必要时新建的）签名密钥。
// 关闭最后一个端口时连密钥一起清掉，重新开启会得到新密钥。
func SetExport(port string, enabled bool, name string) (string, error) {
	mu.Lock()
	defer mu.Unlock()
	if current == nil {
		return "", errors.New("store not opened")
	}
	if port != "a" && port != "b" {
		return "", errors.New("unsupported port")
	}
	prevKey, prevName, prevA, prevB := current.ExportKey, current.ExportName, current.ExportPortA, current.ExportPortB

	switch port {
	case "a":
		current.ExportPortA = enabled
	case "b":
		current.ExportPortB = enabled
	}
	if name != "" {
		current.ExportName = name
	}
	if current.ExportPortA || current.ExportPortB {
		if current.ExportKey == "" {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return "", err
			}
			current.ExportKey = base64.RawURLEncoding.EncodeToString(b)
		}
	} else {
		current.ExportKey = ""
	}

	if err := saveLocked(); err != nil {
		current.ExportKey, current.ExportName = prevKey, prevName
		current.ExportPortA, current.ExportPortB = prevA, prevB
		return "", err
	}
	return current.ExportKey, nil
}

func saveLocked() error {
	if current == nil {
		return errors.New("store not opened")
	}
	current.Mu.Lock()
	b, err := json.MarshalIndent(current, "", "  ")
	current.Mu.Unlock()
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randAlnum(n int) string {
	const charset = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	b := make([]byte, n)
	rb := make([]byte, n)
	_, _ = rand.Read(rb)
	for i := range b {
		b[i] = charset[int(rb[i])%len(charset)]
	}
	return string(b)
}

func RandToken(n int) string { return randToken(n) }

// HashPassword PBKDF2-HMAC-SHA256，无外部依赖
func HashPassword(pw, salt string) string {
	s := []byte(salt)
	h := hmac.New(sha256.New, s)
	h.Write([]byte(pw))
	dk := h.Sum(nil)
	for i := 0; i < 20000; i++ {
		h = hmac.New(sha256.New, dk)
		h.Write([]byte(pw + salt))
		dk = h.Sum(nil)
	}
	return base64.StdEncoding.EncodeToString(dk)
}

func CheckPassword(hash, pw, salt string) bool {
	return hmac.Equal([]byte(hash), []byte(HashPassword(pw, salt)))
}
