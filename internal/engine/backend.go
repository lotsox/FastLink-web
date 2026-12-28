package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 机场节点域名是 CNAME → 一个「后端池」名（如 abappls-a02.llguanglisf.com）。
// 后端池里的命字会轮换：a02 消失时 a01/a03/a04… 可能还在且能连通。
// 当系统 DNS 拿不到地址时，这里用 DoH 问一次拿到 CNAME，再枚举同前缀的后端
// 兄弟名逐个解析、探测。这样 web 端自己就能发现活边缘，不依赖外部喂 IP。

// dohEndpoints 是 JSON DoH 端点（均返回 application/dns-json 兼容结构）。
// 两个 %s 依次为 name、qtype（A / AAAA）。
var dohEndpoints = []string{
	"https://223.5.5.5/resolve?name=%s&type=%s",
	"https://dns.alidns.com/resolve?name=%s&type=%s",
	"https://doh.pub/dns-query?name=%s&type=%s",
}

// dohHTTPClient 不走环境代理（DoH 直连更可控），由调用方用 context 控制超时。
var dohHTTPClient = &http.Client{Transport: &http.Transport{Proxy: nil}}

// backendSiblingRE 匹配「前缀-aNN.域名」或「前缀+数字.域名」的后端池名字。
var backendSiblingRE = regexp.MustCompile(`^(.*?[a-z]+-?[a-z]*)(\d+)(\.[a-z0-9.-]+)$`)

type dohAnswer struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// queryDOH 向一个 JSON DoH 端点问 name 的 A/AAAA 记录；返回地址与第一个 CNAME 目标。
func queryDOH(ctx context.Context, endpoint, name, qtype string) (ips []string, cname string, err error) {
	u := fmt.Sprintf(endpoint, url.QueryEscape(name), qtype)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/dns-json")
	req.Header.Set("User-Agent", "flapp-web/doh")
	resp, err := dohHTTPClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, "", err
	}
	var a dohAnswer
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, "", err
	}
	for _, ans := range a.Answer {
		switch ans.Type {
		case 1: // A
			if ip := net.ParseIP(strings.TrimSpace(ans.Data)); ip != nil && ip.To4() != nil {
				ips = append(ips, ip.To4().String())
			}
		case 28: // AAAA
			if ip := net.ParseIP(strings.TrimSpace(ans.Data)); ip != nil && ip.To4() == nil {
				ips = append(ips, ip.String())
			}
		case 5: // CNAME
			if cname == "" {
				cname = strings.TrimSuffix(strings.TrimSpace(ans.Data), ".")
			}
		}
	}
	return dedupeStringsKeepOrder(ips), cname, nil
}

// backendSiblings 由 CNAME 目标推导同池兄弟名。
//
//	abappls-a02.llguanglisf.com → abappls-a01, abappls-a03, ...
//	aflzzls-awssg13.ytcloud01.cc → aflzzls-awssg01, ...
func backendSiblings(cname string, max int) []string {
	cname = strings.TrimSuffix(strings.TrimSpace(cname), ".")
	if cname == "" || max <= 0 {
		return nil
	}
	m := backendSiblingRE.FindStringSubmatch(cname)
	if m == nil {
		return nil
	}
	prefix, digits, rest := m[1], m[2], m[3]
	width := len(digits)
	cur, ok := atoiSafe(digits)
	if !ok {
		return nil
	}
	out := make([]string, 0, max)
	for n := 1; n <= max; n++ {
		if n == cur {
			continue
		}
		out = append(out, fmt.Sprintf("%s%0*d%s", prefix, width, n, rest))
	}
	return out
}

func atoiSafe(s string) (int, bool) {
	v := 0
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
		if v > 100000 {
			return 0, false
		}
	}
	return v, true
}

// discoverBackendIPs 在常规 DNS 拿不到地址时兜底：
// 用 DoH 问节点的 CNAME，枚举后端池兄弟名，逐个解析出 A/AAAA 记录。
func discoverBackendIPs(ctx context.Context, host string, maxSiblings int) []string {
	var cname string
	var ips []string
	for _, ep := range dohEndpoints {
		for _, qt := range []string{"A", "AAAA"} {
			qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			got, cn, err := queryDOH(qctx, ep, host, qt)
			cancel()
			if err != nil {
				continue
			}
			ips = append(ips, got...)
			if cn != "" && cname == "" {
				cname = cn
			}
		}
		if cname != "" || len(ips) > 0 {
			break
		}
	}
	if len(ips) > 0 && cname == "" {
		return dedupeStringsKeepOrder(ips) // 直连就有 A/AAAA 记录，不需要枚举
	}
	if cname == "" {
		return ips
	}
	sibs := backendSiblings(cname, maxSiblings)
	if len(sibs) == 0 {
		return ips
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, s := range sibs {
		s := s
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, ep := range dohEndpoints {
				gotAny := false
				for _, qt := range []string{"A", "AAAA"} {
					sctx, scancel := context.WithTimeout(ctx, 4*time.Second)
					got, _, err := queryDOH(sctx, ep, s, qt)
					scancel()
					if err == nil && len(got) > 0 {
						mu.Lock()
						ips = append(ips, got...)
						mu.Unlock()
						gotAny = true
					}
				}
				if gotAny {
					return
				}
			}
		}()
	}
	wg.Wait()
	return dedupeStringsKeepOrder(ips)
}

func dedupeStringsKeepOrder(in []string) []string {
	seen := make(map[string]bool, len(in))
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
