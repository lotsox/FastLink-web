package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	failStreak        int
	lastRecover       time.Time
	recoverCount      int
	wantRunning       bool
	subSeq            uint64
	pendingCalibrateB string
	healthProbeURL    string
	restartMu         sync.Mutex
}

func New(cfg *store.Config, eng *engine.Engine) *Server {
	cfg.Mu.Lock()
	proxy := cfg.FetchProxy
	prefix := cfg.APIPrefix
	cfg.Mu.Unlock()
	pc := panel.New(proxy)
	pc.Prefix = prefix
	want := eng != nil && eng.Status().Running
	return &Server{
		cfg:         cfg,
		eng:         eng,
		panel:       pc,
		sessions:    map[string]time.Time{},
		wantRunning: want,
	}
}

// newPanel 构造带 API 前缀的面板客户端
func (s *Server) newPanel(proxy string) *panel.Client {
	s.cfg.Mu.Lock()
	prefix := s.cfg.APIPrefix
	sources := append([]string(nil), s.cfg.PanelConfigSources...)
	xorKeys := append([]string(nil), s.cfg.PanelXorKeys...)
	s.cfg.Mu.Unlock()
	c := panel.New(proxy)
	c.Prefix = prefix
	c.RemoteConfigSources = sources
	c.RemoteXorKeys = xorKeys
	return c
}

func (s *Server) getPanel() *panel.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.panel
}

func (s *Server) setPanel(p *panel.Client) {
	s.mu.Lock()
	s.panel = p
	s.mu.Unlock()
}

func (s *Server) bumpSubSeq() uint64 {
	s.mu.Lock()
	s.subSeq++
	seq := s.subSeq
	s.mu.Unlock()
	return seq
}

func (s *Server) currentSubSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subSeq
}

func (s *Server) isWantRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wantRunning
}

func (s *Server) setWantRunning(v bool) {
	s.mu.Lock()
	s.wantRunning = v
	s.mu.Unlock()
}

