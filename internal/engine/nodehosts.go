package engine

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"flappweb/internal/store"
)

// 机场节点域名常年是多 A 记录轮询：一部分边缘 IP 只对特定线路可达，
// 从海外 VPS 拨过去就是 i/o timeout，而内核默认用公共 DNS 拿到哪个就拨哪个，
// 于是「所有节点一起失败」。这里在生成配置前把候选 IP 全捞出来、逐个 TCP 探测，
// 只把活着的 IP 写进 mihomo 的 hosts 表，让内核跳过死边缘。

// publicResolvers 是候选 IP 的来源，尽量覆盖不同 Anycast/线路
var publicResolvers = []string{"1.1.1.1:53", "8.8.8.8:53", "223.5.5.5:53", "119.29.29.29:53"}

// ResolveNodeHosts 探测节点域名可达 IP，返回 mihomo hosts 表与提示信息。
// 解析与探测都并发执行；整体耗时上限约 dnsBudget + probeBudget。
func ResolveNodeHosts(nodes []store.Node, pins map[string][]string, dnsBudget, probeBudget time.Duration) (map[string][]string, []string) {
	portsByHost := map[string][]int{}
	for _, n := range nodes {
		s := strings.TrimSpace(n.Server)
		if s == "" || net.ParseIP(s) != nil {
			continue // IP 直连的节点不需要处理
		}
		portsByHost[s] = append(portsByHost[s], n.Port)
	}
	if len(portsByHost) == 0 {
		return nil, nil
	}

	hosts := make([]string, 0, len(portsByHost))
	for h := range portsByHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)

	// 阶段一：并发收集候选 IP
	cands := map[string]map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	addIPs := func(host string, ips []string) {
		mu.Lock()
		defer mu.Unlock()
		if cands[host] == nil {
			cands[host] = map[string]bool{}
		}
		for _, raw := range ips {
			if ip := normalizeHostIP(raw); ip != "" {
				cands[host][ip] = true
			}
		}
	}
	for _, h := range hosts {
		host := h
		if ips := pins[host]; len(ips) > 0 {
			addIPs(host, ips)
		}
		wg.Add(1)
		go func() { // 系统解析器多问几次，轮询会给出不同边缘
			defer wg.Done()
			for i := 0; i < 3; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), dnsBudget)
				ips, err := net.DefaultResolver.LookupHost(ctx, host)
				cancel()
				if err == nil {
					addIPs(host, ips)
				}
			}
		}()
		for _, ns := range publicResolvers {
			ns := ns
			wg.Add(1)
			go func() { // 指定公共 DNS，补充系统解析器看不到的边缘
				defer wg.Done()
				r := &net.Resolver{
					PreferGo: true,
					Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
						d := net.Dialer{Timeout: dnsBudget}
						return d.DialContext(ctx, "udp", ns)
					},
				}
				ctx, cancel := context.WithTimeout(context.Background(), dnsBudget)
				defer cancel()
				if ips, err := r.LookupHost(ctx, host); err == nil {
					addIPs(host, ips)
				}
			}()
		}
		// DoH + 后端池兄弟枚举：系统/公共 UDP 解析拿不到或只有死 IP 时的兜底
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			if ips := discoverBackendIPs(ctx, host, 15); len(ips) > 0 {
				addIPs(host, ips)
			}
		}()
	}
	wg.Wait()

	// 阶段二：并发 TCP 探测，任一端口连通即视为可用边缘
	type probe struct {
		host string
		ip   string
	}
	var probes []probe
	for host, set := range cands {
		for ip := range set {
			probes = append(probes, probe{host, ip})
		}
	}

	out := map[string][]string{}
	var warns []string
	for _, h := range hosts {
		if len(cands[h]) == 0 {
			warns = append(warns, fmt.Sprintf("节点域名 %s 解析失败，内核将按原样解析", h))
		}
	}
	if len(probes) > 0 {
		live := make([]bool, len(probes))
		var pw sync.WaitGroup
		sem := make(chan struct{}, 48) // 并发探测限流，避免瞬时大量 SYN 把 NAT/连接跟踪表打满造成假阴性
		for i, p := range probes {
			i, p := i, p
			pw.Add(1)
			go func() {
				defer pw.Done()
				ports := samplePorts(dedupeInts(portsByHost[p.host]), 6)
				for _, port := range ports {
					sem <- struct{}{}
					d := net.Dialer{Timeout: probeBudget}
					conn, err := d.Dial("tcp", net.JoinHostPort(p.ip, fmt.Sprint(port)))
					<-sem
					if err == nil {
						_ = conn.Close()
						live[i] = true
						return
					}
				}
			}()
		}
		pw.Wait()
		for i, p := range probes {
			if live[i] {
				out[p.host] = append(out[p.host], p.ip)
			}
		}
	}

	for _, h := range hosts {
		sort.Strings(out[h])
		total := len(cands[h])
		if total == 0 {
			continue
		}
		alive := len(out[h])
		if alive == 0 {
			warns = append(warns, fmt.Sprintf("节点域名 %s 的 %d 个候选 IP 全部不可达，代理很可能全部失败（机场可能已换线路，请刷新订阅）", h, total))
			delete(out, h)
		} else if alive < total {
			warns = append(warns, fmt.Sprintf("节点域名 %s：%d 个候选 IP 中 %d 个不可达，已固定到 %d 个可用 IP", h, total, total-alive, alive))
		}
	}
	if len(out) == 0 {
		return nil, warns
	}
	return out, warns
}

func dedupeInts(in []int) []int {
	seen := map[int]bool{}
	out := make([]int, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return out
}

// normalizeHostIP 规范化候选地址：接受 IPv4 与 IPv6（含 ::ffff: 映射，归一为 IPv4），
// 丢弃回环、私网、链路本地等不可能作为机场边缘的地址。
func normalizeHostIP(raw string) string {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return ""
	}
	return ip.String()
}

// samplePorts 从已排序的端口表里等距采样至多 max 个端口（含首尾）。
// 节点端口通常相邻（14101..14156），只测最小几个会漏判「部分端口存活」的边缘。
func samplePorts(ports []int, max int) []int {
	if max <= 0 || len(ports) == 0 {
		return nil
	}
	if len(ports) <= max {
		return ports
	}
	if max == 1 {
		return ports[:1]
	}
	out := make([]int, 0, max)
	for i := 0; i < max; i++ {
		idx := i * (len(ports) - 1) / (max - 1)
		out = append(out, ports[idx])
	}
	return out
}
