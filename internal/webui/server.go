package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"flappweb/internal/clientimport"
	"flappweb/internal/engine"
	"flappweb/internal/panel"
	"flappweb/internal/store"
	"flappweb/internal/subparse"
)

//go:embed assets/*
var assets embed.FS

type Server struct {
	cfg          *store.Config
	eng          *engine.Engine
	panel        *panel.Client
	sessions     map[string]time.Time
	mu           sync.Mutex
	lastPull     string
	autoMsg      string
	healthA      HealthResult
	healthB      HealthResult
	lastLoginTry time.Time
	// 自动测速结果
	delays   map[string]int
	bestNode string
	speedAt  int64
	// 自愈：连续失败计数与上次自愈时间
	failStreak   int
	lastRecover  time.Time
	recoverCount int
	restartMu    sync.Mutex
}

func New(cfg *store.Config, eng *engine.Engine) *Server {
	pc := panel.New(cfg.FetchProxy)
	pc.Prefix = cfg.APIPrefix
	return &Server{
		cfg:      cfg,
		eng:      eng,
		panel:    pc,
		sessions: map[string]time.Time{},
	}
}

// newPanel 构造带 API 前缀的面板客户端
func (s *Server) newPanel(proxy string) *panel.Client {
	c := panel.New(proxy)
	c.Prefix = s.cfg.APIPrefix
	return c
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", s.handleLogout)
	mux.HandleFunc("/api/state", s.auth(s.handleState))
	mux.HandleFunc("/api/panel/login", s.auth(s.handlePanelLogin))
	mux.HandleFunc("/api/sub/refresh", s.auth(s.handleSubRefresh))
	mux.HandleFunc("/api/sub/manual", s.auth(s.handleSubManual))
	mux.HandleFunc("/api/sub/pull", s.auth(s.handleSubPull))
	mux.HandleFunc("/api/sub/url", s.auth(s.handleSubURL))
	mux.HandleFunc("/api/sub/export", s.auth(s.handleClashExportLink))
	mux.HandleFunc("GET /sub/{port}/{token}", s.handleClashExport)
	mux.HandleFunc("/api/nodes", s.auth(s.handleNodes))
	mux.HandleFunc("/api/nodes/custom", s.auth(s.handleCustomNode))
	mux.HandleFunc("/api/nodes/clash", s.auth(s.handleNodesClash))
	mux.HandleFunc("/api/chain", s.auth(s.handleChain))
	mux.HandleFunc("/api/inbound", s.auth(s.handleInbound))
	mux.HandleFunc("/api/engine", s.auth(s.handleEngine))
	mux.HandleFunc("/api/logs", s.auth(s.handleLogs))
	mux.HandleFunc("/api/config.yaml", s.auth(s.handleConfigYAML))
	mux.HandleFunc("/api/node/delay", s.auth(s.handleDelay))
	mux.HandleFunc("/api/nodes/speedtest", s.auth(s.handleSpeedtest))
	mux.HandleFunc("/api/speed/auto", s.auth(s.handleSpeedAuto))
	mux.HandleFunc("/api/node/select", s.auth(s.handleSelect))
	mux.HandleFunc("/api/runtime", s.auth(s.handleRuntime))
	mux.HandleFunc("/api/panel/diagnose", s.auth(s.handleDiagnose))
	mux.HandleFunc("/api/panel/discover", s.auth(s.handleDiscover))
	mux.HandleFunc("/api/selfcheck", s.auth(s.handleSelfcheck))
	mux.HandleFunc("/api/import/client", s.auth(s.handleImportClient))
	mux.HandleFunc("/api/sub/auto", s.auth(s.handleSubAuto))
	mux.HandleFunc("/api/health", s.auth(s.handleHealthNow))
	mux.HandleFunc("/api/admin/password", s.auth(s.handleAdminPassword))
	return mux
}

