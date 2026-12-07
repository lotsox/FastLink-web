package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Status struct {
	Running   bool   `json:"running"`
	PID       int    `json:"pid"`
	StartedAt int64  `json:"started_at"`
	LastError string `json:"last_error"`
	CorePath  string `json:"core_path"`
	ConfigAt  string `json:"config_path"`
	LogPath   string `json:"log_path"`
}

type Engine struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	running   bool
	startedAt time.Time
	lastErr   string
	cfgPath   string
	logPath   string
	corePath  string
	dataDir   string
	apiAddr   string
	apiSecret string
	logRing   *ring
	logFile   *os.File
	exitCh    chan struct{}
	stopCh    chan struct{}
	stopOnce  *sync.Once
	pidPath   string
	adopted   bool
	pidOv     int
}

func New(apiAddr, apiSecret string) *Engine {
	return &Engine{apiAddr: apiAddr, apiSecret: apiSecret, logRing: newRing(800)}
}

// SetDataDir 设置数据目录（用于记录内核 PID，便于重启后接管）
func (e *Engine) SetDataDir(dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dataDir = dir
	e.pidPath = filepath.Join(dir, "core", "core.pid")
}

// SetCorePath 设置内核可执行文件路径
func (e *Engine) SetCorePath(p string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p != "" {
		e.corePath = p
	}
}

func coreFileName() string {
	if runtime.GOOS == "windows" {
		return "mihomo.exe"
	}
	return "mihomo"
}

// TryAdopt 在上次进程遗留内核仍在运行时接管它（用控制接口 secret 校验身份）
func (e *Engine) TryAdopt(ctx context.Context) bool {
	e.mu.Lock()
	pidPath := e.pidPath
	e.mu.Unlock()
	if pidPath == "" {
		return false
	}
	b, err := os.ReadFile(pidPath)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// 用控制接口确认确实是"我们的内核"（secret 匹配）才接管
	if _, err := e.api(ctx, "/version"); err != nil {
		return false
	}
	e.mu.Lock()
	e.running = true
	e.adopted = true
	e.pidOv = pid
	e.lastErr = ""
	e.startedAt = time.Now()
	if e.pidPath != "" {
		e.logPath = filepath.Join(filepath.Dir(filepath.Dir(e.pidPath)), "logs", "core.log")
	}
	e.mu.Unlock()
	_ = proc // 保留句柄语义：停止时按 PID 结束
	return true
}

func (e *Engine) Ring() *ring { return e.logRing }

func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := Status{Running: e.running, LastError: e.lastErr, CorePath: e.corePath, ConfigAt: e.cfgPath, LogPath: e.logPath}
	if e.cmd != nil && e.cmd.Process != nil {
		st.PID = e.cmd.Process.Pid
	} else if e.pidOv > 0 {
		st.PID = e.pidOv
	}
	if !e.startedAt.IsZero() {
		st.StartedAt = e.startedAt.Unix()
	}
	return st
}