func (s *Server) snapshotForBuild() (*store.Config, []store.Node, []string, string) {
	s.cfg.Mu.Lock()
	defer s.cfg.Mu.Unlock()
	snap := store.Config{
		CorePath:       s.cfg.CorePath,
		ChainAutoEntry: s.cfg.ChainAutoEntry,
		ListenAddr:     s.cfg.ListenAddr,
		ListenPort:     s.cfg.ListenPort,
		ListenPortB:    s.cfg.ListenPortB,
		LogLevel:       s.cfg.LogLevel,
		APIAddr:        s.cfg.APIAddr,
		APISecret:      s.cfg.APISecret,
		AuthUser:       s.cfg.AuthUser,
		AuthPass:       s.cfg.AuthPass,
	}
	if len(s.cfg.HostCache) > 0 {
		snap.HostCache = make(map[string][]string, len(s.cfg.HostCache))
		for k, v := range s.cfg.HostCache {
			snap.HostCache[k] = append([]string(nil), v...)
		}
	}
	if len(s.cfg.HostPins) > 0 {
		snap.HostPins = make(map[string][]string, len(s.cfg.HostPins))
		for k, v := range s.cfg.HostPins {
			snap.HostPins[k] = append([]string(nil), v...)
		}
	}
	nodes := append([]store.Node(nil), s.cfg.Nodes...)
	entries := append([]string(nil), s.cfg.EntryNodes...)
	exit := s.cfg.ExitNode
	return &snap, nodes, entries, exit
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/login", s.allowMethod(http.MethodPost, s.handleLogin))
	mux.HandleFunc("/api/logout", s.allowMethod(http.MethodPost, s.handleLogout))
	mux.HandleFunc("/api/state", s.auth(s.handleState))
	mux.HandleFunc("/api/panel/login", s.auth(s.allowMethod(http.MethodPost, s.handlePanelLogin)))
	mux.HandleFunc("/api/sub/refresh", s.auth(s.allowMethod(http.MethodPost, s.handleSubRefresh)))
	mux.HandleFunc("/api/sub/manual", s.auth(s.allowMethod(http.MethodPost, s.handleSubManual)))
	mux.HandleFunc("/api/sub/pull", s.auth(s.allowMethod(http.MethodPost, s.handleSubPull)))
	mux.HandleFunc("/api/sub/url", s.auth(s.handleSubURL))
	mux.HandleFunc("/api/sub/export", s.auth(s.handleClashExportLink))
	mux.HandleFunc("GET /sub/{port}/{token}", s.handleClashExport)
	mux.HandleFunc("/api/nodes", s.auth(s.handleNodes))
	mux.HandleFunc("/api/nodes/custom", s.auth(s.handleCustomNode))
	mux.HandleFunc("/api/nodes/clash", s.auth(s.handleNodesClash))
	mux.HandleFunc("/api/chain", s.auth(s.allowMethod(http.MethodPost, s.handleChain)))
	mux.HandleFunc("/api/inbound", s.auth(s.allowMethod(http.MethodPost, s.handleInbound)))
	mux.HandleFunc("/api/engine", s.auth(s.allowMethod(http.MethodPost, s.handleEngine)))
	mux.HandleFunc("/api/logs", s.auth(s.handleLogs))
	mux.HandleFunc("/api/config.yaml", s.auth(s.handleConfigYAML))
	mux.HandleFunc("/api/node/delay", s.auth(s.allowMethod(http.MethodPost, s.handleDelay)))
	mux.HandleFunc("/api/nodes/speedtest", s.auth(s.allowMethod(http.MethodPost, s.handleSpeedtest)))
	mux.HandleFunc("/api/speed/auto", s.auth(s.allowMethod(http.MethodPost, s.handleSpeedAuto)))
	mux.HandleFunc("/api/node/select", s.auth(s.allowMethod(http.MethodPost, s.handleSelect)))
	mux.HandleFunc("/api/runtime", s.auth(s.handleRuntime))
	mux.HandleFunc("/api/panel/diagnose", s.auth(s.handleDiagnose))
	mux.HandleFunc("/api/panel/discover", s.auth(s.handleDiscover))
	mux.HandleFunc("/api/selfcheck", s.auth(s.handleSelfcheck))
	mux.HandleFunc("/api/import/client", s.auth(s.allowMethod(http.MethodPost, s.handleImportClient)))
	mux.HandleFunc("/api/sub/auto", s.auth(s.allowMethod(http.MethodPost, s.handleSubAuto)))
	mux.HandleFunc("/api/health", s.auth(s.allowMethod(http.MethodPost, s.handleHealthNow)))
	mux.HandleFunc("/api/admin/password", s.auth(s.allowMethod(http.MethodPost, s.handleAdminPassword)))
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
	if !decodeJSONBody(w, r, &in) {
		return
	}
	s.cfg.Mu.Lock()
	adminUser := s.cfg.AdminUser
	adminPass := s.cfg.AdminPass
	adminSalt := s.cfg.AdminSalt
	s.cfg.Mu.Unlock()
	if in.Username != "" && in.Username != adminUser {
		writeJSON(w, 401, map[string]interface{}{"ok": false, "error": "用户名或password错误"})
		return
	}
	if !store.CheckPassword(adminPass, in.Password, adminSalt) {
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
	type nodeBrief struct {
		Name   string `json:"name"`
		Type   string `json:"type"`
		Server string `json:"server"`
		Port   int    `json:"port"`
		Custom bool   `json:"custom,omitempty"`
	}

	s.cfg.Mu.Lock()
	c := s.cfg
	briefs := make([]nodeBrief, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		briefs = append(briefs, nodeBrief{n.Name, n.Type, n.Server, n.Port, n.Custom})
	}
	adminUser := c.AdminUser
	panelBase := c.PanelBase
	panelEmail := c.PanelEmail
	hasToken := c.PanelToken != ""
	subURL := c.SubURL
	fetchProxy := c.FetchProxy
	account := c.Account
	exitNode := c.ExitNode
	entryNodes := append([]string(nil), c.EntryNodes...)
	chainAutoEntry := c.ChainAutoEntry
	listenAddr := c.ListenAddr
	publicHost := c.PublicHost
	listenPort := c.ListenPort
	listenPortB := portB(c)
	authUser := c.AuthUser
	authPass := c.AuthPass
	apiAddr := c.APIAddr
	corePath := c.CorePath
	speedMinutes := c.SpeedMinutes
	apiPrefix := c.APIPrefix
	subRefreshHours := c.SubRefreshHours
	s.cfg.Mu.Unlock()

	s.mu.Lock()
	lastPull := s.lastPull
	autoMsg := s.autoMsg
	failStreak := s.failStreak
	recoverCount := s.recoverCount
	lastRecoverUnix := s.lastRecover.Unix()
	s.mu.Unlock()

	var st engine.Status
	if s.eng != nil {
		st = s.eng.Status()
	}
	delays, bestNode, speedAt := s.speedState()
	hA, hB := s.healthState()
	routes := s.routeInfo(delays, hA, hB)
	writeJSON(w, 200, map[string]interface{}{
		"ok":         true,
		"admin_user": adminUser,
		"panel": map[string]interface{}{
			"base":        panelBase,
			"email":       panelEmail,
			"has_token":   hasToken,
			"sub_url":     subURL,
			"fetch_proxy": fetchProxy,
		},
		"account": account,
		"nodes":   briefs,
		"chain": map[string]interface{}{
			"exit":       exitNode,
			"entry":      entryNodes,
			"auto_entry": chainAutoEntry,
		},
		"inbound": map[string]interface{}{
			"listen":     listenAddr,
			"host":       publicHost,
			"port":       listenPort,
			"port_b":     listenPortB,
			"user":       authUser,
			"password":   authPass,
			"endpoint":   fmt.Sprintf("%s:%d", listenAddr, listenPort),
			"endpoint_a": fmt.Sprintf("%s:%d", listenAddr, listenPort),
			"endpoint_b": fmt.Sprintf("%s:%d", listenAddr, listenPortB),
			"export":     exportInfo(),
		},
		"routes": routes,
		"engine": map[string]interface{}{
			"status": st,
			"api":    apiAddr,
			"core":   corePath,
		},
		"last_pull": lastPull,
		"health":    hB,
		"health_a":  hA,
		"health_b":  hB,
		"self_heal": map[string]interface{}{
			"fail_streak": failStreak,
			"count":       recoverCount,
			"last_at":     lastRecoverUnix,
		},
		"delays":        delays,
		"best_node":     bestNode,
		"speed_at":      speedAt,
		"speed_minutes": speedMinutes,
		"speed_hours":   speedHours(speedMinutes),
		"api_prefix":    apiPrefix,
		"auto_refresh":  map[string]interface{}{"hours": subRefreshHours, "message": autoMsg},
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
	if !decodeJSONBody(w, r, &in) {
		return
	}
	s.cfg.Mu.Lock()
	if strings.TrimSpace(in.Email) == "" {
		in.Email = s.cfg.PanelEmail
	}
	if in.Password == "" {
		in.Password = s.cfg.PanelSecret
	}
	lastPanelLogin := s.cfg.LastPanelLogin
	fetchProxy := s.cfg.FetchProxy
	apiPrefix := s.cfg.APIPrefix
	panelExtra := append([]string(nil), s.cfg.PanelExtra...)
	s.cfg.Mu.Unlock()

	if strings.TrimSpace(in.Email) == "" || in.Password == "" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请填写面板账号和密码"})
		return
	}

	// 冷却：手动登录 30 分钟内只允许一次（面板对频繁登录/探测很敏感）
	if lastPanelLogin > 0 {
		if left := 30*time.Minute - time.Since(time.Unix(lastPanelLogin, 0)); left > 0 {
			writeJSON(w, 429, map[string]interface{}{
				"ok":    false,
				"error": fmt.Sprintf("登录冷却中：请 %.0f 分钟后再试（防止面板风控）", left.Minutes()),
				"hint":  "面板连不上时反复点登录没有意义，还会把来源 IP 打进风控。需要节点请用「手动导入」或节点同步。",
			})
			return
		}
	}

	s.cfg.Mu.Lock()
	s.cfg.LastPanelLogin = time.Now().Unix()
	if in.FetchProxy != s.cfg.FetchProxy {
		s.cfg.FetchProxy = in.FetchProxy
		fetchProxy = in.FetchProxy
	}
	if in.APIPrefix != "" && in.APIPrefix != s.cfg.APIPrefix {
		s.cfg.APIPrefix = in.APIPrefix
		apiPrefix = in.APIPrefix
	}
	s.cfg.Mu.Unlock()
	s.mu.Lock()
	if s.panel != nil && apiPrefix != "" {
		s.panel.Prefix = apiPrefix
	}
	s.mu.Unlock()
	_ = store.Save()

	// 未填面板地址时，先按客户端的方式从远程配置源发现域名
	var found []string
	if strings.TrimSpace(in.Base) == "" {
		dctx, dcancel := context.WithTimeout(context.Background(), 12*time.Second)
		if rc, _ := s.newPanel(fetchProxy).DiscoverDomains(dctx, ""); rc != nil {
			for _, d := range rc.Domains {
				if !strings.HasPrefix(d, "http://") && !strings.HasPrefix(d, "https://") {
					d = "https://" + strings.TrimRight(d, "/")
				}
				found = append(found, d)
			}
			if rc.APIPrefix != "" {
				s.cfg.Mu.Lock()
				s.cfg.APIPrefix = rc.APIPrefix
				s.cfg.Mu.Unlock()
				s.mu.Lock()
				if s.panel != nil {
					s.panel.Prefix = rc.APIPrefix
				}
				s.mu.Unlock()
			}
		}
		dcancel()
	}

	bases := []string{}
	if in.Base != "" {
		bases = append(bases, in.Base)
	}
	bases = append(bases, found...)
	bases = append(bases, panelExtra...)
	bases = dedupeStrings(bases)
	if len(bases) == 0 {
		writeJSON(w, 400, map[string]interface{}{
			"ok":    false,
			"error": "未配置面板地址或候选域名",
			"hint":  "请在「面板地址」填写地址，或在 data/config.json 配置 panel_extra_domains / panel_config_sources",
		})
		return
	}

	type attempt struct {
		client *panel.Client
		via    string
	}
	attempts := []attempt{{s.newPanel(fetchProxy), "direct"}}
	if s.eng != nil && s.eng.Status().Running {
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
			s.setPanel(at.client)
			var subURL string
			if u, err := at.client.GetSubscribeURL(ctx, base, lr.Token); err != nil {
				errs = append(errs, fmt.Sprintf("[%s] %s: 取订阅地址失败: %v", at.via, hostOf(base), err))
			} else {
				if panel.IsPlaceholderHost(u) {
					// 面板下发的订阅地址常带占位主机（api.example.com），换成真实面板域名
					u = panel.ReplaceHost(u, base)
				}
				subURL = u
			}
			var info map[string]interface{}
			if ires, err := at.client.UserInfo(ctx, base, lr.Token); err == nil {
				info = ires
			}
			cancel()

			s.cfg.Mu.Lock()
			s.cfg.PanelBase = base
			s.cfg.PanelEmail = in.Email
			s.cfg.PanelToken = lr.Token
			s.cfg.PanelSecret = in.Password
			if subURL != "" {
				s.cfg.SubURL = subURL
			}
			if info != nil {
				applyUserInfo(&s.cfg.Account, info)
			}
			savedSubURL := s.cfg.SubURL
			s.cfg.Mu.Unlock()
			_ = store.Save()
			writeJSON(w, 200, map[string]interface{}{"ok": true, "base": base, "sub_url": savedSubURL, "via": at.via, "errors": errs})
			return
		}
	}
	writeJSON(w, 502, map[string]interface{}{
		"ok":     false,
		"error":  "面板服务不可达（直连 + 经节点、所有候选域名均失败）",
		"hint":   "这是面板侧连不上，不是账号问题。已有可用订阅链接的话，直接在「手动导入」粘贴即可，不用登录面板。",
		"errors": errs,
	})
}

var errSubSeqStale = errors.New("已有更新的订阅变更，本次结果已忽略")

type subSaveError struct{ err error }

func (e subSaveError) Error() string { return "保存配置失败: " + e.err.Error() }
func (e subSaveError) Unwrap() error { return e.err }

func (s *Server) applyAndRestartSubscription(seq uint64, body []byte, userinfo, source, newSubURL string, keepCustom bool, clearChainOnDrop bool) (int, int, bool, string, error) {
	nodes, err := parseSubscriptionNodes(body)
	if err != nil {
		return 0, 0, false, "", err
	}
	s.mu.Lock()
	s.cfg.Mu.Lock()
	if seq != 0 && seq != s.subSeq {
		s.cfg.Mu.Unlock()
		s.mu.Unlock()
		return 0, 0, false, "", errSubSeqStale
	}
	if newSubURL != "" {
		s.cfg.SubURL = newSubURL
	}
	if !keepCustom && clearChainOnDrop {
		s.cfg.ExitNode = ""
		s.cfg.EntryNodes = nil
		s.cfg.ChainAutoEntry = false
	}
	s.applyParsedSubscriptionLocked(nodes, body, userinfo, source, keepCustom)
	total := len(s.cfg.Nodes)
	s.cfg.Mu.Unlock()
	s.mu.Unlock()

	if err := store.Save(); err != nil {
		return 0, 0, false, "", subSaveError{err: err}
	}

	applied := false
	msg := ""
	if s.eng != nil {
		if ok, rerr := s.restartIfWantRunning(); rerr != nil {
			msg = "已保存，但重启内核失败: " + rerr.Error()
		} else if ok {
			applied = true
			msg = "已应用并重启内核"
		}
	}
	return len(nodes), total, applied, msg, nil
}

func (s *Server) handleSubRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	seq := s.bumpSubSeq()
	s.cfg.Mu.Lock()
	panelToken := s.cfg.PanelToken
	panelBase := s.cfg.PanelBase
	subURL := s.cfg.SubURL
	s.cfg.Mu.Unlock()

	// 有 token 时优先重新拉取订阅地址，避免地址过期
	if panelToken != "" && panelBase != "" {
		if u, err := s.getPanel().GetSubscribeURL(ctx, panelBase, panelToken); err == nil && u != "" {
			if panel.IsPlaceholderHost(u) {
				u = panel.ReplaceHost(u, panelBase)
			}
			subURL = u
		}
	}
	if subURL == "" {
		writeJSON(w, 400, map[string]interface{}{
			"ok":    false,
			"error": "尚未配置订阅地址",
			"hint":  "「面板登录」与 Web 管理登录是两件事：面板登录成功才会写入订阅地址。面板连不上时，请在「手动导入」粘贴订阅链接或节点 YAML。",
		})
		return
	}
	sub, via, finalURL, err := s.fetchSubscription(ctx, subURL)
	if err != nil {
		writeJSON(w, 502, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	if s.currentSubSeq() != seq {
		writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": errSubSeqStale.Error()})
		return
	}
	if finalURL == "" {
		finalURL = subURL
	}
	n, _, applied, msg, err := s.applyAndRestartSubscription(seq, sub.Body, sub.UserInfo, "subscription", finalURL, true, false)
	if err != nil {
		if errors.Is(err, errSubSeqStale) {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": err.Error()})
			return
		}
		var se subSaveError
		if errors.As(err, &se) {
			writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, 502, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	s.mu.Lock()
	s.lastPull = time.Now().Format("2006-01-02 15:04:05")
	s.mu.Unlock()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": n, "via": via, "sub_url": finalURL, "applied": applied, "message": msg})
}

func (s *Server) handleSubManual(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL  string `json:"url"`
		Text string `json:"text"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	seq := s.bumpSubSeq()
	if strings.TrimSpace(in.URL) != "" && strings.TrimSpace(in.Text) == "" {
		sub, via, finalURL, err := s.fetchSubscription(ctx, strings.TrimSpace(in.URL))
		if err != nil {
			writeJSON(w, 502, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		if s.currentSubSeq() != seq {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": errSubSeqStale.Error()})
			return
		}
		n, total, applied, msg, err := s.applyAndRestartSubscription(seq, sub.Body, sub.UserInfo, "subscription", finalURL, true, false)
		if err != nil {
			if errors.Is(err, errSubSeqStale) {
				writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": err.Error()})
				return
			}
			var se subSaveError
			if errors.As(err, &se) {
				writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			s.mu.Lock()
			s.cfg.Mu.Lock()
			if seq != s.subSeq {
				s.cfg.Mu.Unlock()
				s.mu.Unlock()
				writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": errSubSeqStale.Error()})
				return
			}
			s.cfg.SubURL = finalURL
			total = len(s.cfg.Nodes)
			s.cfg.Mu.Unlock()
			s.mu.Unlock()
			if serr := store.Save(); serr != nil {
				writeJSON(w, 500, map[string]interface{}{"ok": false, "error": "保存配置失败: " + serr.Error()})
				return
			}
			writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": total, "source": "url", "via": via, "sub_url": finalURL, "applied": false, "warn": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": n, "total": total, "source": "url", "via": via, "sub_url": finalURL, "applied": applied, "message": msg})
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
	s.cfg.Mu.Lock()
	s.cfg.Nodes = mergeCustomNodes(s.cfg, nodes)
	s.cfg.SubRaw = text
	s.cfg.Account.Source = src
	s.cfg.Account.LastRefresh = time.Now().Unix()
	fixChain(s.cfg)
	total := len(s.cfg.Nodes)
	s.cfg.Mu.Unlock()
	if err := store.Save(); err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": "保存配置失败: " + err.Error()})
		return
	}
	msg := ""
	applied := false
	if s.eng != nil {
		if ok, err := s.restartIfWantRunning(); err != nil {
			msg = "已保存，但重启内核失败: " + err.Error()
		} else if ok {
			applied = true
			msg = "已保存并重启内核"
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": total, "errors": errs, "source": src, "applied": applied, "message": msg})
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
	if !decodeJSONBody(w, r, &in) {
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

	seq := s.bumpSubSeq()
	var errs []string
	for _, cand := range subPullCandidates(u) {
		sub, via, finalURL, err := s.fetchSubscription(ctx, cand)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s：%v", shortURLLabel(cand), err))
			continue
		}
		if s.currentSubSeq() != seq {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": errSubSeqStale.Error()})
			return
		}
		n, total, applied, msg, aerr := s.applyAndRestartSubscription(seq, sub.Body, sub.UserInfo, "subscription", finalURL, in.Keep, true)
		if aerr != nil {
			if errors.Is(aerr, errSubSeqStale) {
				writeJSON(w, 200, map[string]interface{}{"ok": true, "applied": false, "message": aerr.Error()})
				return
			}
			var se subSaveError
			if errors.As(aerr, &se) {
				writeJSON(w, 500, map[string]interface{}{"ok": false, "error": aerr.Error()})
				return
			}
			errs = append(errs, fmt.Sprintf("%s：%v", shortURLLabel(cand), aerr))
			continue
		}
		if msg == "" {
			msg = "已应用"
		}
		s.cfg.Mu.Lock()
		savedURL := s.cfg.SubURL
		s.cfg.Mu.Unlock()
		writeJSON(w, 200, map[string]interface{}{
			"ok": true, "nodes": n, "total": total, "via": via,
			"applied": applied, "message": msg, "sub_url": savedURL,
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
	r := []rune(label)
	if len(r) > 48 {
		return string(r[:48]) + "…"
	}
	return label
}

// handleSubURL 返回当前保存的订阅地址（用于新浏览器恢复）
func (s *Server) handleSubURL(w http.ResponseWriter, r *http.Request) {
	s.cfg.Mu.Lock()
	subURL := s.cfg.SubURL
	s.cfg.Mu.Unlock()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "sub_url": subURL})
}

func parseSubscriptionNodes(body []byte) ([]store.Node, error) {
	nodes, _, err := subparse.ParseClash(body)
	if err != nil {
		// 可能是分享链接列表
		ns, errs := subparse.ParseShareLinks(string(body))
		if len(ns) == 0 {
			return nil, fmt.Errorf("订阅解析失败: %v; %v", err, errs)
		}
		nodes = ns
	}
	return nodes, nil
}

func (s *Server) applyParsedSubscriptionLocked(nodes []store.Node, body []byte, userinfo, source string, keepCustom bool) {
	if keepCustom {
		s.cfg.Nodes = mergeCustomNodes(s.cfg, nodes)
	} else {
		s.cfg.Nodes = append([]store.Node(nil), nodes...)
	}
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
}

func (s *Server) applySubscription(body []byte, userinfo, source string, keepCustom bool) (int, error) {
	nodes, err := parseSubscriptionNodes(body)
	if err != nil {
		return 0, err
	}
	s.cfg.Mu.Lock()
	s.applyParsedSubscriptionLocked(nodes, body, userinfo, source, keepCustom)
	s.cfg.Mu.Unlock()
	return len(nodes), nil
}

// mergeCustomNodes 在导入订阅时保留用户自建节点。
// 订阅里通常只有机场节点，而链式的出口往往是自建落地（如 clean）；
// 直接整体替换会把它删掉，导致链式静默失效。判定标准：旧节点里
// 标记为 Custom 或被链式引用（出口或入口）的，予以保留；且不允许同名订阅节点覆盖 Custom 节点。
func mergeCustomNodes(c *store.Config, fresh []store.Node) []store.Node {
	if c == nil || len(c.Nodes) == 0 {
		return fresh
	}
	customNames := map[string]bool{}
	referenced := map[string]bool{}
	for _, n := range c.Nodes {
		if n.Custom {
			customNames[n.Name] = true
		}
	}
	for _, e := range c.EntryNodes {
		referenced[e] = true
	}
	if c.ExitNode != "" {
		referenced[c.ExitNode] = true
	}

	inFresh := map[string]bool{}
	out := make([]store.Node, 0, len(fresh)+4)
	for _, n := range fresh {
		if customNames[n.Name] {
			continue
		}
		inFresh[n.Name] = true
		out = append(out, n)
	}
	for _, n := range c.Nodes {
		if n.Custom {
			out = append(out, n)
			continue
		}
		if inFresh[n.Name] {
			continue
		}
		if referenced[n.Name] {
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
	if c.ExitNode == "" {
		c.ChainAutoEntry = false
	}
}

// ---------- 节点 ----------

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	s.cfg.Mu.Lock()
	nodes := append([]store.Node(nil), s.cfg.Nodes...)
	s.cfg.Mu.Unlock()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "nodes": nodes})
}

func (s *Server) handleChain(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Exit      string   `json:"exit"`
		Entries   []string `json:"entries"`
		AutoEntry bool     `json:"auto_entry"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if in.AutoEntry {
		in.Entries = nil // 自动入口时忽略固定入口
	}
	if len(in.Entries) == 0 && in.Exit == "" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请至少选择一个节点"})
		return
	}
	if len(in.Entries) > 0 && in.Exit == "" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "使用入口节点时必须同时选择出口节点"})
		return
	}

	s.cfg.Mu.Lock()
	exists := map[string]bool{}
	var exitType string
	for _, n := range s.cfg.Nodes {
		exists[n.Name] = true
		if n.Name == in.Exit {
			exitType = n.Type
		}
	}
	if in.Exit != "" && !exists[in.Exit] {
		s.cfg.Mu.Unlock()
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "出口节点不存在"})
		return
	}
	for _, e := range in.Entries {
		if !exists[e] {
			s.cfg.Mu.Unlock()
			writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "入口节点不存在: " + e})
			return
		}
	}
	s.cfg.ExitNode = in.Exit
	s.cfg.EntryNodes = append([]string(nil), in.Entries...)
	s.cfg.ChainAutoEntry = in.AutoEntry && in.Exit != ""
	autoEntry := s.cfg.ChainAutoEntry
	s.cfg.Mu.Unlock()

	_ = store.Save()
	snap, nodes, entries, exit := s.snapshotForBuild()
	res, err := engine.BuildConfig(snap, nodes, entries, exit)
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	target := res.ChainName
	if target == "" {
		target = in.Exit
	}
	s.mu.Lock()
	s.pendingCalibrateB = target
	s.mu.Unlock()

	msg := "已保存"
	if s.eng != nil {
		if ok, err := s.restartIfWantRunning(); err != nil {
			msg = "已保存，但重启内核失败: " + err.Error()
		} else if ok {
			msg = "已保存并重启内核"
		}
	}
	// 自建节点（http/socks5）通常只放行机场中转 IP，单独当出口一般不通
	if !autoEntry && len(in.Entries) == 0 && in.Exit != "" {
		switch strings.ToLower(exitType) {
		case "http", "socks5", "socks":
			msg += "；注意：出口 " + in.Exit + " 是自建节点，单独直连通常不通，需在左栏选一个机场线路作入口"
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
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if in.Port < 1 || in.Port > 65535 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "A 口端口无效"})
		return
	}
	if in.PortB == 0 {
		s.cfg.Mu.Lock()
		in.PortB = s.cfg.ListenPortB
		s.cfg.Mu.Unlock()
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
	if needRestart && s.eng != nil {
		if ok, err := s.restartIfWantRunning(); err != nil {
			msg = "已保存，但重启内核失败: " + err.Error()
		} else if ok {
			msg = "已保存并重启内核"
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "message": msg})
}