// ---------- 静态资源 ----------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" {
		p = "index.html"
	}
	b, err := assets.ReadFile("assets/" + p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch {
	case strings.HasSuffix(p, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case strings.HasSuffix(p, ".js"):
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case strings.HasSuffix(p, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// ---------- 会话 ----------

func (s *Server) newSession() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	id := base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	s.sessions[id] = time.Now().Add(7 * 24 * time.Hour)
	s.mu.Unlock()
	return id
}

func (s *Server) validSession(r *http.Request) bool {
	c, err := r.Cookie("flapp_sess")
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.sessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.sessions, c.Value)
		return false
	}
	return true
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validSession(r) {
			writeJSON(w, 401, map[string]interface{}{"ok": false, "error": "未登录"})
			return
		}
		h(w, r)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	if in.Username != "" && in.Username != s.cfg.AdminUser {
		writeJSON(w, 401, map[string]interface{}{"ok": false, "error": "用户名或password错误"})
		return
	}
	if !store.CheckPassword(s.cfg.AdminPass, in.Password, s.cfg.AdminSalt) {
		writeJSON(w, 401, map[string]interface{}{"ok": false, "error": "用户名或password错误"})
		return
	}
	id := s.newSession()
	http.SetCookie(w, &http.Cookie{
		Name: "flapp_sess", Value: id, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600,
	})
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("flapp_sess"); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "flapp_sess", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

// ---------- 状态 ----------

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	c := s.cfg
	nodeNames := make([]string, 0, len(c.Nodes))
	type nodeBrief struct {
		Name   string `json:"name"`
		Type   string `json:"type"`
		Server string `json:"server"`
		Port   int    `json:"port"`
	}
	briefs := make([]nodeBrief, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeNames = append(nodeNames, n.Name)
		briefs = append(briefs, nodeBrief{n.Name, n.Type, n.Server, n.Port})
	}
	sort.Strings(nodeNames)
	st := s.eng.Status()
	delays, bestNode, speedAt := s.speedState()
	hA, hB := s.healthState()
	routes := s.routeInfo(delays, hA, hB)
	writeJSON(w, 200, map[string]interface{}{
		"ok":         true,
		"admin_user": c.AdminUser,
		"panel": map[string]interface{}{
			"base":        c.PanelBase,
			"email":       c.PanelEmail,
			"has_token":   c.PanelToken != "",
			"sub_url":     c.SubURL,
			"fetch_proxy": c.FetchProxy,
		},
		"account": c.Account,
		"nodes":   briefs,
		"chain": map[string]interface{}{
			"exit":       c.ExitNode,
			"entry":      c.EntryNodes,
			"auto_entry": c.ChainAutoEntry,
		},
		"inbound": map[string]interface{}{
			"listen":     c.ListenAddr,
			"host":       c.PublicHost,
			"port":       c.ListenPort,
			"port_b":     portB(c),
			"user":       c.AuthUser,
			"password":   c.AuthPass,
			"endpoint":   fmt.Sprintf("%s:%d", c.ListenAddr, c.ListenPort),
			"endpoint_a": fmt.Sprintf("%s:%d", c.ListenAddr, c.ListenPort),
			"endpoint_b": fmt.Sprintf("%s:%d", c.ListenAddr, portB(c)),
			"export":     exportInfo(),
		},
		"routes": routes,
		"engine": map[string]interface{}{
			"status": st,
			"api":    c.APIAddr,
			"core":   c.CorePath,
		},
		"last_pull": s.lastPull,
		"health":    hB,
		"health_a":  hA,
		"health_b":  hB,
		"self_heal": map[string]interface{}{
			"fail_streak": s.failStreak,
			"count":       s.recoverCount,
			"last_at":     s.lastRecover.Unix(),
		},
		"delays":        delays,
		"best_node":     bestNode,
		"speed_at":      speedAt,
		"speed_minutes": s.cfg.SpeedMinutes,
		"speed_hours":   speedHours(s.cfg.SpeedMinutes),
		"api_prefix":    c.APIPrefix,
		"auto_refresh":  map[string]interface{}{"hours": c.SubRefreshHours, "message": s.autoMsg},
	})
}

// ---------- 面板 ----------

func (s *Server) handlePanelLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Base       string `json:"base"`
		Email      string `json:"email"`
		Password   string `json:"password"`
		FetchProxy string `json:"fetch_proxy"`
		APIPrefix  string `json:"api_prefix"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	// 冷却：手动登录 30 分钟内只允许一次（面板对频繁登录/探测很敏感）
	if s.cfg.LastPanelLogin > 0 {
		if left := 30*time.Minute - time.Since(time.Unix(s.cfg.LastPanelLogin, 0)); left > 0 {
			writeJSON(w, 429, map[string]interface{}{
				"ok":    false,
				"error": fmt.Sprintf("登录冷却中：请 %.0f 分钟后再试（防止面板风控）", left.Minutes()),
				"hint":  "面板连不上时反复点登录没有意义，还会把来源 IP 打进风控。需要节点请用「手动导入」或节点同步。",
			})
			return
		}
	}
	s.cfg.LastPanelLogin = time.Now().Unix()
	_ = store.Save()
	if in.FetchProxy != s.cfg.FetchProxy {
		s.cfg.FetchProxy = in.FetchProxy
		_ = store.Save()
	}
	if in.APIPrefix != "" && in.APIPrefix != s.cfg.APIPrefix {
		s.cfg.APIPrefix = in.APIPrefix
		s.panel.Prefix = in.APIPrefix
		_ = store.Save()
	}
	// 未填面板地址时，先按客户端的方式从远程配置源发现域名
	var found []string
	if strings.TrimSpace(in.Base) == "" {
		dctx, dcancel := context.WithTimeout(context.Background(), 12*time.Second)
		if rc, _ := s.newPanel(s.cfg.FetchProxy).DiscoverDomains(dctx, ""); rc != nil {
			for _, d := range rc.Domains {
				if !strings.HasPrefix(d, "http://") && !strings.HasPrefix(d, "https://") {
					d = "https://" + strings.TrimRight(d, "/")
				}
				found = append(found, d)
			}
			if rc.APIPrefix != "" {
				s.cfg.APIPrefix = rc.APIPrefix
				s.panel.Prefix = rc.APIPrefix
			}
		}
		dcancel()
	}

	bases := []string{}
	if in.Base != "" {
		bases = append(bases, in.Base)
	}
	bases = append(bases, found...)
	bases = append(bases, s.cfg.PanelExtra...)
	bases = append(bases, panel.DefaultDomains...)
	bases = dedupeStrings(bases)

	type attempt struct {
		client *panel.Client
		via    string
	}
	attempts := []attempt{{s.newPanel(s.cfg.FetchProxy), "direct"}}
	if s.eng.Status().Running {
		attempts = append(attempts, attempt{s.newPanel(s.engineProxyURL()), "via-node"})
	}

	var errs []string
	deadline := time.Now().Add(45 * time.Second)
	for _, at := range attempts {
		for _, base := range bases {
			base = strings.TrimRight(base, "/")
			if time.Now().After(deadline) {
				errs = append(errs, fmt.Sprintf("[%s] %s: 超过总超时，跳过", at.via, hostOf(base)))
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			lr, err := at.client.Login(ctx, base, in.Email, in.Password)
			if err != nil {
				errs = append(errs, fmt.Sprintf("[%s] %s: %v", at.via, hostOf(base), err))
				cancel()
				continue
			}
			s.panel = at.client
			s.cfg.PanelBase = base
			s.cfg.PanelEmail = in.Email
			s.cfg.PanelToken = lr.Token
			s.cfg.PanelSecret = in.Password
			if subURL, err := at.client.GetSubscribeURL(ctx, base, lr.Token); err != nil {
				errs = append(errs, fmt.Sprintf("[%s] %s: 取订阅地址失败: %v", at.via, hostOf(base), err))
			} else {
				if panel.IsPlaceholderHost(subURL) {
					// 面板下发的订阅地址常带占位主机（api.example.com），换成真实面板域名
					subURL = panel.ReplaceHost(subURL, base)
				}
				s.cfg.SubURL = subURL
			}
			if info, err := at.client.UserInfo(ctx, base, lr.Token); err == nil {
				applyUserInfo(&s.cfg.Account, info)
			}
			_ = store.Save()
			cancel()
			writeJSON(w, 200, map[string]interface{}{"ok": true, "base": base, "sub_url": s.cfg.SubURL, "via": at.via, "errors": errs})
			return
		}
	}
	writeJSON(w, 502, map[string]interface{}{
		"ok":     false,
		"error":  "面板服务不可达（直连 + 经节点、3 个域名均失败）",
		"hint":   "这是面板侧连不上，不是账号问题。已有可用订阅链接的话，直接在「手动导入」粘贴即可，不用登录面板。",
		"errors": errs,
	})
}

func (s *Server) handleSubRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// 有 token 时优先重新拉取订阅地址，避免地址过期
	if s.cfg.PanelToken != "" && s.cfg.PanelBase != "" {
		if u, err := s.panel.GetSubscribeURL(ctx, s.cfg.PanelBase, s.cfg.PanelToken); err == nil && u != "" {
			if panel.IsPlaceholderHost(u) {
				u = panel.ReplaceHost(u, s.cfg.PanelBase)
			}
			s.cfg.SubURL = u
		}
	}
	if s.cfg.SubURL == "" {
		writeJSON(w, 400, map[string]interface{}{
			"ok":    false,
			"error": "尚未配置订阅地址",
			"hint":  "「面板登录」与 Web 管理登录是两件事：面板登录成功才会写入订阅地址。面板连不上时，请在「手动导入」粘贴订阅链接或节点 YAML。",
		})
		return
	}
	sub, via, finalURL, err := s.fetchSubscription(ctx, s.cfg.SubURL)
	if err != nil {
		writeJSON(w, 502, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	if finalURL != "" && finalURL != s.cfg.SubURL {
		s.cfg.SubURL = finalURL // 占位主机已被替换成可用面板域名，落盘复用
	}
	n, err := s.applySubscription(sub.Body, sub.UserInfo, "subscription")
	if err != nil {
		writeJSON(w, 502, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	_ = store.Save()
	s.lastPull = time.Now().Format("2006-01-02 15:04:05")
	writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": n, "via": via, "sub_url": s.cfg.SubURL})
}

func (s *Server) handleSubManual(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL  string `json:"url"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	if strings.TrimSpace(in.URL) != "" && strings.TrimSpace(in.Text) == "" {
		sub, via, finalURL, err := s.fetchSubscription(ctx, strings.TrimSpace(in.URL))
		if err != nil {
			writeJSON(w, 502, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		s.cfg.SubURL = finalURL
		n, err := s.applySubscription(sub.Body, sub.UserInfo, "subscription")
		if err != nil {
			_ = store.Save()
			writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": len(s.cfg.Nodes), "source": "url", "via": via, "sub_url": s.cfg.SubURL, "warn": err.Error()})
			return
		}
		_ = store.Save()
		writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": n, "source": "url", "via": via, "sub_url": s.cfg.SubURL})
		return
	}

	text := in.Text
	nodes, errs := subparse.ParseShareLinks(text)
	src := "manual"
	if len(nodes) == 0 {
		// 也可能是 YAML
		if n2, _, err := subparse.ParseClash([]byte(text)); err == nil {
			nodes = n2
			src = "yaml"
			errs = nil
		}
	}
	if len(nodes) == 0 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "未能解析出任何节点", "errors": errs})
		return
	}
	s.cfg.Nodes = mergeCustomNodes(s.cfg, nodes)
	s.cfg.SubRaw = text
	s.cfg.Account.Source = src
	s.cfg.Account.LastRefresh = time.Now().Unix()
	fixChain(s.cfg)
	_ = store.Save()
	msg := ""
	if s.eng.Status().Running {
		if err := s.restart(); err != nil {
			msg = "已保存，但重启内核失败: " + err.Error()
		} else {
			msg = "已保存并重启内核"
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": len(s.cfg.Nodes), "errors": errs, "source": src, "message": msg})
}

// subPullCandidates 为「直接填 Clash 订阅地址」准备的候选：
// 很多面板按 UA 或 flag 参数决定返回 Clash YAML 还是 base64 节点列表，
// 原地址失败时依次尝试 flag=clash / flag=mihomo。
func subPullCandidates(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := []string{raw}
	if !strings.Contains(raw, "flag=") {
		sep := "?"
		if strings.Contains(raw, "?") {
			sep = "&"
		}
		out = append(out, raw+sep+"flag=clash", raw+sep+"flag=mihomo")
	}
	return out
}

// handleSubPull 拉取一个 Clash 订阅地址并应用到内核。
// 与 /api/sub/manual 的区别：专为「外部 Clash 订阅」设计，带 flag 回退，
// 并且成功后重启内核，保证界面上的节点和实际运行的一致。
func (s *Server) handleSubPull(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL  string `json:"url"`
		Keep bool   `json:"keep_custom"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	u := strings.TrimSpace(in.URL)
	if u == "" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请填写 Clash 订阅地址"})
		return
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "订阅地址必须以 http:// 或 https:// 开头"})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	var errs []string
	for _, cand := range subPullCandidates(u) {
		sub, via, finalURL, err := s.fetchSubscription(ctx, cand)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s：%v", shortURLLabel(cand), err))
			continue
		}
		n, aerr := s.applySubscription(sub.Body, sub.UserInfo, "subscription")
		if aerr != nil {
			errs = append(errs, fmt.Sprintf("%s：%v", shortURLLabel(cand), aerr))
			continue
		}
		if finalURL != "" {
			s.cfg.SubURL = finalURL
		}
		if !in.Keep {
			// 用户明确要求不保留：直接清掉链式引用，避免指向已不存在的节点
			s.cfg.ExitNode = ""
			s.cfg.EntryNodes = nil
			s.cfg.ChainAutoEntry = false
		}
		fixChain(s.cfg)
		_ = store.Save()
		msg := "已应用"
		if s.eng.Status().Running {
			if rerr := s.restart(); rerr != nil {
				msg = "已保存，但重启内核失败: " + rerr.Error()
			} else {
				msg = "已应用并重启内核"
			}
		}
		writeJSON(w, 200, map[string]interface{}{
			"ok": true, "nodes": n, "total": len(s.cfg.Nodes), "via": via,
			"message": msg, "sub_url": s.cfg.SubURL,
		})
		return
	}
	writeJSON(w, 502, map[string]interface{}{
		"ok": false, "error": "拉取失败", "details": errs,
		"hint": "先在浏览器里打开该订阅地址，确认能直接下载到 Clash 配置（而不是登录页）；部分机场需要在地址后加 &flag=clash。",
	})
}

// shortURLLabel 去掉 token 等敏感部分，只留主机与路径前缀，便于展示错误
func shortURLLabel(raw string) string {
	pu, err := url.Parse(raw)
	if err != nil {
		return "订阅地址"
	}
	label := pu.Host + pu.Path
	if len(label) > 48 {
		label = label[:48] + "…"
	}
	return label
}

// handleSubURL 返回当前保存的订阅地址（用于新浏览器恢复）
func (s *Server) handleSubURL(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{"ok": true, "sub_url": s.cfg.SubURL})
}

func (s *Server) applySubscription(body []byte, userinfo, source string) (int, error) {
	nodes, _, err := subparse.ParseClash(body)
	if err != nil {
		// 可能是分享链接列表
		ns, errs := subparse.ParseShareLinks(string(body))
		if len(ns) == 0 {
			return 0, fmt.Errorf("订阅解析失败: %v; %v", err, errs)
		}
		nodes = ns
	}
	s.cfg.Nodes = mergeCustomNodes(s.cfg, nodes)
	s.cfg.SubRaw = string(body)
	s.cfg.Account.Source = source
	s.cfg.Account.LastRefresh = time.Now().Unix()
	if userinfo != "" {
		s.cfg.Account.SubUserInfo = userinfo
		u, d, t, e := panel.ParseUserInfo(userinfo)
		s.cfg.Account.Upload, s.cfg.Account.Download = u, d
		if t > 0 {
			s.cfg.Account.Total = t
		}
		if e > 0 {
			s.cfg.Account.ExpireUnix = e
		}
	}
	fixChain(s.cfg)
	return len(nodes), nil
}

// mergeCustomNodes 在导入订阅时保留用户自建节点。
// 订阅里通常只有机场节点，而链式的出口往往是自建落地（如 clean）；
// 直接整体替换会把它删掉，导致链式静默失效。判定标准：旧节点里
// 名字不在新列表、且被链式引用（出口或入口）的，视为自建节点保留。
func mergeCustomNodes(c *store.Config, fresh []store.Node) []store.Node {
	if c == nil || len(c.Nodes) == 0 {
		return fresh
	}
	inFresh := map[string]bool{}
	for _, n := range fresh {
		inFresh[n.Name] = true
	}
	referenced := map[string]bool{}
	for _, e := range c.EntryNodes {
		referenced[e] = true
	}
	if c.ExitNode != "" {
		referenced[c.ExitNode] = true
	}
	out := make([]store.Node, 0, len(fresh)+4)
	out = append(out, fresh...)
	for _, n := range c.Nodes {
		if inFresh[n.Name] {
			continue
		}
		if n.Custom || referenced[n.Name] {
			out = append(out, n)
		}
	}
	return out
}

func fixChain(c *store.Config) {
	exists := map[string]bool{}
	for _, n := range c.Nodes {
		exists[n.Name] = true
	}
	var keep []string
	for _, e := range c.EntryNodes {
		if exists[e] {
			keep = append(keep, e)
		}
	}
	c.EntryNodes = keep
	if c.ExitNode != "" && !exists[c.ExitNode] {
		c.ExitNode = ""
	}
}

// ---------- 节点 ----------

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": s.cfg.Nodes})
}

func (s *Server) handleChain(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Exit      string   `json:"exit"`
		Entries   []string `json:"entries"`
		AutoEntry bool     `json:"auto_entry"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	// 校验
	exists := map[string]bool{}
	for _, n := range s.cfg.Nodes {
		exists[n.Name] = true
	}
	if in.Exit != "" && !exists[in.Exit] {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "出口节点不存在"})
		return
	}
	if in.AutoEntry {
		in.Entries = nil // 自动入口时忽略固定入口
	}
	for _, e := range in.Entries {
		if !exists[e] {
			writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "入口节点不存在: " + e})
			return
		}
	}
	if len(in.Entries) == 0 && in.Exit == "" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请至少选择一个节点"})
		return
	}
	s.cfg.ExitNode = in.Exit
	s.cfg.EntryNodes = in.Entries
	s.cfg.ChainAutoEntry = in.AutoEntry && in.Exit != ""
	_ = store.Save()
	res, err := engine.BuildConfig(s.cfg, s.cfg.Nodes, s.cfg.EntryNodes, s.cfg.ExitNode)
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	msg := "已保存"
	if s.eng.Status().Running {
		if err := s.restart(); err != nil {
			msg = "已保存，但重启内核失败: " + err.Error()
		} else {
			msg = "已保存并重启内核"
		}
	}
	// 自建节点（http/socks5）通常只放行机场中转 IP，单独当出口一般不通
	if !s.cfg.ChainAutoEntry && len(in.Entries) == 0 && in.Exit != "" {
		for _, n := range s.cfg.Nodes {
			if n.Name != in.Exit {
				continue
			}
			switch strings.ToLower(n.Type) {
			case "http", "socks5", "socks":
				msg += "；注意：出口 " + n.Name + " 是自建节点，单独直连通常不通，需在左栏选一个机场线路作入口"
			}
			break
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "message": msg, "chain": res.ChainName})
}

