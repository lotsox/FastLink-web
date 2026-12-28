package engine

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"flappweb/internal/store"
	"gopkg.in/yaml.v3"
)

// BuildResult 是生成配置的结果
type BuildResult struct {
	YAML       []byte
	ChainName  string
	ProxyNames []string
	Warnings   []string
	// HostIPs 是本次探测到的节点域名可用 IP（供上层缓存，下次探测时作为候选）
	HostIPs map[string][]string
}

func deepCopy(m map[string]interface{}) map[string]interface{} {
	b, _ := json.Marshal(m)
	var out map[string]interface{}
	_ = json.Unmarshal(b, &out)
	return out
}

// GroupAPort 是 A 口（自动/手动混合口）使用的独立 select 代理组名称
const GroupAPort = "A_PORT"

// BuildConfig 生成 mihomo 配置。
// 逻辑：若 entries 非空，则 entry1 -> entry2 -> ... -> exit 形成链式代理；
// 否则直连 exit。
func BuildConfig(cfg *store.Config, nodes []store.Node, entries []string, exit string) (*BuildResult, error) {
	res := &BuildResult{}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("节点列表为空，请先刷新订阅或导入节点")
	}
	byName := map[string]store.Node{}
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		byName[n.Name] = n
		names = append(names, n.Name)
	}
	sort.Strings(names)

	proxies := make([]map[string]interface{}, 0, len(nodes)+len(entries)+2)
	for _, n := range nodes {
		p := deepCopy(n.Raw)
		if _, ok := p["name"]; !ok {
			p["name"] = n.Name
		}
		proxies = append(proxies, p)
	}

	groupItems := make([]string, 0, len(nodes)+2)
	groupItems = append(groupItems, names...)

	// A 口 / 链式自动入口的候选：排除自建 http/socks5 节点（它们通常必须经中转，直接当第一跳会自环或失败）
	bestNames := make([]string, 0, len(names))
	for _, n := range nodes {
		switch strings.ToLower(n.Type) {
		case "http", "socks5", "socks":
			continue
		}
		bestNames = append(bestNames, n.Name)
	}
	sort.Strings(bestNames)
	if len(bestNames) == 0 {
		bestNames = names
	}

	chainName := ""
	switch {
	case exit != "" && cfg.ChainAutoEntry:
		// 链式第一跳走 BEST 组：mihomo 每次拨号都取当前延迟最低的节点
		if _, ok := byName[exit]; !ok {
			return nil, fmt.Errorf("出口节点不存在: %s", exit)
		}
		tag := "CHAIN 自动最快 → " + shortName(exit)
		final := deepCopy(byName[exit].Raw)
		final["name"] = tag
		final["dialer-proxy"] = "BEST"
		proxies = append(proxies, final)
		groupItems = append([]string{tag}, groupItems...)
		chainName = tag
	case exit != "" && len(entries) > 0:
		for _, e := range entries {
			if _, ok := byName[e]; !ok {
				return nil, fmt.Errorf("入口节点不存在: %s", e)
			}
		}
		if _, ok := byName[exit]; !ok {
			return nil, fmt.Errorf("出口节点不存在: %s", exit)
		}
		tag := "CHAIN " + shortName(strings.Join(entries, "+")) + " → " + shortName(exit)
		var prev string
		chainProxies := []map[string]interface{}{}
		for i, e := range entries {
			cp := deepCopy(byName[e].Raw)
			name := fmt.Sprintf("%s-hop%d", truncate(tag, 28), i+1)
			cp["name"] = name
			if prev != "" {
				cp["dialer-proxy"] = prev
			}
			chainProxies = append(chainProxies, cp)
			prev = name
		}
		final := deepCopy(byName[exit].Raw)
		final["name"] = tag
		if prev != "" {
			final["dialer-proxy"] = prev
		}
		chainProxies = append(chainProxies, final)
		proxies = append(proxies, chainProxies...)
		groupItems = append([]string{tag}, groupItems...)
		chainName = tag
	case exit != "":
		if _, ok := byName[exit]; !ok {
			return nil, fmt.Errorf("出口节点不存在: %s", exit)
		}
		groupItems = append([]string{exit}, groupItems...)
	}

	aPortProxies := make([]string, 0, 1+len(bestNames))
	aPortProxies = append(aPortProxies, "BEST")
	aPortProxies = append(aPortProxies, bestNames...)

	groups := []map[string]interface{}{
		{
			"name":    "PROXY",
			"type":    "select",
			"proxies": dedupe(groupItems),
		},
		{
			"name":    GroupAPort,
			"type":    "select",
			"proxies": aPortProxies,
		},
		{
			// A 口 / 链式自动入口用这个组：url-test 持续测速，自动落到延迟最低的节点
			"name":      "BEST",
			"type":      "url-test",
			"url":       SpeedTestURL,
			"interval":  300,
			"tolerance": 50,
			"proxies":   bestNames,
		},
		{
			"name":      "AUTO",
			"type":      "url-test",
			"url":       SpeedTestURL,
			"interval":  300,
			"tolerance": 50,
			"proxies":   names,
		},
		{"name": "BYPASS", "type": "select", "proxies": []string{"DIRECT"}},
	}

	portA := cfg.ListenPort
	portB := cfg.ListenPortB
	if portB <= 0 || portB == portA {
		portB = portA + 1
	}

	c := map[string]interface{}{
		"mixed-port": 0, // 用 listeners 分别绑定 A/B 两个口
		"listeners": []map[string]interface{}{
			{"name": "proxy-a", "type": "mixed", "listen": cfg.ListenAddr, "port": portA, "proxy": GroupAPort},
			{"name": "proxy-b", "type": "mixed", "listen": cfg.ListenAddr, "port": portB, "proxy": "PROXY"},
		},
		"allow-lan":           true,
		"bind-address":        cfg.ListenAddr,
		"mode":                "rule",
		"log-level":           cfg.LogLevel,
		"ipv6":                false,
		"unified-delay":       true,
		"tcp-concurrent":      true,
		"find-process-mode":   "off",
		"external-controller": cfg.APIAddr,
		"secret":              cfg.APISecret,
		"profile":             map[string]interface{}{"store-selected": true, "store-fake-ip": true},
		"sniffer": map[string]interface{}{
			"enable": true,
			"sniff": map[string]interface{}{
				"HTTP": map[string]interface{}{"ports": []int{80, 8080, 8880, 2052, 2082, 2086, 2095}},
				"TLS":  map[string]interface{}{"ports": []int{443, 8443, 2053, 2083, 2087, 2096}},
			},
		},
		"dns": map[string]interface{}{
			"enable":                  true,
			"ipv6":                    false,
			"listen":                  "0.0.0.0:0",
			"enhanced-mode":           "fake-ip",
			"fake-ip-range":           "198.18.0.1/16",
			"use-hosts":               true,
			"default-nameserver":      []string{"223.5.5.5", "119.29.29.29", "1.1.1.1", "8.8.8.8"},
			"nameserver":              []string{"https://223.5.5.5/dns-query", "https://doh.pub/dns-query", "https://1.1.1.1/dns-query", "8.8.8.8"},
			"proxy-server-nameserver": []string{"https://1.1.1.1/dns-query", "https://223.5.5.5/dns-query", "1.1.1.1", "8.8.8.8", "223.5.5.5"},
		},
		"proxies":      proxies,
		"proxy-groups": groups,
		"rules": []string{
			"DOMAIN-SUFFIX,local,DIRECT",
			"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
			"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
			"MATCH,PROXY",
		},
	}

	if cfg.AuthUser != "" && cfg.AuthPass != "" {
		c["authentication"] = []string{cfg.AuthUser + ":" + cfg.AuthPass}
	}

	// 节点域名多 A 轮询时，只把探测到可用的 IP 交给内核（避免拨到死边缘导致全部失败）
	extra := map[string][]string{}
	for h, ips := range cfg.HostCache {
		extra[h] = append(extra[h], ips...)
	}
	for h, ips := range cfg.HostPins {
		extra[h] = append(extra[h], ips...)
	}
	probed, warns := ResolveNodeHosts(nodes, extra, 3*time.Second, 4*time.Second)
	res.Warnings = append(res.Warnings, warns...)
	hostMap := probed
	if len(hostMap) == 0 && len(cfg.HostCache) > 0 {
		// 降级保护：探测全空时沿用上次可用 IP 作为 hosts，避免一次瞬时误判把配置打成无 hosts 全断。
		// 降级结果不回灌 HostCache（res.HostIPs 保持 nil），下次重建仍以新探测为准。
		fallback := map[string][]string{}
		for _, n := range nodes {
			server := strings.TrimSpace(n.Server)
			if ips := cfg.HostCache[server]; len(ips) > 0 {
				fallback[server] = append([]string(nil), ips...)
			}
		}
		if len(fallback) > 0 {
			hostMap = fallback
			res.Warnings = append(res.Warnings, "探测全部失败，沿用上次可用 IP（降级）")
		}
	}
	if len(hostMap) > 0 {
		hosts := map[string]interface{}{}
		for h, ips := range hostMap {
			hosts[h] = ips
		}
		c["hosts"] = hosts
	}
	if len(probed) > 0 {
		res.HostIPs = probed
	}

	out, err := yaml.Marshal(c)
	if err != nil {
		return nil, err
	}
	res.YAML = out
	res.ChainName = chainName
	res.ProxyNames = dedupe(groupItems)
	return res, nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func shortName(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 18 {
		return string(r[:18]) + "…"
	}
	return s
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