// ---------- 内核 ----------

func (s *Server) AutoStart() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.setWantRunning(true)
	if err := s.buildAndStartLocked(); err != nil {
		log.Printf("自动启动失败: %v", err)
		return
	}
	log.Printf("内核已自动启动")
}

func (s *Server) buildAndStartLocked() error {
	snap, nodes, entries, exit := s.snapshotForBuild()
	res, err := engine.BuildConfig(snap, nodes, entries, exit)
	if err != nil {
		return err
	}
	return s.startWithBuiltConfigLocked(snap, res)
}

func (s *Server) startWithBuiltConfigLocked(snap *store.Config, res *engine.BuildResult) error {
	if snap.CorePath != "" {
		s.eng.SetCorePath(snap.CorePath)
	}
	for _, w := range res.Warnings {
		log.Printf("配置提示: %s", w)
	}
	if len(res.HostIPs) > 0 {
		s.cfg.Mu.Lock()
		changed := s.cfg.LearnHostIPs(res.HostIPs)
		s.cfg.Mu.Unlock()
		if changed {
			_ = store.Save()
		}
	}
	listenAddr := snap.ListenAddr
	portA := snap.ListenPort
	portBVal := portB(snap)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.eng.StartWithPorts(ctx, res.YAML, listenAddr, portA, portBVal); err != nil {
		return err
	}
	s.waitControllerReady(3 * time.Second)
	s.clearBestOverride(snap.APIAddr, snap.APISecret)

	s.mu.Lock()
	pendingB := s.pendingCalibrateB
	s.mu.Unlock()
	if pendingB != "" {
		selCtx, selCancel := contextWithTimeout(3 * time.Second)
		err := s.eng.Select(selCtx, "PROXY", pendingB)
		selCancel()
		if err == nil {
			s.mu.Lock()
			if s.pendingCalibrateB == pendingB {
				s.pendingCalibrateB = ""
			}
			s.mu.Unlock()
		}
	}
	return nil
}