func (s *Server) handleInbound(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Listen string `json:"listen"`
		Host   string `json:"host"`
		Port   int    `json:"port"`
		PortB  int    `json:"port_b"`
		User   string `json:"user"`
		Pass   string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	if in.Port < 1 || in.Port > 65535 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "A 口端口无效"})
		return
	}
	if in.PortB == 0 {
		in.PortB = s.cfg.ListenPortB
	}
	if in.PortB < 1 || in.PortB > 65535 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "B 口端口无效"})
		return
	}
	if in.PortB == in.Port {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "A/B 端口不能相同"})
		return
	}
	if in.Listen == "" {
		in.Listen = "0.0.0.0"
	}
	if (in.User == "") != (in.Pass == "") {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "用户名和密码需同时填写，或同时留空以关闭鉴权"})
		return
	}
	// 只有影响监听/鉴权的字段变了才重启内核；只改「对外地址」不该打断连接
	s.cfg.Mu.Lock()
	needRestart := s.cfg.ListenAddr != in.Listen || s.cfg.ListenPort != in.Port ||
		s.cfg.ListenPortB != in.PortB || s.cfg.AuthUser != in.User || s.cfg.AuthPass != in.Pass
	s.cfg.ListenAddr, s.cfg.ListenPort, s.cfg.ListenPortB = in.Listen, in.Port, in.PortB
	s.cfg.PublicHost = strings.TrimSpace(in.Host)
	s.cfg.AuthUser, s.cfg.AuthPass = in.User, in.Pass
	s.cfg.Mu.Unlock()
	_ = store.Save()
	msg := "已保存"
	if needRestart && s.eng.Status().Running {
		if err := s.restart(); err != nil {
			msg = "已保存，但重启内核失败: " + err.Error()
		} else {
			msg = "已保存并重启内核"
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "message": msg})
}