// Start 启动 mihomo 内核
func (e *Engine) Start(corePath, dataDir string, cfgYAML []byte, probePort int) error {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return fmt.Errorf("内核已在运行")
	}
	e.mu.Unlock()

	coreDir := filepath.Join(dataDir, "core")
	logDir := filepath.Join(dataDir, "logs")
	_ = os.MkdirAll(coreDir, 0o755)
	_ = os.MkdirAll(logDir, 0o755)

	if _, err := os.Stat(corePath); err != nil {
		return fmt.Errorf("内核不存在: %s（请放到该路径或运行一键安装脚本）", corePath)
	}
	if probePort > 0 {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", probePort), 400*time.Millisecond); err == nil {
			c.Close()
			return fmt.Errorf("端口 %d 已被占用（可能是上次残留的内核进程），请先结束进程或换端口", probePort)
		}
	}
	cfgPath := filepath.Join(coreDir, "config.yaml")
	if err := os.WriteFile(cfgPath, cfgYAML, 0o600); err != nil {
		return err
	}
	logPath := filepath.Join(logDir, "core.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}

	cmd := exec.Command(corePath, "-d", coreDir, "-f", cfgPath)
	cmd.Dir = coreDir
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.Env = append(os.Environ(), "MIHOMO_HOME="+coreDir)
	if err := cmd.Start(); err != nil {
		lf.Close()
		return err
	}

	exitCh := make(chan struct{})
	stopCh := make(chan struct{})
	stopOnce := &sync.Once{}
	e.mu.Lock()
	e.exitCh = exitCh
	e.stopCh = stopCh
	e.stopOnce = stopOnce
	e.cmd = cmd
	e.running = true
	e.startedAt = time.Now()
	e.lastErr = ""
	e.cfgPath = cfgPath
	e.logPath = logPath
	e.corePath = corePath
	e.dataDir = dataDir
	e.logFile = lf
	e.adopted = false
	e.pidOv = 0
	e.mu.Unlock()
	if e.pidPath != "" {
		_ = os.WriteFile(e.pidPath, []byte(fmt.Sprintf("%d", cmd.Process.Pid)), 0o644)
	}

	// 跟踪日志 + 退出
	go func() {
		f, err := os.Open(logPath)
		if err != nil {
			return
		}
		defer f.Close()
		r := bufio.NewReader(f)
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			line, err := r.ReadString('\n')
			if line != "" {
				e.logRing.add(strings.TrimRight(line, "\r\n"))
			}
			if err != nil {
				if err == io.EOF {
					select {
					case <-stopCh:
						return
					case <-time.After(200 * time.Millisecond):
						continue
					}
				}
				return
			}
		}
	}()

	go func() {
		err := cmd.Wait()
		stopOnce.Do(func() { close(stopCh) })
		close(exitCh)
		e.mu.Lock()
		e.running = false
		if err != nil {
			e.lastErr = fmt.Sprintf("内核退出: %v", err)
		} else {
			e.lastErr = "内核已退出"
		}
		if e.logFile != nil {
			e.logFile.Close()
			e.logFile = nil
		}
		if e.pidPath != "" {
			_ = os.Remove(e.pidPath)
		}
		e.mu.Unlock()
	}()

	if probePort <= 0 {
		return nil
	}

	// 启动自检：等待代理端口就绪；内核若提前退出则返回日志
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exitCh:
			lines := e.logRing.tail(10)
			e.mu.Lock()
			e.running = false
			e.lastErr = "内核启动失败"
			e.mu.Unlock()
			return fmt.Errorf("内核启动失败：\n%s", strings.Join(lines, "\n"))
		default:
		}
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", probePort), 400*time.Millisecond); err == nil {
			c.Close()
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("内核在 45 秒内未监听端口 %d，请检查日志", probePort)
}

func probeHostFor(listenAddr string) string {
	switch listenAddr {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "[::1]"
	default:
		trimmed := strings.Trim(listenAddr, "[]")
		if ip := net.ParseIP(trimmed); ip != nil && ip.To4() == nil {
			return "[" + trimmed + "]"
		}
		return listenAddr
	}
}

