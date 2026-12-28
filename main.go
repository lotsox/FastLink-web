package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"flappweb/internal/clientimport"
	"flappweb/internal/engine"
	"flappweb/internal/panel"
	"flappweb/internal/store"
	"flappweb/internal/subparse"
	"flappweb/internal/webui"
)

func main() {
	var (
		addr      = flag.String("addr", ":8080", "Web 监听地址")
		dataDir   = flag.String("data", "./data", "数据目录（配置/内核/日志）")
		core      = flag.String("core", "", "mihomo 内核路径（默认 <data>/core/mihomo）")
		adminPw   = flag.String("admin-pass", "", "首次启动时设置 Web 管理密码")
		setOnly   = flag.Bool("set-only", false, "仅写入配置后退出（内部使用）")
		impClient = flag.Bool("import-client", false, "从已安装的 Fastlink 客户端读取并解密配置，输出 JSON 后退出")
		clientDir = flag.String("client-dir", "", "客户端数据目录（默认自动探测）")
		pEmail    = flag.String("panel-email", "", "面板账号（配合 -panel-login）")
		pPass     = flag.String("panel-pass", "", "面板密码（配合 -panel-login，会落盘到 config.json）")
		pBase     = flag.String("panel-base", "", "面板地址（可选，留空用已保存值或内置域名）")
		pLogin    = flag.Bool("panel-login", false, "用账号密码登录面板并拉取订阅，成功后退出（不需要 Web 控制台）")
		impCreds  = flag.Bool("import-creds", false, "从本机 Fastlink 客户端读出账号+密码，写入 data/config.json 后退出")
		impNodes  = flag.String("import-nodes", "", "从文件导入节点（Clash YAML 或分享链接）并合并到 data/config.json 后退出（需先停服务；供无 Web 口令的部署点离线同步）")
	)
	flag.Parse()

	if *impClient {
		runImport(*clientDir)
		return
	}

	dir, err := filepath.Abs(*dataDir)
	if err != nil {
		log.Fatalf("数据目录无效: %v", err)
	}
	cfg, err := store.Open(dir)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}
	if *impCreds {
		dirs := clientimport.DefaultDirs()
		for _, d := range dirs {
			dec, err := clientimport.Load(d)
			if err != nil {
				continue
			}
			if dec.Email == "" || dec.PanelSecret == "" {
				log.Printf("跳过 %s：邮箱或密码为空", d)
				continue
			}
			cfg.PanelEmail = dec.Email
			cfg.PanelSecret = dec.PanelSecret
			if err := store.Save(); err != nil {
				log.Fatalf("保存失败: %v", err)
			}
			fmt.Printf("已写入面板凭据：email=%s 密码长度=%d\n", dec.Email, len(dec.PanelSecret))
			return
		}
		log.Fatalf("未能在客户端数据里取到账号与密码")
	}
	if *pLogin {
		if err := runPanelLogin(cfg, *pBase, *pEmail, *pPass); err != nil {
			log.Fatalf("面板登录失败: %v", err)
		}
		return
	}
	if *impNodes != "" {
		if err := runImportNodes(cfg, *impNodes); err != nil {
			log.Fatalf("导入节点失败: %v", err)
		}
		return
	}
	if *core != "" {
		cfg.CorePath = *core
		_ = store.Save()
	}
	if *adminPw != "" {
		cfg.AdminSalt = store.RandToken(16)
		cfg.AdminPass = store.HashPassword(*adminPw, cfg.AdminSalt)
		if err := store.Save(); err != nil {
			log.Printf("保存管理员密码失败: %v", err)
		} else {
			log.Printf("已设置 Web 管理密码")
		}
	}
	if cfg.InitialAdminPass != "" && *adminPw == "" && !*setOnly {
		log.Printf("已生成随机 Web 管理密码: %s（请登录后及时修改）", cfg.InitialAdminPass)
	}

	eng := engine.New(cfg.APIAddr, cfg.APISecret)
	eng.SetDataDir(dir)
	eng.SetCorePath(cfg.CorePath)
	if *setOnly {
		return
	}
	{
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		if eng.TryAdopt(ctx) {
			log.Printf("已接管上次运行的内核进程")
		}
		cancel()
	}
	srv := webui.New(cfg, eng)

	// 启动时若配置了自动运行则拉起内核
	if os.Getenv("FLAPP_AUTOSTART") == "1" && len(cfg.Nodes) > 0 {
		go srv.AutoStart()
	}

	srv.StartBackground(context.Background())
	log.Printf("Flapp Web 已启动: http://%s/  数据目录: %s", *addr, dir)
	if err := http.ListenAndServe(*addr, srv.Handler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runPanelLogin 用账号+密码登录面板 → 取订阅地址 → 拉节点 → 落盘。
// 长期使用只需要给一次账号密码，不依赖 Web 控制台。
func runPanelLogin(cfg *store.Config, base, email, pass string) error {
	if email != "" {
		cfg.PanelEmail = email
	}
	if pass != "" {
		cfg.PanelSecret = pass
	}
	if cfg.PanelEmail == "" {
		return fmt.Errorf("缺少面板账号：-panel-email")
	}
	if cfg.PanelSecret == "" {
		return fmt.Errorf("缺少面板密码：命令行首次传入后会保存到 config.json")
	}

	bases := []string{}
	if base != "" {
		bases = append(bases, base)
	}
	if cfg.PanelBase != "" {
		bases = append(bases, cfg.PanelBase)
	}
	bases = append(bases, cfg.PanelExtra...)
	seen := map[string]bool{}
	uniq := bases[:0]
	for _, b := range bases {
		b = strings.TrimRight(strings.TrimSpace(b), "/")
		if b == "" || seen[b] {
			continue
		}
		seen[b] = true
		uniq = append(uniq, b)
	}

	if len(uniq) == 0 {
		return fmt.Errorf("未配置面板地址：请通过 -panel-base 传入，或在 config.json 配置 panel_extra_domains")
	}

	cl := panel.New(cfg.FetchProxy)
	if cfg.APIPrefix != "" {
		cl.Prefix = cfg.APIPrefix
	}
	var lastErr error
	for _, b := range uniq {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		lr, err := cl.Login(ctx, b, cfg.PanelEmail, cfg.PanelSecret)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", b, err)
			cancel()
			continue
		}
		cfg.PanelBase = b
		cfg.PanelToken = lr.Token
		if u, err := cl.GetSubscribeURL(ctx, b, lr.Token); err == nil && u != "" {
			if panel.IsPlaceholderHost(u) {
				u = panel.ReplaceHost(u, b)
			}
			cfg.SubURL = u
		}
		if info, err := cl.UserInfo(ctx, b, lr.Token); err == nil {
			applyPanelInfo(&cfg.Account, info)
		}
		var sub *panel.Subscription
		var serr error
		if cfg.SubURL != "" {
			sub, serr = cl.FetchSubscription(ctx, cfg.SubURL, cfg.SubUA)
		}
		cancel()
		if sub == nil {
			_ = store.Save()
			if serr == nil {
				serr = fmt.Errorf("面板未下发订阅地址")
			}
			return fmt.Errorf("登录成功（%s）但拉订阅失败: %v", b, serr)
		}
		nodes, _, perr := subparse.ParseClash(sub.Body)
		if perr != nil {
			return fmt.Errorf("订阅解析失败: %v", perr)
		}
		cfg.Nodes = nodes
		cfg.SubRaw = string(sub.Body)
		cfg.Account.Source = "subscription"
		cfg.Account.LastRefresh = time.Now().Unix()
		if err := store.Save(); err != nil {
			return fmt.Errorf("保存配置失败: %v", err)
		}
		fmt.Printf("登录成功\n  面板: %s\n  订阅: %s\n  节点: %d\n", b, cfg.SubURL, len(nodes))
		return nil
	}
	return lastErr
}