// ---------- 内核 ----------

func (s *Server) buildAndStart() error {
	res, err := engine.BuildConfig(s.cfg, s.cfg.Nodes, s.cfg.EntryNodes, s.cfg.ExitNode)
	if err != nil {
		return err
	}
	if s.cfg.LearnHostIPs(res.HostIPs) {
		_ = store.Save()
	}
	if err := s.eng.Start(s.cfg.CorePath, store.DataDir(), res.YAML, s.cfg.ListenPort); err != nil {
		return err
	}
	// 再确认 B 口（链式）也真的监听上了
	pb := portB(s.cfg)
	if c, derr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", pb), 2*time.Second); derr != nil {
		return fmt.Errorf("B 口 %d 未监听（可能被占用）: %v", pb, derr)
	} else {
		_ = c.Close()
	}
	return nil
}

func (s *Server) restart() error {
	_ = s.eng.Stop()
	time.Sleep(300 * time.Millisecond)
	return s.buildAndStart()
}

func (s *Server) handleEngine(w http.ResponseWriter, r *http.Request) {
	action := r.URL.Query().Get("action")
	var err error
	switch action {
	case "start":
		if s.eng.Status().Running {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "message": "内核已在运行"})
			return
		}
		err = s.buildAndStart()
	case "stop":
		err = s.eng.Stop()
	case "restart":
		err = s.restart()
	default:
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "未知动作"})
		return
	}
	if err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "status": s.eng.Status()})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 {
		n = 200
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "lines": s.eng.Logs(n)})
}