func (s *Server) waitControllerReady(timeout time.Duration) {
	if s.eng == nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pctx, pcancel := contextWithTimeout(800 * time.Millisecond)
		_, err := s.eng.Proxies(pctx)
		pcancel()
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *Server) clearBestOverride(apiAddr, apiSecret string) {
	if apiAddr == "" {
		return
	}
	ctx, cancel := contextWithTimeout(2 * time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "http://"+apiAddr+"/proxies/BEST", nil)
	if err != nil {
		return
	}
	if apiSecret != "" {
		req.Header.Set("Authorization", "Bearer "+apiSecret)
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

func (s *Server) restartLocked() error {
	snap, nodes, entries, exit := s.snapshotForBuild()
	res, err := engine.BuildConfig(snap, nodes, entries, exit)
	if err != nil {
		return err
	}
	_ = s.eng.Stop()
	time.Sleep(300 * time.Millisecond)
	return s.startWithBuiltConfigLocked(snap, res)
}

func (s *Server) restart() error {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	return s.restartLocked()
}

func (s *Server) restartIfWantRunning() (bool, error) {
	if s.eng == nil {
		return false, nil
	}
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.mu.Lock()
	shouldRestart := s.wantRunning || s.eng.Status().Running
	s.mu.Unlock()
	if !shouldRestart {
		return false, nil
	}
	if err := s.restartLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) handleEngine(w http.ResponseWriter, r *http.Request) {
	action := r.URL.Query().Get("action")
	s.restartMu.Lock()
	defer s.restartMu.Unlock()

	var err error
	switch action {
	case "start":
		s.setWantRunning(true)
		if s.eng.Status().Running {
			writeJSON(w, 200, map[string]interface{}{"ok": true, "message": "内核已在运行"})
			return
		}
		err = s.buildAndStartLocked()
	case "stop":
		s.setWantRunning(false)
		err = s.eng.Stop()
	case "restart":
		s.setWantRunning(true)
		err = s.restartLocked()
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
	snap, nodes, entries, exit := s.snapshotForBuild()
	res, err := engine.BuildConfig(snap, nodes, entries, exit)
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
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if !s.eng.Status().Running {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "内核未运行"})
		return
	}
	ctx, cancel := contextWithTimeout(12 * time.Second)
	defer cancel()
	d, err := s.eng.Delay(ctx, in.Name, engine.SpeedTestURL)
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
	s.cfg.Mu.Lock()
	names := make([]string, 0, len(s.cfg.Nodes))
	for _, n := range s.cfg.Nodes {
		names = append(names, n.Name)
	}
	s.cfg.Mu.Unlock()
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
		Port  string `json:"port"`
		Name  string `json:"name"`
		Group string `json:"group"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	port := strings.ToLower(strings.TrimSpace(in.Port))
	group := strings.TrimSpace(in.Group)
	name := strings.TrimSpace(in.Name)

	if port != "" && port != "a" && port != "b" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "不支持的端口参数"})
		return
	}
	if port == "a" && group != "" && group != engine.GroupAPort {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "port 与 group 参数冲突"})
		return
	}
	if port == "b" && group != "" && group != "PROXY" {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "port 与 group 参数冲突"})
		return
	}
	if port == "" {
		switch group {
		case "", "PROXY":
			port = "b"
		case engine.GroupAPort:
			port = "a"
		default:
			writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "不支持的代理组: " + group})
			return
		}
	}

	if s.eng == nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": "内核未初始化"})
		return
	}

	ctx, cancel := contextWithTimeout(10 * time.Second)
	defer cancel()

	var targetGroup, targetName string
	if port == "a" {
		raw, err := s.eng.Proxies(ctx)
		if err != nil {
			writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		proxies, _ := raw["proxies"].(map[string]interface{})
		aGroup, hasA := proxies[engine.GroupAPort].(map[string]interface{})
		if !hasA {
			writeJSON(w, http.StatusConflict, map[string]interface{}{"ok": false, "error": "当前内核为旧版配置，请重启内核后使用 A 口独立切换"})
			return
		}
		targetGroup = engine.GroupAPort
		if name == "" || name == "BEST" {
			targetName = "BEST"
		} else {
			aAll := stringSlice(aGroup["all"])
			valid := false
			if len(aAll) > 0 {
				for _, opt := range aAll {
					if opt == name {
						valid = true
						break
					}
				}
			} else {
				valid = s.isValidAPortNode(name)
			}
			if !valid {
				writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "A 口不支持切换到该节点: " + name})
				return
			}
			targetName = name
		}
	} else {
		if name == "" {
			writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "请指定要切换的节点"})
			return
		}
		targetGroup = "PROXY"
		targetName = name
	}

	s.restartMu.Lock()
	err := s.eng.Select(ctx, targetGroup, targetName)
	s.restartMu.Unlock()
	if err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}

	delays, _, _ := s.speedState()
	hA, hB := s.healthState()
	writeJSON(w, 200, map[string]interface{}{
		"ok":     true,
		"routes": s.routeInfo(delays, hA, hB),
	})
}

func (s *Server) isValidAPortNode(name string) bool {
	s.cfg.Mu.Lock()
	nodes := append([]store.Node(nil), s.cfg.Nodes...)
	s.cfg.Mu.Unlock()
	hasNonSelf := false
	for _, n := range nodes {
		switch strings.ToLower(n.Type) {
		case "http", "socks5", "socks":
		default:
			hasNonSelf = true
		}
	}
	for _, n := range nodes {
		if n.Name != name {
			continue
		}
		if hasNonSelf {
			switch strings.ToLower(n.Type) {
			case "http", "socks5", "socks":
				return false
			}
		}
		return true
	}
	return false
}

func stringSlice(v interface{}) []string {
	arr, ok := v.([]interface{})
	if !ok || len(arr) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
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

	s.cfg.Mu.Lock()
	fetchProxy := s.cfg.FetchProxy
	s.cfg.Mu.Unlock()

	type attempt struct {
		client *panel.Client
		via    string
	}
	attempts := []attempt{{s.newPanel(fetchProxy), "direct"}}
	if s.eng != nil && s.eng.Status().Running {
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
		"hint":   "未配置远程配置源或源全部不可达；可在 data/config.json 配置 panel_config_sources，或直接在「面板地址」手填面板地址，或使用已有订阅链接。",
		"errors": allErrs,
	})
}

// handleDiagnose 逐个探测面板域名是否可达，便于在 VPS 上排障
func (s *Server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	s.cfg.Mu.Lock()
	extra := append([]string(nil), s.cfg.PanelExtra...)
	fetchProxy := s.cfg.FetchProxy
	s.cfg.Mu.Unlock()
	bases := dedupeStrings(extra)
	type result struct {
		Base string `json:"base"`
		OK   bool   `json:"ok"`
		Info string `json:"info"`
	}
	out := []result{}
	pc := s.getPanel()
	for _, b := range bases {
		ctx, cancel := contextWithTimeout(12 * time.Second)
		err := pc.Probe(ctx, b)
		cancel()
		if err != nil {
			out = append(out, result{b, false, err.Error()})
		} else {
			out = append(out, result{b, true, "ok"})
		}
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "results": out, "fetch_proxy": fetchProxy})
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
	s.cfg.Mu.Lock()
	host := s.cfg.ListenAddr
	pb := portB(s.cfg)
	user := s.cfg.AuthUser
	pass := s.cfg.AuthPass
	s.cfg.Mu.Unlock()

	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	u := url.URL{
		Scheme: "socks5",
		Host:   fmt.Sprintf("%s:%d", host, pb),
	}
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	return u.String()
}

// fetchWithSelfHeal 先直连拉取；失败且内核在跑时，改走"经已选节点"回环拉取
func (s *Server) fetchWithSelfHeal(ctx context.Context, subURL string) (*panel.Subscription, string, error) {
	s.cfg.Mu.Lock()
	subUA := s.cfg.SubUA
	s.cfg.Mu.Unlock()

	sub, err := s.getPanel().FetchSubscription(ctx, subURL, subUA)
	if err == nil {
		return sub, "direct", nil
	}
	firstErr := err
	if s.eng == nil || !s.eng.Status().Running {
		return nil, "direct", firstErr
	}
	alt := s.newPanel(s.engineProxyURL())
	sub2, err2 := alt.FetchSubscription(ctx, subURL, subUA)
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
		s.cfg.Mu.Lock()
		panelBase := s.cfg.PanelBase
		panelExtra := append([]string(nil), s.cfg.PanelExtra...)
		s.cfg.Mu.Unlock()
		bases := []string{}
		if panelBase != "" {
			bases = append(bases, panelBase)
		}
		bases = append(bases, panelExtra...)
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

	// 端口（A 口与 B 口分别探测 TCP 监听与 SOCKS5 UDP 能力）
	s.cfg.Mu.Lock()
	listenAddr := s.cfg.ListenAddr
	portA := s.cfg.ListenPort
	portBVal := portB(s.cfg)
	authUser := s.cfg.AuthUser
	authPass := s.cfg.AuthPass
	s.cfg.Mu.Unlock()

	addr := listenAddr
	if addr == "" || addr == "0.0.0.0" {
		addr = "127.0.0.1"
	}
	probeSelfPort := func(label string, port int) {
		listening := false
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(addr, strconv.Itoa(port)), 600*time.Millisecond); err == nil {
			c.Close()
			listening = true
		}
		add(label+" 端口监听", listening, fmt.Sprintf("%s:%d", listenAddr, port))

		uctx, ucancel := contextWithTimeout(2 * time.Second)
		udpStatus, udpErr := engine.ProbeIngressSOCKS5UDP(uctx, listenAddr, port, authUser, authPass, "1.1.1.1:53")
		ucancel()
		detail := "udp_status=" + udpStatus
		if udpErr != nil {
			detail += " (" + udpErr.Error() + ")"
		}
		add(label+" UDP 能力", udpStatus == "ok", detail)
	}
	probeSelfPort("A 口", portA)
	probeSelfPort("B 口", portBVal)

	// 内核运行状态
	st := s.eng.Status()
	add("内核运行", st.Running, fmt.Sprintf("pid=%d err=%s", st.PID, st.LastError))

	// DNS 解析
	for _, b := range dedupeStrings(append([]string{}, s.cfg.PanelExtra...)) {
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
			for _, b := range dedupeStrings(append([]string{}, s.cfg.PanelExtra...)) {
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
	if !decodeJSONBody(w, r, &in) {
		return
	}
	s.cfg.Mu.Lock()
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
	entries := append([]string(nil), s.cfg.EntryNodes...)
	exit := s.cfg.ExitNode
	s.cfg.Mu.Unlock()
	if err := store.Save(); err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": "保存配置失败: " + err.Error()})
		return
	}
	applied := false
	if s.eng != nil {
		if ok, err := s.restartIfWantRunning(); err == nil && ok {
			applied = true
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "added": added, "skipped": skipped,
		"subscribe_set": subSet, "warnings": in.Warnings,
		"applied": applied,
		"chain":   map[string]interface{}{"entry": entries, "exit": exit},
	})
}

// handleSpeedAuto 设置自动测速间隔（小时，0=关闭）
func (s *Server) handleSpeedAuto(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Hours int `json:"hours"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if in.Hours < 0 || in.Hours > 168 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "间隔范围 0-168 小时"})
		return
	}
	s.cfg.Mu.Lock()
	if in.Hours == 0 {
		s.cfg.SpeedMinutes = -1 // 负数表示关闭（0 在默认值里代表"未设置"）
	} else {
		s.cfg.SpeedMinutes = in.Hours * 60
	}
	s.cfg.Mu.Unlock()
	if err := store.Save(); err != nil {
		writeJSON(w, 500, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "hours": in.Hours})
}

