// Package clientimport 从已安装的 Fastlink/Apex 客户端读取并解密配置。
//
// 格式（逆向结论）：
//   - 加密载荷： "APEX" + 0x02 + nonce(12) + AES-256-GCM(ciphertext+tag)
//   - 密钥：  flutter_secure_storage.dat（DPAPI 保护）里的 apex_profile_file_key_v3（base64，24 字符 → 18 字节？
//     实测为 base64 解码后 24 字节，AES-256-GCM 需要 32 字节，故使用其 SHA-256 派生，
//     见 DeriveKey）
//   - 字段：  subscribeUrl、proxy_chain.json
package clientimport

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Decoded 是解密后的客户端配置
type Decoded struct {
	Email        string                   `json:"email"`
	SubscribeURL string                   `json:"subscribe_url"`
	ProfileURL   string                   `json:"profile_url,omitempty"` // 客户端实际用于更新订阅的地址（flutter.config → profiles[0].url）
	PanelToken   string                   `json:"panel_token"`
	Nodes        []map[string]interface{} `json:"nodes"`
	Chain        map[string]interface{}   `json:"chain,omitempty"`
	Account      *ClientAccount           `json:"account,omitempty"`
	SecureKeys   []string                 `json:"secure_keys,omitempty"`
	Warnings     []string                 `json:"warnings,omitempty"`
	// PanelSecret 是客户端保存的面板密码（xboard_saved_password_v2），不随 JSON 输出
	PanelSecret string `json:"-"`
}

// ClientAccount 是客户端缓存的账号信息
type ClientAccount struct {
	PlanID        int64  `json:"plan_id,omitempty"`
	PlanName      string `json:"plan_name,omitempty"`
	TransferLimit int64  `json:"transfer_limit,omitempty"`
	Uploaded      int64  `json:"uploaded,omitempty"`
	Downloaded    int64  `json:"downloaded,omitempty"`
	ExpireAt      string `json:"expire_at,omitempty"`
}

// DefaultDirs 返回常见的数据目录（Windows）
func DefaultDirs() []string {
	var out []string
	if app := os.Getenv("APPDATA"); app != "" {
		base := filepath.Join(app, "com.flapp.clients.apex")
		if ents, err := os.ReadDir(base); err == nil {
			for _, e := range ents {
				if e.IsDir() {
					out = append(out, filepath.Join(base, e.Name()))
				}
			}
		}
		out = append(out, filepath.Join(base, "Fastlink-极速版"))
	}
	return out
}