func (s *Server) handleConfigYAML(w http.ResponseWriter, r *http.Request) {
	res, err := engine.BuildConfig(s.cfg, s.cfg.Nodes, s.cfg.EntryNodes, s.cfg.ExitNode)
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="config.yaml"`)
	_, _ = w.Write(res.YAML)
}

func (s *Server) handleDelay(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if !s.eng.Status().Running {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "内核未运行"})
		return
	}
	ctx, cancel := contextWithTimeout(12 * time.Second)
	defer cancel()
	d, err := s.eng.Delay(ctx, in.Name, "http://cp.cloudflare.com/generate_204")
	if err != nil {
		writeJSON(w, 200, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "delay": d})
}

// speedEntry 是单节点测速结果
type speedEntry struct {
	Name  string `json:"name"`
	Delay int    `json:"delay"`
	OK    bool   `json:"ok"`
}

// runSpeedtest 并发测所有节点，返回按延迟升序的结果，并记录最快节点
func (s *Server) runSpeedtest() []speedEntry {
	names := make([]string, 0, len(s.cfg.Nodes))
	for _, n := range s.cfg.Nodes {
		names = append(names, n.Name)
	}
	out := make([]speedEntry, 0, len(names))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	for _, name := range names {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			d, err := s.eng.Delay(ctx, n, engine.SpeedTestURL)
			cancel()
			e := speedEntry{Name: n, OK: err == nil && d > 0, Delay: d}
			if !e.OK {
				e.Delay = 0
			}
			mu.Lock()
			out = append(out, e)
			mu.Unlock()
		}(name)
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool {
		if out[i].OK != out[j].OK {
			return out[i].OK
		}
		if out[i].OK {
			return out[i].Delay < out[j].Delay
		}
		return out[i].Name < out[j].Name
	})
	s.mu.Lock()
	s.delays = make(map[string]int, len(out))
	best := ""
	for _, e := range out {
		s.delays[e.Name] = e.Delay
		if e.OK && best == "" {
			best = e.Name
		}
	}
	s.bestNode = best
	s.speedAt = time.Now().Unix()
	s.mu.Unlock()
	return out
}

// handleSpeedtest 手动触发一次全量测速
func (s *Server) handleSpeedtest(w http.ResponseWriter, r *http.Request) {
	if !s.eng.Status().Running {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "内核未运行"})
		return
	}
	res := s.runSpeedtest()
	best := ""
	if len(res) > 0 && res[0].OK {
		best = res[0].Name
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "results": res, "best": best, "checked_at": time.Now().Unix()})
}

func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Group string `json:"group"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Group == "" {
		in.Group = "PROXY"
	}
	ctx, cancel := contextWithTimeout(10 * time.Second)
	defer cancel()
	if err := s.eng.Select(ctx, in.Group, in.Name); err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

// handleRuntime 返回内核运行时的代理组状态（当前选中项）
func (s *Server) handleRuntime(w http.ResponseWriter, r *http.Request) {
	if !s.eng.Status().Running {
		writeJSON(w, 200, map[string]interface{}{"ok": false, "error": "内核未运行"})
		return
	}
	ctx, cancel := contextWithTimeout(8 * time.Second)
	defer cancel()
	raw, err := s.eng.Proxies(ctx)
	if err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	out := map[string]interface{}{}
	if m, ok := raw["proxies"].(map[string]interface{}); ok {
		for name, v := range m {
			pm, _ := v.(map[string]interface{})
			typ, _ := pm["type"].(string)
			if typ != "Selector" && typ != "URLTest" && typ != "Fallback" && typ != "LoadBalance" && typ != "Relay" {
				continue
			}
			now, _ := pm["now"].(string)
			all := []string{}
			if arr, ok := pm["all"].([]interface{}); ok {
				for _, a := range arr {
					if str, ok := a.(string); ok {
						all = append(all, str)
					}
				}
			}
			out[name] = map[string]interface{}{"type": typ, "now": now, "all": all}
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "groups": out})
}

// handleDiscover 按客户端的方式从远程配置源发现面板域名（XOR+Base64 配置）
func (s *Server) handleDiscover(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	type attempt struct {
		client *panel.Client
		via    string
	}
	attempts := []attempt{{s.newPanel(s.cfg.FetchProxy), "direct"}}
	if s.eng.Status().Running {
		attempts = append(attempts, attempt{s.newPanel(s.engineProxyURL()), "via-node"})
	}
	type srcErr struct {
		Source string `json:"source"`
		Via    string `json:"via"`
		Error  string `json:"error"`
	}
	allErrs := []srcErr{}
	for _, at := range attempts {
		rc, errs := at.client.DiscoverDomains(ctx, "")
		for src, e := range errs {
			allErrs = append(allErrs, srcErr{Source: src, Via: at.via, Error: e})
		}
		if rc != nil {
			writeJSON(w, 200, map[string]interface{}{
				"ok":         true,
				"via":        at.via,
				"source":     rc.Raw,
				"domains":    rc.Domains,
				"api_prefix": rc.APIPrefix,
				"panel_type": rc.PanelType,
				"errors":     allErrs,
			})
			return
		}
	}
	writeJSON(w, 502, map[string]interface{}{
		"ok":     false,
		"error":  "远程配置源全部不可达，拿不到面板域名",
		"hint":   "这些源（remote-config.json）是客户端唯一的域名来源；源挂了就只能手填面板地址，或用能用的环境里导出的订阅链接。",
		"errors": allErrs,
	})
}

// handleDiagnose 逐个探测面板域名是否可达，便于在 VPS 上排障
func (s *Server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	bases := dedupeStrings(append(append([]string{}, s.cfg.PanelExtra...), panel.DefaultDomains...))
	type result struct {
		Base string `json:"base"`
		OK   bool   `json:"ok"`
		Info string `json:"info"`
	}
	out := []result{}
	for _, b := range bases {
		ctx, cancel := contextWithTimeout(12 * time.Second)
		err := s.panel.Probe(ctx, b)
		cancel()
		if err != nil {
			out = append(out, result{b, false, err.Error()})
		} else {
			out = append(out, result{b, true, "ok"})
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "results": out, "fetch_proxy": s.cfg.FetchProxy})
}

// speedHours 把内部分钟值换成小时给前端展示（<=0 表示关闭）
func speedHours(minutes int) int {
	if minutes <= 0 {
		return 0
	}
	return minutes / 60
}

// portB 返回 B 口（链式）端口，缺失时按 A+1 推导
func portB(c *store.Config) int {
	if c.ListenPortB > 0 && c.ListenPortB != c.ListenPort {
		return c.ListenPortB
	}
	if c.ListenPort > 0 {
		return c.ListenPort + 1
	}
	return 7891
}

// engineProxyURL 返回"经本机内核回环"的代理地址（用于面板被墙时的自愈拉取）。
// 走 B 口（链式），因为链式才是真正能出网的那条。
func (s *Server) engineProxyURL() string {
	host := s.cfg.ListenAddr
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	u := url.URL{
		Scheme: "socks5",
		Host:   fmt.Sprintf("%s:%d", host, portB(s.cfg)),
	}
	if s.cfg.AuthUser != "" {
		u.User = url.UserPassword(s.cfg.AuthUser, s.cfg.AuthPass)
	}
	return u.String()
}

// fetchWithSelfHeal 先直连拉取；失败且内核在跑时，改走"经已选节点"回环拉取
func (s *Server) fetchWithSelfHeal(ctx context.Context, subURL string) (*panel.Subscription, string, error) {
	sub, err := s.panel.FetchSubscription(ctx, subURL, s.cfg.SubUA)
	if err == nil {
		return sub, "direct", nil
	}
	firstErr := err
	if !s.eng.Status().Running {
		return nil, "direct", firstErr
	}
	alt := s.newPanel(s.engineProxyURL())
	sub2, err2 := alt.FetchSubscription(ctx, subURL, s.cfg.SubUA)
	if err2 == nil {
		return sub2, "via-node", nil
	}
	return nil, "direct", fmt.Errorf("直连失败: %v；经节点回环也失败: %v", firstErr, err2)
}

// subURLCandidates 返回订阅地址的候选列表：原地址优先。
// 客户端缓存的订阅地址主机是占位值 api.example.com，真实主机需用面板域名替换，
// 因此占位时再按「面板地址 → 额外域名 → 内置域名」逐个替换出候选。
func (s *Server) subURLCandidates(subURL string) []string {
	subURL = strings.TrimSpace(subURL)
	if subURL == "" {
		return nil
	}
	out := []string{subURL}
	if panel.IsPlaceholderHost(subURL) {
		bases := []string{}
		if s.cfg.PanelBase != "" {
			bases = append(bases, s.cfg.PanelBase)
		}
		bases = append(bases, s.cfg.PanelExtra...)
		bases = append(bases, panel.DefaultDomains...)
		for _, b := range dedupeStrings(bases) {
			if c := panel.ReplaceHost(subURL, b); c != subURL {
				out = append(out, c)
			}
		}
	}
	return dedupeStrings(out)
}

// fetchSubscription 依次尝试候选订阅地址，成功即返回订阅内容、路径与最终地址。
func (s *Server) fetchSubscription(ctx context.Context, subURL string) (*panel.Subscription, string, string, error) {
	cands := s.subURLCandidates(subURL)
	if len(cands) == 0 {
		return nil, "", "", fmt.Errorf("尚未配置订阅地址")
	}
	var errs []string
	for _, cand := range cands {
		cctx, cancel := ctx, context.CancelFunc(func() {})
		if len(cands) > 1 {
			cctx, cancel = context.WithTimeout(ctx, 25*time.Second)
		}
		sub, via, err := s.fetchWithSelfHeal(cctx, cand)
		cancel()
		if err == nil {
			return sub, via, cand, nil
		}
		if len(cands) == 1 {
			return nil, via, cand, err
		}
		errs = append(errs, fmt.Sprintf("%s(%s): %v", hostOf(cand), via, err))
	}
	return nil, "", subURL, fmt.Errorf("全部候选订阅地址均失败（%d 个）: %s", len(cands), strings.Join(errs, "；"))
}

// handleSelfcheck 环境自检：内核、端口、DNS、面板可达性（直连 / 经节点）
func (s *Server) handleSelfcheck(w http.ResponseWriter, r *http.Request) {
	type item struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	}
	var items []item
	add := func(n string, ok bool, d string) { items = append(items, item{n, ok, d}) }

	// 内核
	if _, err := os.Stat(s.cfg.CorePath); err == nil {
		out, err := runCmd(s.cfg.CorePath, "-v")
		if err != nil {
			add("内核可执行", false, err.Error())
		} else {
			add("内核可执行", true, strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
		}
	} else {
		add("内核可执行", false, "文件不存在: "+s.cfg.CorePath)
	}

	// 端口
	addr := s.cfg.ListenAddr
	if addr == "" || addr == "0.0.0.0" {
		addr = "127.0.0.1"
	}
	listening := false
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", addr, s.cfg.ListenPort), 600*time.Millisecond); err == nil {
		c.Close()
		listening = true
	}
	add("代理端口监听", listening, fmt.Sprintf("%s:%d", s.cfg.ListenAddr, s.cfg.ListenPort))

	// 内核运行状态
	st := s.eng.Status()
	add("内核运行", st.Running, fmt.Sprintf("pid=%d err=%s", st.PID, st.LastError))

	// DNS 解析
	for _, b := range dedupeStrings(append(append([]string{}, s.cfg.PanelExtra...), panel.DefaultDomains...)) {
		h := hostOf(b)
		if ips, err := net.LookupHost(h); err == nil {
			add("DNS "+h, true, strings.Join(ips, ", "))
		} else {
			add("DNS "+h, false, err.Error())
		}
	}

	// 面板可达性：直连 / 经节点
	// 默认关闭：每次自检会打 3 域名 × 2 路径 = 6 次面板请求，容易被判为探测
	if os.Getenv("FLAPP_PANEL_PROBE") != "1" {
		add("面板探测", true, "已跳过（默认不探测面板，避免触发风控；需要时设置环境变量 FLAPP_PANEL_PROBE=1 并重启）")
	} else {
		probers := []struct {
			via    string
			client *panel.Client
		}{{"direct", s.newPanel(s.cfg.FetchProxy)}}
		if st.Running {
			probers = append(probers, struct {
				via    string
				client *panel.Client
			}{"via-node", s.newPanel(s.engineProxyURL())})
		}
		for _, pr := range probers {
			for _, b := range dedupeStrings(append(append([]string{}, s.cfg.PanelExtra...), panel.DefaultDomains...)) {
				ctx, cancel := contextWithTimeout(10 * time.Second)
				err := pr.client.Probe(ctx, b)
				cancel()
				if err != nil {
					add("面板["+pr.via+"] "+hostOf(b), false, err.Error())
				} else {
					add("面板["+pr.via+"] "+hostOf(b), true, "ok")
				}
			}
		}
	}
	// 远程配置源：客户端唯一的「面板域名」来源（同样默认不探测，避免制造扫描流量）
	if os.Getenv("FLAPP_PANEL_PROBE") != "1" {
		add("远程配置源", true, "已跳过（默认关闭，理由同面板探测）")
	} else {
		dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, derrs := s.newPanel(s.cfg.FetchProxy).DiscoverDomains(dctx, "")
		dcancel()
		if len(derrs) == 0 {
			add("远程配置源", true, "ok")
		} else {
			for src, e := range derrs {
				add("远程配置 "+hostOf(src), false, e)
			}
		}
	}

	writeJSON(w, 200, map[string]interface{}{"ok": true, "items": items})
}