func tcpReady(host string, port int, timeout time.Duration) bool {
	if port <= 0 {
		return true
	}
	c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// StartWithPorts 启动内核并校验双代理端口均就绪
func (e *Engine) StartWithPorts(ctx context.Context, yamlBytes []byte, listenAddr string, portA, portB int) error {
	probeHost := probeHostFor(listenAddr)
	for _, port := range []int{portA, portB} {
		if port > 0 && tcpReady(probeHost, port, 400*time.Millisecond) {
			return fmt.Errorf("端口 %d 已被占用（%s:%d），请先结束占用进程或换端口", port, probeHost, port)
		}
	}

	e.mu.Lock()
	corePath := e.corePath
	dataDir := e.dataDir
	e.mu.Unlock()
	if corePath == "" && dataDir != "" {
		corePath = filepath.Join(dataDir, "core", coreFileName())
	}

	if err := e.Start(corePath, dataDir, yamlBytes, 0); err != nil {
		return err
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			_ = e.Stop()
			return err
		}
		if !e.Status().Running {
			_ = e.Stop()
			lines := e.logRing.tail(10)
			return fmt.Errorf("内核启动失败：\n%s", strings.Join(lines, "\n"))
		}
		if tcpReady(probeHost, portA, 300*time.Millisecond) && tcpReady(probeHost, portB, 300*time.Millisecond) {
			return nil
		}
		select {
		case <-ctx.Done():
			_ = e.Stop()
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	_ = e.Stop()
	return fmt.Errorf("内核在 10 秒内未监听端口 %d 和 %d", portA, portB)
}

func (e *Engine) Stop() error {
	e.mu.Lock()
	cmd := e.cmd
	running := e.running
	adopted := e.adopted
	pidOv := e.pidOv
	pidPath := e.pidPath
	stopCh := e.stopCh
	stopOnce := e.stopOnce
	e.mu.Unlock()
	if stopOnce != nil && stopCh != nil {
		stopOnce.Do(func() { close(stopCh) })
	}
	if !running {
		return nil
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	} else if adopted && pidOv > 0 {
		if p, err := os.FindProcess(pidOv); err == nil {
			_ = p.Kill()
		}
		e.mu.Lock()
		e.running = false
		e.adopted = false
		e.pidOv = 0
		e.mu.Unlock()
		if pidPath != "" {
			_ = os.Remove(pidPath)
		}
		return nil
	} else {
		return nil
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		r := e.running
		e.mu.Unlock()
		if !r {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

func (e *Engine) Logs(n int) []string { return e.logRing.tail(n) }

// ---- mihomo RESTful API ----

func (e *Engine) api(ctx context.Context, path string) ([]byte, error) {
	u := "http://" + e.apiAddr + path
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	if e.apiSecret != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiSecret)
	}
	cl := &http.Client{Timeout: 8 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("API %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return b, nil
}

// Delay 通过内核 API 测节点延迟
func (e *Engine) Delay(ctx context.Context, name, testURL string) (int, error) {
	if testURL == "" {
		testURL = SpeedTestURL
	}
	path := "/proxies/" + urlPathEscape(name) + "/delay?timeout=5000&url=" + urlQueryEscape(testURL)
	b, err := e.api(ctx, path)
	if err != nil {
		return 0, err
	}
	var v struct {
		Delay int `json:"delay"`
	}
	if _, err := fmt.Sscanf(string(b), `{"delay":%d`, &v.Delay); err != nil {
		// 兜底：手工找数字
		s := string(b)
		if i := strings.Index(s, "\"delay\":"); i >= 0 {
			n, _ := strconv.Atoi(strings.TrimRight(strings.Fields(s[i+8:])[0], "}"))
			v.Delay = n
		}
	}
	if v.Delay <= 0 {
		return 0, fmt.Errorf("测速失败: %s", strings.TrimSpace(string(b)))
	}
	return v.Delay, nil
}

// Proxies 读取内核当前代理列表（含运行时选择状态）
func (e *Engine) Proxies(ctx context.Context) (map[string]interface{}, error) {
	b, err := e.api(ctx, "/proxies")
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := jsonUnmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Select 切换 PROXY 组的选中项
func (e *Engine) Select(ctx context.Context, group, name string) error {
	body := fmt.Sprintf(`{"name":%q}`, name)
	u := "http://" + e.apiAddr + "/proxies/" + urlPathEscape(group)
	req, err := http.NewRequestWithContext(ctx, "PUT", u, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiSecret != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiSecret)
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("API %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

// ---- ring buffer ----

type ring struct {
	mu   sync.Mutex
	buf  []string
	size int
}

func newRing(n int) *ring { return &ring{size: n} }

func (r *ring) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, s)
	if len(r.buf) > r.size {
		r.buf = r.buf[len(r.buf)-r.size:]
	}
}

func (r *ring) tail(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 || n > len(r.buf) {
		n = len(r.buf)
	}
	out := make([]string, n)
	copy(out, r.buf[len(r.buf)-n:])
	return out
}