func expectedChainName(exit string, entries []string, autoEntry bool) string {
	if exit == "" {
		return ""
	}
	short := func(s string) string {
		s = strings.TrimSpace(s)
		r := []rune(s)
		if len(r) > 18 {
			return string(r[:18]) + "…"
		}
		return s
	}
	if autoEntry {
		return "CHAIN 自动最快 → " + short(exit)
	}
	if len(entries) > 0 {
		return "CHAIN " + short(strings.Join(entries, "+")) + " → " + short(exit)
	}
	return ""
}

// routeInfo 返回两个入口当前实际走的节点/链路（首页「对外入口」卡片用）
func (s *Server) routeInfo(delays map[string]int, hA, hB HealthResult) map[string]interface{} {
	s.cfg.Mu.Lock()
	exitNode := s.cfg.ExitNode
	entryNodes := append([]string(nil), s.cfg.EntryNodes...)
	chainAutoEntry := s.cfg.ChainAutoEntry
	s.cfg.Mu.Unlock()
	expectedChain := expectedChainName(exitNode, entryNodes, chainAutoEntry)

	out := map[string]interface{}{
		"a": map[string]interface{}{"group": engine.GroupAPort, "mode": "auto", "selected": "BEST", "now": "", "options": []string{}, "delay": 0},
		"b": map[string]interface{}{"group": "PROXY", "now": "", "options": []string{}, "delay": 0, "chain_name": expectedChain, "is_chain": false, "is_override": false},
	}
	if s.eng == nil || !s.eng.Status().Running {
		return out
	}
	ctx, cancel := contextWithTimeout(2 * time.Second)
	defer cancel()
	raw, err := s.eng.Proxies(ctx)
	if err != nil {
		return out
	}
	proxies, _ := raw["proxies"].(map[string]interface{})
	bestG, _ := proxies["BEST"].(map[string]interface{})
	bestNow, _ := bestG["now"].(string)

	var aInfo map[string]interface{}
	if aG, ok := proxies[engine.GroupAPort].(map[string]interface{}); ok {
		aSel, _ := aG["now"].(string)
		aAll := stringSlice(aG["all"])
		if aSel == "" || aSel == "BEST" {
			aInfo = map[string]interface{}{
				"group":    engine.GroupAPort,
				"mode":     "auto",
				"selected": "BEST",
				"now":      bestNow,
				"options":  aAll,
				"delay":    delays[bestNow],
			}
		} else {
			aInfo = map[string]interface{}{
				"group":    engine.GroupAPort,
				"mode":     "manual",
				"selected": aSel,
				"now":      aSel,
				"options":  aAll,
				"delay":    delays[aSel],
			}
		}
	} else {
		aInfo = map[string]interface{}{
			"group":    "BEST",
			"legacy_a": true,
			"mode":     "auto",
			"selected": "BEST",
			"now":      bestNow,
			"options":  []string{"BEST"},
			"delay":    delays[bestNow],
		}
	}
	if hA.OK && aInfo["now"] == hA.Target {
		aInfo["delay"] = hA.Delay
	}
	out["a"] = aInfo

	proxyG, _ := proxies["PROXY"].(map[string]interface{})
	proxyNow, _ := proxyG["now"].(string)
	pAll := stringSlice(proxyG["all"])
	expectedTarget := expectedChain
	if expectedTarget == "" {
		expectedTarget = exitNode
	}
	isChain := expectedChain != "" && proxyNow == expectedChain
	isOverride := expectedTarget != "" && proxyNow != "" && proxyNow != expectedTarget
	bInfo := map[string]interface{}{
		"group":       "PROXY",
		"now":         proxyNow,
		"options":     pAll,
		"delay":       delays[proxyNow],
		"chain_name":  expectedChain,
		"is_chain":    isChain,
		"is_override": isOverride,
	}
	if hB.OK && proxyNow == hB.Target {
		bInfo["delay"] = hB.Delay
	}
	if chainAutoEntry && isChain {
		bInfo["entry_now"] = bestNow
	}
	out["b"] = bInfo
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
			s.cfg.Mu.Lock()
			speedMin := s.cfg.SpeedMinutes
			healthMin := s.cfg.HealthMinutes
			s.cfg.Mu.Unlock()
			if speedMin > 0 && s.eng != nil && s.eng.Status().Running &&
				time.Since(lastSpeed) >= time.Duration(speedMin)*time.Minute {
				lastSpeed = time.Now()
				go s.runSpeedtest()
			}
			if healthMin > 0 && time.Since(lastHealth) >= time.Duration(healthMin)*time.Minute {
				lastHealth = time.Now()
				s.checkHealth()
				s.maybeAutoRecover()
			}
		}
	}()
}