// handleImportClient 接收 `flapp-web -import-client` 的 JSON，合并节点与订阅地址
func (s *Server) handleImportClient(w http.ResponseWriter, r *http.Request) {
	var in clientimport.Decoded
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}
	added, skipped := 0, 0
	for _, raw := range in.Nodes {
		name, _ := raw["name"].(string)
		if name == "" {
			skipped++
			continue
		}
		typ, _ := raw["type"].(string)
		server, _ := raw["server"].(string)
		port := 0
		switch v := raw["port"].(type) {
		case float64:
			port = int(v)
		case int:
			port = v
		}
		exists := false
		for _, n := range s.cfg.Nodes {
			if n.Name == name && n.Server == server && n.Port == port {
				exists = true
				break
			}
		}
		if exists {
			skipped++
			continue
		}
		s.cfg.Nodes = append(s.cfg.Nodes, store.Node{Name: name, Type: typ, Server: server, Port: port, Raw: raw})
		added++
	}
	subSet := false
	if u := strings.TrimSpace(in.SubscribeURL); u != "" && !strings.Contains(u, "example.com") {
		s.cfg.SubURL = u
		subSet = true
	}
	if in.PanelToken != "" {
		s.cfg.PanelToken = in.PanelToken
	}
	if in.Email != "" && s.cfg.PanelEmail == "" {
		s.cfg.PanelEmail = in.Email
	}
	if a := in.Account; a != nil {
		if a.PlanName != "" {
			s.cfg.Account.PlanName = a.PlanName
		}
		if a.TransferLimit > 0 {
			s.cfg.Account.Total = a.TransferLimit
		}
		if a.Uploaded > 0 {
			s.cfg.Account.Upload = a.Uploaded
		}
		if a.Downloaded > 0 {
			s.cfg.Account.Download = a.Downloaded
		}
		if a.ExpireAt != "" {
			for _, layout := range []string{"2006-01-02T15:04:05.000", time.RFC3339, "2006-01-02T15:04:05"} {
				if t, err := time.Parse(layout, a.ExpireAt); err == nil {
					s.cfg.Account.ExpireUnix = t.Unix()
					break
				}
			}
		}
		if s.cfg.Account.Email == "" {
			s.cfg.Account.Email = in.Email
		}
		s.cfg.Account.Source = "client-import"
	}
	// 还原链式选择：出口缺失时补上，入口只在原本为空时吸收，避免覆盖用户选择
	if in.Chain != nil {
		if s.cfg.ExitNode == "" {
			if e, ok := in.Chain["exit"].(string); ok && e != "" {
				s.cfg.ExitNode = e
			}
		}
		if len(s.cfg.EntryNodes) == 0 {
			if en, ok := in.Chain["entry"].(string); ok && en != "" {
				s.cfg.EntryNodes = []string{en}
			}
		}
	}
	fixChain(s.cfg)
	_ = store.Save()
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "added": added, "skipped": skipped,
		"subscribe_set": subSet, "warnings": in.Warnings,
		"chain": map[string]interface{}{"entry": s.cfg.EntryNodes, "exit": s.cfg.ExitNode},
	})
}