func applyPanelInfo(a *store.Account, m map[string]interface{}) {
	num := func(k string) int64 {
		switch v := m[k].(type) {
		case float64:
			return int64(v)
		case string:
			n, _ := strconv.ParseInt(v, 10, 64)
			return n
		}
		return 0
	}
	if s, ok := m["email"].(string); ok && s != "" {
		a.Email = s
	}
	if s, ok := m["plan_name"].(string); ok && s != "" {
		a.PlanName = s
	}
	a.Upload = num("u")
	a.Download = num("d")
	if t := num("transfer_enable"); t > 0 {
		a.Total = t
	}
	if e := num("expired_at"); e > 0 {
		a.ExpireUnix = e
	}
}

// runImportNodes 离线导入节点（Clash YAML 或分享链接）并合并到 config.json。
// 与 Web「手动导入」复用同一套合并规则（保留自建节点与链式引用、修剪链）。
// 供无 Web 管理口令的部署点（如仅 SSH 可达的服务器）同步节点：请先停服务再执行，随后启动服务。
func runImportNodes(cfg *store.Config, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(raw)
	nodes, errs := subparse.ParseShareLinks(text)
	src := "manual"
	if len(nodes) == 0 {
		n2, _, perr := subparse.ParseClash(raw)
		if perr != nil {
			if len(errs) > 0 {
				return fmt.Errorf("未能解析出任何节点（分享链接错误: %v；YAML: %v）", errs, perr)
			}
			return fmt.Errorf("解析节点失败: %w", perr)
		}
		nodes = n2
		src = "yaml"
	}
	if len(nodes) == 0 {
		return fmt.Errorf("未能解析出任何节点")
	}

	// 保存前备份（服务必须先停，避免运行中进程回写覆盖本次导入）
	if old, rerr := os.ReadFile(filepath.Join(store.DataDir(), "config.json")); rerr == nil {
		bp := filepath.Join(store.DataDir(), "config.json.bak-client-"+time.Now().Format("20060102-150405"))
		if werr := os.WriteFile(bp, old, 0o600); werr == nil {
			fmt.Printf("已备份: %s\n", bp)
		}
	}
	cfg.Nodes = webui.MergeCustomNodes(cfg, nodes)
	cfg.SubRaw = text
	cfg.Account.Source = src
	cfg.Account.LastRefresh = time.Now().Unix()
	webui.FixChain(cfg)
	if err := store.Save(); err != nil {
		return fmt.Errorf("保存配置失败: %w", err)
	}
	servers := map[string]bool{}
	airport := 0
	custom := 0
	for _, n := range cfg.Nodes {
		if n.Custom {
			custom++
			continue
		}
		airport++
		if s := strings.TrimSpace(n.Server); s != "" {
			servers[s] = true
		}
	}
	list := make([]string, 0, len(servers))
	for s := range servers {
		list = append(list, s)
	}
	sort.Strings(list)
	fmt.Printf("已导入 %d 个机场节点（共 %d 个，保留自建 %d 个）\n  节点域名: %s\n", airport, len(cfg.Nodes), custom, strings.Join(list, ", "))
	return nil
}

func runImport(dir string) {
	dirs := []string{}
	if dir != "" {
		dirs = []string{dir}
	} else {
		dirs = clientimport.DefaultDirs()
	}
	var lastErr error
	for _, d := range dirs {
		out, err := clientimport.Load(d)
		if err != nil {
			lastErr = err
			continue
		}
		out.Warnings = append(out.Warnings, "数据目录: "+d)
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return
	}
	log.Fatalf("导入失败: %v", lastErr)
}