// maybeAutoRecover 在期望运行但内核掉线或两口连续失败时自动重建配置（重新探测节点域名可用 IP）。
// 机场会周期性轮换节点域名与边缘 IP，固定下来的 hosts 一旦失效就会全盘不通；
// 这里让服务自己恢复，不必等人发现。
func (s *Server) maybeAutoRecover() {
	if s.eng == nil {
		return
	}
	s.maybeAutoRecoverWithRunning(s.eng.Status().Running)
}

func (s *Server) maybeAutoRecoverWithRunning(running bool) {
	if s.eng == nil {
		return
	}
	s.mu.Lock()
	want := s.wantRunning
	s.mu.Unlock()
	if !want {
		return
	}
	if running {
		hA, hB := s.healthState()
		if hA.OK && hB.OK {
			s.mu.Lock()
			s.failStreak = 0
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		s.failStreak++
		streak := s.failStreak
		lastRec := s.lastRecover
		s.mu.Unlock()
		if streak < 2 { // 连续两轮（默认 10 分钟一轮）都失败才动手，避免抖动误判
			return
		}
		if time.Since(lastRec) < 20*time.Minute {
			return // 冷却，避免反复重启内核
		}
	} else {
		s.mu.Lock()
		lastRec := s.lastRecover
		s.mu.Unlock()
		if time.Since(lastRec) < 20*time.Minute {
			return
		}
	}

	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.mu.Lock()
	if !s.wantRunning || time.Since(s.lastRecover) < 20*time.Minute {
		s.mu.Unlock()
		return
	}
	s.lastRecover = time.Now()
	s.recoverCount++
	streak := s.failStreak
	count := s.recoverCount
	s.mu.Unlock()

	if !running {
		log.Printf("自愈: 内核未运行但期望保持运行，尝试重启内核（第 %d 次）", count)
	} else {
		log.Printf("自愈: A/B 两口连续 %d 轮失败，重新探测节点域名并重建内核配置（第 %d 次）", streak, count)
	}
	if err := s.restartLocked(); err != nil {
		log.Printf("自愈失败: %v", err)
		return
	}
	s.mu.Lock()
	s.failStreak = 0
	s.mu.Unlock()
	log.Printf("自愈完成，内核已按最新可达 IP 重启")
}

// checkHealth 通过真实 A/B 本地入口探测 TCP 连通性与 SOCKS5 UDP 能力
func (s *Server) checkHealth() {
	now := time.Now().Unix()
	if s.eng == nil || !s.eng.Status().Running {
		s.mu.Lock()
		s.healthA = HealthResult{Err: "内核未运行", CheckedAt: now}
		s.healthB = HealthResult{Err: "内核未运行", CheckedAt: now}
		s.mu.Unlock()
		return
	}
	s.cfg.Mu.Lock()
	listenAddr := s.cfg.ListenAddr
	portA := s.cfg.ListenPort
	portBVal := portB(s.cfg)
	authUser := s.cfg.AuthUser
	authPass := s.cfg.AuthPass
	exitNode := s.cfg.ExitNode
	s.cfg.Mu.Unlock()

	targetA, targetB := "未知", "未知"
	if exitNode != "" {
		targetB = exitNode
	}
	ctx, cancel := contextWithTimeout(5 * time.Second)
	if raw, err := s.eng.Proxies(ctx); err == nil {
		if m, ok := raw["proxies"].(map[string]interface{}); ok {
			getNow := func(g string) string {
				if v, ok := m[g].(map[string]interface{}); ok {
					s, _ := v["now"].(string)
					return s
				}
				return ""
			}
			aSel := getNow(engine.GroupAPort)
			if aSel != "" && aSel != "BEST" {
				targetA = aSel
			} else if v := getNow("BEST"); v != "" {
				targetA = v
			}
			if v := getNow("PROXY"); v != "" {
				targetB = v
			}
		}
	} else {
		targetA, targetB = "未知", "未知"
	}
	cancel()

	probeURL := s.healthProbeURL
	if probeURL == "" {
		probeURL = engine.SpeedTestURL
	}
	probePort := func(port int, target string) HealthResult {
		h := HealthResult{Target: target, CheckedAt: time.Now().Unix()}
		var tcpErr error
		var tcpDelay int
		for attempt := 0; attempt < 2; attempt++ {
			cctx, ccancel := contextWithTimeout(8 * time.Second)
			d, err := engine.ProbeIngressTCP(cctx, listenAddr, port, authUser, authPass, probeURL)
			ccancel()
			if err == nil {
				tcpDelay = d
				tcpErr = nil
				break
			}
			tcpErr = err
			if attempt == 0 {
				time.Sleep(200 * time.Millisecond)
			}
		}
		h.TCP = (tcpErr == nil)
		h.OK = (tcpErr == nil)
		if tcpErr == nil {
			h.Delay = tcpDelay
		} else {
			h.Err = describeDelayErr(tcpErr)
		}

		uctx, ucancel := contextWithTimeout(3 * time.Second)
		udpStatus, udpErr := engine.ProbeIngressSOCKS5UDP(uctx, listenAddr, port, authUser, authPass, "1.1.1.1:53")
		ucancel()
		h.UDPStatus = udpStatus
		h.UDP = (udpStatus == "ok")
		if udpErr != nil {
			h.UDPErr = udpErr.Error()
		}
		return h
	}

	var ha, hb HealthResult
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ha = probePort(portA, targetA)
	}()
	go func() {
		defer wg.Done()
		hb = probePort(portBVal, targetB)
	}()
	wg.Wait()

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
	TCP       bool   `json:"tcp"`
	UDP       bool   `json:"udp"`
	UDPStatus string `json:"udp_status"`
	UDPErr    string `json:"udp_err,omitempty"`
	Target    string `json:"target"`
	Delay     int    `json:"delay"`
	Err       string `json:"error,omitempty"`
	CheckedAt int64  `json:"checked_at"`
}