// handleSpeedAuto 设置自动测速间隔（小时，0=关闭）
func (s *Server) handleSpeedAuto(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Hours int `json:"hours"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	if in.Hours < 0 || in.Hours > 168 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "间隔范围 0-168 小时"})
		return
	}
	if in.Hours == 0 {
		s.cfg.SpeedMinutes = -1 // 负数表示关闭（0 在默认值里代表"未设置"）
	} else {
		s.cfg.SpeedMinutes = in.Hours * 60
	}
	if err := store.Save(); err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "hours": in.Hours})
}

// routeInfo 返回两个入口当前实际走的节点/链路（首页「对外入口」卡片用）
func (s *Server) routeInfo(delays map[string]int, hA, hB HealthResult) map[string]interface{} {
	out := map[string]interface{}{
		"a": map[string]interface{}{"group": "BEST", "now": "", "delay": 0},
		"b": map[string]interface{}{"group": "PROXY", "now": "", "delay": 0},
	}
	if !s.eng.Status().Running {
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := s.eng.Proxies(ctx)
	if err != nil {
		return out
	}
	proxies, _ := raw["proxies"].(map[string]interface{})
	get := func(group string) map[string]interface{} {
		g, _ := proxies[group].(map[string]interface{})
		now, _ := g["now"].(string)
		return map[string]interface{}{"group": group, "now": now, "delay": delays[now]}
	}
	out["a"] = get("BEST")
	out["b"] = get("PROXY")
	if hA.OK {
		if m, ok := out["a"].(map[string]interface{}); ok {
			// 节点已经切换走的话，不要把上一次的延迟盖到新节点头上
			if m["now"] == hA.Target {
				m["delay"] = hA.Delay
			}
		}
	}
	if hB.OK {
		if m, ok := out["b"].(map[string]interface{}); ok {
			if m["now"] == hB.Target {
				m["delay"] = hB.Delay
			}
		}
	}
	if s.cfg.ChainAutoEntry {
		if b, ok := out["b"].(map[string]interface{}); ok {
			if g, ok2 := proxies["BEST"].(map[string]interface{}); ok2 {
				now, _ := g["now"].(string)
				b["entry_now"] = now
			}
		}
	}
	return out
}

// healthState 返回 A/B 两口最近一次健康检查结果
func (s *Server) healthState() (HealthResult, HealthResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthA, s.healthB
}

// speedState 返回测速结果的副本
func (s *Server) speedState() (map[string]int, string, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := make(map[string]int, len(s.delays))
	for k, v := range s.delays {
		d[k] = v
	}
	return d, s.bestNode, s.speedAt
}

// StartBackground 启动后台任务：订阅定时刷新 + 自动测速 + 出口健康巡检
func (s *Server) StartBackground(ctx context.Context) {
	// 启动后尽快跑一次测速，让「最快节点」不必等到第一个周期
	go func() {
		for i := 0; i < 60; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			if s.eng.Status().Running {
				s.runSpeedtest()
				return
			}
		}
	}()
	go func() {
		tk := time.NewTicker(30 * time.Second)
		defer tk.Stop()
		lastHealth := time.Time{}
		lastSpeed := time.Time{}
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
			}
			s.maybeAutoRefresh()
			if s.cfg.SpeedMinutes > 0 && s.eng.Status().Running &&
				time.Since(lastSpeed) >= time.Duration(s.cfg.SpeedMinutes)*time.Minute {
				lastSpeed = time.Now()
				go s.runSpeedtest()
			}
			if s.cfg.HealthMinutes > 0 && time.Since(lastHealth) >= time.Duration(s.cfg.HealthMinutes)*time.Minute {
				lastHealth = time.Now()
				s.checkHealth()
				s.maybeAutoRecover()
			}
		}
	}()
}

// maybeAutoRecover 在两口连续失败时自动重建配置（重新探测节点域名可用 IP）。
// 机场会周期性轮换节点域名与边缘 IP，固定下来的 hosts 一旦失效就会全盘不通；
// 这里让服务自己恢复，不必等人发现。
func (s *Server) maybeAutoRecover() {
	if !s.eng.Status().Running {
		return
	}
	hA, hB := s.healthState()
	if hA.OK || hB.OK {
		s.failStreak = 0
		return
	}
	s.failStreak++
	if s.failStreak < 2 { // 连续两轮（默认 10 分钟一轮）都失败才动手，避免抖动误判
		return
	}
	if time.Since(s.lastRecover) < 20*time.Minute {
		return // 冷却，避免反复重启内核
	}
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.lastRecover = time.Now()
	s.recoverCount++
	log.Printf("自愈: A/B 两口连续 %d 轮失败，重新探测节点域名并重建内核配置（第 %d 次）", s.failStreak, s.recoverCount)
	if err := s.restart(); err != nil {
		log.Printf("自愈失败: %v", err)
		return
	}
	s.failStreak = 0
	log.Printf("自愈完成，内核已按最新可达 IP 重启")
}

// checkHealth 同时测 A 口（最低延迟节点）与 B 口（链式）的当前延迟
func (s *Server) checkHealth() {
	now := time.Now().Unix()
	if !s.eng.Status().Running {
		s.mu.Lock()
		s.healthA = HealthResult{Err: "内核未运行", CheckedAt: now}
		s.healthB = HealthResult{Err: "内核未运行", CheckedAt: now}
		s.mu.Unlock()
		return
	}
	targetA, targetB := "", s.cfg.ExitNode
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if raw, err := s.eng.Proxies(ctx); err == nil {
		if m, ok := raw["proxies"].(map[string]interface{}); ok {
			get := func(g string) string {
				if v, ok := m[g].(map[string]interface{}); ok {
					now, _ := v["now"].(string)
					return now
				}
				return ""
			}
			if v := get("BEST"); v != "" {
				targetA = v
			}
			if v := get("PROXY"); v != "" {
				targetB = v
			}
		}
	}
	cancel()

	test := func(target string) HealthResult {
		h := HealthResult{Target: target, CheckedAt: time.Now().Unix()}
		if target == "" {
			h.Err = "未选到节点"
			return h
		}
		var lastErr error
		// 单次失败可能只是节点瞬时抖动，重试一次再判定，避免误报
		for attempt := 0; attempt < 2; attempt++ {
			cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
			d, err := s.eng.Delay(cctx, target, engine.SpeedTestURL)
			ccancel()
			if err == nil {
				h.OK = true
				h.Delay = d
				return h
			}
			lastErr = err
			time.Sleep(700 * time.Millisecond)
		}
		h.Err = describeDelayErr(lastErr)
		return h
	}
	ha, hb := test(targetA), test(targetB)
	s.mu.Lock()
	s.healthA, s.healthB = ha, hb
	s.mu.Unlock()
}

// describeDelayErr 把内核的 delay 错误翻译成能直接指导操作的中文
func describeDelayErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "503"):
		return "节点拨不通（503）——该线路当前连不上，稍后自动切换；持续失败说明机场边缘 IP 已轮换，需要重新拉取订阅"
	case strings.Contains(msg, "504"):
		return "测速超时（504）——线路可达但太慢或被限速，可换节点"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "i/o timeout"):
		return "连接超时——线路不可达，多为机场边缘 IP 失效，需要重新拉取订阅"
	}
	return msg
}

// HealthResult 是出口健康检查结果
type HealthResult struct {
	OK        bool   `json:"ok"`
	Target    string `json:"target"`
	Delay     int    `json:"delay"`
	Err       string `json:"error,omitempty"`
	CheckedAt int64  `json:"checked_at"`
}

// maybeRelogin 刷新失败且已保存账号密码时，重登面板换新 token。
// 冷却 6 小时：面板风控对频繁重登敏感，宁可晚一点恢复。
func (s *Server) maybeRelogin() bool {
	if !s.cfg.PanelAutoRelogin {
		return false // 默认关闭：后台重登是触发面板风控的主要动作，只在用户手动点登录时打一次
	}
	if s.cfg.PanelEmail == "" || s.cfg.PanelSecret == "" || s.cfg.PanelBase == "" {
		return false
	}
	s.mu.Lock()
	if time.Since(s.lastLoginTry) < 6*time.Hour {
		s.mu.Unlock()
		return false
	}
	s.lastLoginTry = time.Now()
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	lr, err := s.panel.Login(ctx, s.cfg.PanelBase, s.cfg.PanelEmail, s.cfg.PanelSecret)
	if err != nil {
		s.mu.Lock()
		s.autoMsg = "面板重登失败: " + err.Error()
		s.mu.Unlock()
		return false
	}
	s.cfg.PanelToken = lr.Token
	if u, err := s.panel.GetSubscribeURL(ctx, s.cfg.PanelBase, lr.Token); err == nil && u != "" {
		if panel.IsPlaceholderHost(u) {
			u = panel.ReplaceHost(u, s.cfg.PanelBase)
		}
		s.cfg.SubURL = u
	}
	_ = store.Save()
	return true
}

// maybeAutoRefresh 到点则自动刷新订阅
func (s *Server) maybeAutoRefresh() {
	hours := s.cfg.SubRefreshHours
	if hours <= 0 {
		return
	}
	if s.cfg.SubURL == "" && (s.cfg.PanelEmail == "" || s.cfg.PanelSecret == "") {
		return
	}
	last := s.cfg.Account.LastRefresh
	if last > 0 && time.Since(time.Unix(last, 0)) < time.Duration(hours)*time.Hour {
		return
	}
	rctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	sub, via, finalURL, err := s.fetchSubscription(rctx, s.cfg.SubURL)
	cancel()
	if err != nil && s.maybeRelogin() {
		// 刷新失败且有账号密码：重登一次换新 token 再试（6 小时冷却，避免触发风控）
		rctx2, cancel2 := context.WithTimeout(context.Background(), 120*time.Second)
		sub, via, finalURL, err = s.fetchSubscription(rctx2, s.cfg.SubURL)
		cancel2()
	}
	if err != nil {
		s.mu.Lock()
		s.autoMsg = "自动刷新失败: " + err.Error()
		s.mu.Unlock()
		return
	}
	if finalURL != "" && finalURL != s.cfg.SubURL {
		s.cfg.SubURL = finalURL
	}
	if n, err := s.applySubscription(sub.Body, sub.UserInfo, "subscription"); err == nil {
		_ = store.Save()
		s.mu.Lock()
		s.autoMsg = fmt.Sprintf("自动刷新成功（%d 个节点，%s，%s）", n, via, time.Now().Format("01-02 15:04"))
		s.mu.Unlock()
	}
}

// handleSubAuto 设置订阅自动刷新间隔（小时，0=关闭）
func (s *Server) handleSubAuto(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Hours int `json:"hours"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return
	}
	if in.Hours < 0 || in.Hours > 720 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "间隔范围 0-720 小时"})
		return
	}
	s.cfg.SubRefreshHours = in.Hours
	_ = store.Save()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "hours": in.Hours})
}