// Load 读取指定目录（含 shared_preferences.json 与 flutter_secure_storage.dat）
func Load(dir string) (*Decoded, error) {
	prefsPath := filepath.Join(dir, "shared_preferences.json")
	raw, err := os.ReadFile(prefsPath)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", prefsPath, err)
	}
	var prefs map[string]interface{}
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return nil, fmt.Errorf("解析 shared_preferences.json 失败: %w", err)
	}

	d := &Decoded{Nodes: []map[string]interface{}{}}

	// 账号
	if v, ok := prefs["flutter.xboard_user_email"].(string); ok {
		d.Email = v
	}
	if v, ok := prefs["flutter.xboard_saved_email"].(string); ok && d.Email == "" {
		d.Email = v
	}

	// secure storage（DPAPI）
	keys := map[string]string{}
	secPath := filepath.Join(dir, "flutter_secure_storage.dat")
	if b, err := os.ReadFile(secPath); err == nil {
		plain, err := DPAPIUnprotect(b)
		if err != nil {
			d.Warnings = append(d.Warnings, "flutter_secure_storage.dat 解密失败: "+err.Error())
		} else {
			var m map[string]string
			if err := json.Unmarshal(plain, &m); err == nil {
				keys = m
				for k := range m {
					d.SecureKeys = append(d.SecureKeys, k)
				}
				if tok := m["xboard_token"]; tok != "" {
					d.PanelToken = tok
				}
				if pw := m["xboard_saved_password_v2"]; pw != "" {
					d.PanelSecret = pw
				}
			} else {
				d.Warnings = append(d.Warnings, fmt.Sprintf("secure storage 内容不是 JSON（长度=%d 头=%x）", len(plain), plain[:min(8, len(plain))]))
			}
		}
	} else {
		d.Warnings = append(d.Warnings, "未找到 flutter_secure_storage.dat（无密钥，无法解密载荷）")
	}

	var key []byte
	if k := keys["apex_profile_file_key_v3"]; k != "" {
		key = DeriveKey(k)
	}

	// 账号流量（明文缓存）
	if u, ok := prefs["flutter.xboard_domain_user"].(string); ok {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(u), &m); err == nil {
			ac := &ClientAccount{}
			if v, ok := m["planId"].(float64); ok {
				ac.PlanID = int64(v)
			}
			if v, ok := m["transferLimit"].(float64); ok {
				ac.TransferLimit = int64(v)
			}
			if v, ok := m["uploadedBytes"].(float64); ok {
				ac.Uploaded = int64(v)
			}
			if v, ok := m["downloadedBytes"].(float64); ok {
				ac.Downloaded = int64(v)
			}
			if v, ok := m["expiredAt"].(string); ok {
				ac.ExpireAt = v
			}
			d.Account = ac
		}
	}

	// 最新流量/到期信息在 flutter.config → profiles[0].subscriptionInfo（domain_user 里的字节数常是旧值）
	if rawCfg, ok := prefs["flutter.config"].(string); ok {
		var root struct {
			Profiles []struct {
				SubscriptionInfo struct {
					Upload   int64 `json:"upload"`
					Download int64 `json:"download"`
					Total    int64 `json:"total"`
					Expire   int64 `json:"expire"`
				} `json:"subscriptionInfo"`
			} `json:"profiles"`
		}
		if err := json.Unmarshal([]byte(rawCfg), &root); err == nil && len(root.Profiles) > 0 {
			si := root.Profiles[0].SubscriptionInfo
			if d.Account == nil {
				d.Account = &ClientAccount{}
			}
			if si.Upload > 0 {
				d.Account.Uploaded = si.Upload
			}
			if si.Download > 0 {
				d.Account.Downloaded = si.Download
			}
			if si.Total > 0 {
				d.Account.TransferLimit = si.Total
			}
			if si.Expire > 0 {
				d.Account.ExpireAt = time.Unix(si.Expire, 0).Format("2006-01-02T15:04:05.000")
			}
		}
	}

	// profiles[0].url：客户端实际用于“更新订阅”的地址，形如 "<方案前缀>:<base64 APEX 载荷>"
	if key != nil {
		if rawCfg, ok := prefs["flutter.config"].(string); ok {
			var root struct {
				Profiles []struct {
					URL string `json:"url"`
				} `json:"profiles"`
			}
			if err := json.Unmarshal([]byte(rawCfg), &root); err == nil && len(root.Profiles) > 0 && root.Profiles[0].URL != "" {
				if pt, err := DecryptAPEX(key, root.Profiles[0].URL); err == nil {
					d.ProfileURL = pt
				} else {
					d.Warnings = append(d.Warnings, "profiles[0].url 解密失败: "+err.Error())
				}
			}
		}
	}

	// 订阅地址
	if subRaw, ok := prefs["flutter.xboard_domain_subscription"].(string); ok && key != nil {
		var sub map[string]interface{}
		if err := json.Unmarshal([]byte(subRaw), &sub); err == nil {
			if d.Account == nil {
				d.Account = &ClientAccount{}
			}
			if pn, ok := sub["planName"].(string); ok {
				d.Account.PlanName = pn
			}
			if u, _ := sub["subscribeUrl"].(string); u != "" {
				if pt, err := DecryptAPEX(key, u); err == nil {
					d.SubscribeURL = pt
				} else {
					d.Warnings = append(d.Warnings, "subscribeUrl 解密失败: "+err.Error())
				}
			}
		}
	}

	// 链式代理 + 自定义节点
	chainPath := filepath.Join(dir, "proxy_chain.json")
	if raw, err := os.ReadFile(chainPath); err == nil && key != nil {
		if pt, err := DecryptAPEX(key, string(raw)); err == nil {
			var chain map[string]interface{}
			if err := json.Unmarshal([]byte(pt), &chain); err == nil {
				d.Chain = chain
				if arr, ok := chain["nodes"].([]interface{}); ok {
					for _, it := range arr {
						if m, ok := it.(map[string]interface{}); ok {
							d.Nodes = append(d.Nodes, m)
						}
					}
				}
			}
		} else {
			d.Warnings = append(d.Warnings, "proxy_chain.json 解密失败: "+err.Error())
		}
	}

	if strings.Contains(d.SubscribeURL, "example.com") {
		d.Warnings = append(d.Warnings, "订阅地址指向 example.com 占位域名，面板数据可能已失效，请在 VPS 上重新登录面板获取")
	}
	if len(d.Nodes) == 0 && d.SubscribeURL == "" {
		d.Warnings = append(d.Warnings, "没有解析到任何节点或订阅地址")
	}
	return d, nil
}

// DeriveKey 由客户端保存的密钥串派生 AES 密钥（16/24/32 字节直接使用）
func DeriveKey(raw string) []byte {
	s := strings.TrimSpace(raw)
	b, err := base64.StdEncoding.DecodeString(s + strings.Repeat("=", (4-len(s)%4)%4))
	if err != nil {
		b = []byte(s)
	}
	switch len(b) {
	case 16, 24, 32:
		return b
	}
	h := sha256.Sum256(b)
	return h[:]
}

// DecryptAPEX 解密 "APEX\x02" 载荷；也接受 "前缀:base64" 形式
func DecryptAPEX(key []byte, blob string) (string, error) {
	blob = strings.TrimSpace(blob)
	if i := strings.LastIndex(blob, ":"); i > 0 && !strings.HasPrefix(blob, "APEX") {
		// 例如 apex-url-v2:QVBFWA...
		if j := strings.Index(blob, ":"); j > 0 {
			blob = blob[j+1:]
		}
	}
	ct, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.ReplaceAll(blob, "-", "+"), "_", "/") + strings.Repeat("=", (4-len(blob)%4)%4))
	if err != nil {
		ct = []byte(blob)
	}
	if len(ct) < 5+12+16 || string(ct[:4]) != "APEX" {
		return "", fmt.Errorf("不是 APEX 载荷（长度 %d）", len(ct))
	}
	body := ct[5:]
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	pt, err := gcm.Open(nil, body[:12], body[12:], nil)
	if err != nil {
		return "", fmt.Errorf("GCM 解密失败: %w", err)
	}
	return string(pt), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