// maybeRelogin 刷新失败且已保存账号密码时，重登面板换新 token。
// 冷却 6 小时：面板风控对频繁重登敏感，宁可晚一点恢复。
func (s *Server) maybeRelogin() bool {
	s.cfg.Mu.Lock()
	autoRelogin := s.cfg.PanelAutoRelogin
	email := s.cfg.PanelEmail
	secret := s.cfg.PanelSecret
	base := s.cfg.PanelBase
	s.cfg.Mu.Unlock()
	if !autoRelogin {
		return false // 默认关闭：后台重登是触发面板风控的主要动作，只在用户手动点登录时打一次
	}
	if email == "" || secret == "" || base == "" {
		return false
	}
	s.mu.Lock()
	if time.Since(s.lastLoginTry) < 6*time.Hour {
		s.mu.Unlock()
		return false
	}
	s.lastLoginTry = time.Now()
	s.mu.Unlock()

	pc := s.getPanel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	lr, err := pc.Login(ctx, base, email, secret)
	if err != nil {
		s.mu.Lock()
		s.autoMsg = "面板重登失败: " + err.Error()
		s.mu.Unlock()
		return false
	}
	var newSubURL string
	if u, err := pc.GetSubscribeURL(ctx, base, lr.Token); err == nil && u != "" {
		if panel.IsPlaceholderHost(u) {
			u = panel.ReplaceHost(u, base)
		}
		newSubURL = u
	}
	s.cfg.Mu.Lock()
	s.cfg.PanelToken = lr.Token
	if newSubURL != "" {
		s.cfg.SubURL = newSubURL
	}
	s.cfg.Mu.Unlock()
	_ = store.Save()
	return true
}