func (s *Server) handleAdminPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if !store.CheckPassword(s.cfg.AdminPass, in.Old, s.cfg.AdminSalt) {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "原password错误"})
		return
	}
	if len(in.New) < 6 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "新password至少 6 位"})
		return
	}
	s.cfg.AdminSalt = store.RandToken(16)
	s.cfg.AdminPass = store.HashPassword(in.New, s.cfg.AdminSalt)
	_ = store.Save()
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

// ---------- 工具 ----------

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func hostOf(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	if i := strings.IndexAny(u, "/:"); i > 0 {
		return u[:i]
	}
	return u
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func applyUserInfo(a *store.Account, m map[string]interface{}) {
	getI := func(k string) int64 {
		if v, ok := m[k]; ok {
			switch t := v.(type) {
			case float64:
				return int64(t)
			case string:
				n, _ := strconv.ParseInt(t, 10, 64)
				return n
			}
		}
		return 0
	}
	getS := func(k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	if e := getS("email"); e != "" {
		a.Email = e
	}
	a.Upload = getI("u")
	a.Download = getI("d")
	if t := getI("transfer_enable"); t > 0 {
		a.Total = t
	}
	if exp := getI("expired_at"); exp > 0 {
		a.ExpireUnix = exp
	}
	if p := getS("plan_name"); p != "" {
		a.PlanName = p
	}
}

// 小工具：对 401 做统一处理
func requireBody(r *http.Request, v interface{}) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

var _ = filepath.Join
var _ = subtle.ConstantTimeCompare
var _ = os.Getenv

// handleHealthNow 手动触发一次双口健康检查
func (s *Server) handleHealthNow(w http.ResponseWriter, r *http.Request) {
	s.checkHealth()
	hA, hB := s.healthState()
	writeJSON(w, 200, map[string]interface{}{"ok": hA.OK && hB.OK, "health_a": hA, "health_b": hB})
}