// maybeAutoRefresh 到点则自动刷新订阅
func (s *Server) maybeAutoRefresh() {
	s.cfg.Mu.Lock()
	hours := s.cfg.SubRefreshHours
	subURL := s.cfg.SubURL
	email := s.cfg.PanelEmail
	secret := s.cfg.PanelSecret
	last := s.cfg.Account.LastRefresh
	s.cfg.Mu.Unlock()

	if hours <= 0 {
		return
	}
	if subURL == "" && (email == "" || secret == "") {
		return
	}
	if last > 0 && time.Since(time.Unix(last, 0)) < time.Duration(hours)*time.Hour {
		return
	}
	seq := s.bumpSubSeq()
	rctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	sub, via, finalURL, err := s.fetchSubscription(rctx, subURL)
	cancel()
	if err != nil && s.maybeRelogin() {
		// 刷新失败且有账号密码：重登一次换新 token 再试（6 小时冷却，避免触发风控）
		s.cfg.Mu.Lock()
		subURL = s.cfg.SubURL
		s.cfg.Mu.Unlock()
		rctx2, cancel2 := context.WithTimeout(context.Background(), 120*time.Second)
		sub, via, finalURL, err = s.fetchSubscription(rctx2, subURL)
		cancel2()
	}
	if err != nil {
		s.mu.Lock()
		s.autoMsg = "自动刷新失败: " + err.Error()
		s.mu.Unlock()
		return
	}
	if s.currentSubSeq() != seq {
		return
	}
	if finalURL == "" {
		finalURL = subURL
	}
	n, _, applied, msg, err := s.applyAndRestartSubscription(seq, sub.Body, sub.UserInfo, "subscription", finalURL, true, false)
	if err != nil {
		if errors.Is(err, errSubSeqStale) {
			return
		}
		s.mu.Lock()
		s.autoMsg = "自动刷新失败: " + err.Error()
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	if applied {
		s.autoMsg = fmt.Sprintf("自动刷新成功并重启内核（%d 个节点，%s，%s）", n, via, time.Now().Format("01-02 15:04"))
	} else if msg != "" {
		s.autoMsg = msg
	} else {
		s.autoMsg = fmt.Sprintf("自动刷新成功（%d 个节点，%s，%s）", n, via, time.Now().Format("01-02 15:04"))
	}
	s.mu.Unlock()
}

// handleSubAuto 设置订阅自动刷新间隔（小时，0=关闭）
func (s *Server) handleSubAuto(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Hours int `json:"hours"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	if in.Hours < 0 || in.Hours > 720 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "间隔范围 0-720 小时"})
		return
	}
	s.cfg.Mu.Lock()
	s.cfg.SubRefreshHours = in.Hours
	s.cfg.Mu.Unlock()
	_ = store.Save()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "hours": in.Hours})
}

func (s *Server) handleAdminPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if !decodeJSONBody(w, r, &in) {
		return
	}
	s.cfg.Mu.Lock()
	oldPass := s.cfg.AdminPass
	oldSalt := s.cfg.AdminSalt
	s.cfg.Mu.Unlock()
	if !store.CheckPassword(oldPass, in.Old, oldSalt) {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "原password错误"})
		return
	}
	if len(in.New) < 6 {
		writeJSON(w, 400, map[string]interface{}{"ok": false, "error": "新password至少 6 位"})
		return
	}
	newSalt := store.RandToken(16)
	newPass := store.HashPassword(in.New, newSalt)
	s.cfg.Mu.Lock()
	s.cfg.AdminSalt = newSalt
	s.cfg.AdminPass = newPass
	s.cfg.Mu.Unlock()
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

const maxJSONBody = 4 << 20

var errBodyTooLarge = errors.New("请求体过大（上限 4MB）")

func checkSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
		writeJSON(w, http.StatusForbidden, map[string]interface{}{"ok": false, "error": "非法来源请求"})
		return false
	}
	return true
}

func (s *Server) allowMethod(method string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"ok": false, "error": "请求方法不支持"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !checkSameOrigin(w, r) {
				return
			}
		}
		h(w, r)
	}
}

func requireBody(r *http.Request, v interface{}) error {
	if r.Body == nil {
		return errors.New("请求体为空")
	}
	if r.ContentLength > maxJSONBody {
		return errBodyTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBody+1))
	if err != nil {
		return err
	}
	if len(b) > maxJSONBody {
		return errBodyTooLarge
	}
	return json.Unmarshal(b, v)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := requireBody(r, v); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"ok": false, "error": err.Error()})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "请求格式错误"})
		return false
	}
	return true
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
