package engine

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flappweb/internal/store"
	"gopkg.in/yaml.v3"
)

func TestSetCorePathAndStartWithPortsFallback(t *testing.T) {
	eng := New("127.0.0.1:0", "secret")
	dir := t.TempDir()
	eng.SetDataDir(dir)

	// Empty SetCorePath must not overwrite; StartWithPorts should fall back to <dataDir>/core/<coreFileName()>
	eng.SetCorePath("")
	if got := eng.Status().CorePath; got != "" {
		t.Fatalf("expected empty CorePath, got %q", got)
	}

	err := eng.StartWithPorts(context.Background(), []byte("mixed-port: 0\n"), "127.0.0.1", 0, 0)
	if err == nil {
		t.Fatalf("expected error when fallback core binary does not exist")
	}
	wantFallback := filepath.Join(dir, "core", coreFileName())
	if !strings.Contains(err.Error(), wantFallback) {
		t.Fatalf("expected error to reference fallback path %q, got %v", wantFallback, err)
	}

	customPath := filepath.Join(dir, "custom", "mihomo-bin")
	eng.SetCorePath(customPath)
	if got := eng.Status().CorePath; got != customPath {
		t.Fatalf("CorePath = %q, want %q", got, customPath)
	}
	// Setting empty string later must not clear existing corePath
	eng.SetCorePath("")
	if got := eng.Status().CorePath; got != customPath {
		t.Fatalf("CorePath cleared by empty SetCorePath: got %q, want %q", got, customPath)
	}
}

func TestBuildConfigHasIndependentAPortGroup(t *testing.T) {
	cfg := &store.Config{
		ListenAddr:  "127.0.0.1",
		ListenPort:  7890,
		ListenPortB: 7891,
		APIAddr:     "127.0.0.1:9090",
		LogLevel:    "info",
	}
	nodes := []store.Node{
		{Name: "node-vmess", Type: "vmess", Server: "127.0.0.1", Port: 443, Raw: map[string]interface{}{"name": "node-vmess", "type": "vmess", "server": "127.0.0.1", "port": 443}},
		{Name: "node-vless", Type: "vless", Server: "127.0.0.1", Port: 443, Raw: map[string]interface{}{"name": "node-vless", "type": "vless", "server": "127.0.0.1", "port": 443}},
		{Name: "node-http", Type: "http", Server: "127.0.0.1", Port: 8080, Raw: map[string]interface{}{"name": "node-http", "type": "http", "server": "127.0.0.1", "port": 8080}},
		{Name: "node-socks5", Type: "socks5", Server: "127.0.0.1", Port: 1080, Raw: map[string]interface{}{"name": "node-socks5", "type": "socks5", "server": "127.0.0.1", "port": 1080}},
	}

	res, err := BuildConfig(cfg, nodes, nil, "")
	if err != nil {
		t.Fatalf("BuildConfig failed: %v", err)
	}

	var parsed struct {
		Listeners []struct {
			Name  string `yaml:"name"`
			Proxy string `yaml:"proxy"`
		} `yaml:"listeners"`
		ProxyGroups []struct {
			Name    string   `yaml:"name"`
			Type    string   `yaml:"type"`
			Proxies []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
	}
	if err := yaml.Unmarshal(res.YAML, &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal failed: %v", err)
	}

	var proxyATarget string
	for _, l := range parsed.Listeners {
		if l.Name == "proxy-a" {
			proxyATarget = l.Proxy
		}
	}
	if proxyATarget != GroupAPort {
		t.Fatalf("proxy-a listener proxy = %q, want %q", proxyATarget, GroupAPort)
	}

	groupsByName := map[string]struct {
		Type    string
		Proxies []string
	}{}
	for _, g := range parsed.ProxyGroups {
		groupsByName[g.Name] = struct {
			Type    string
			Proxies []string
		}{Type: g.Type, Proxies: g.Proxies}
	}

	aPort, ok := groupsByName[GroupAPort]
	if !ok {
		t.Fatalf("missing %s proxy group", GroupAPort)
	}
	if aPort.Type != "select" {
		t.Fatalf("%s group type = %q, want select", GroupAPort, aPort.Type)
	}
	if len(aPort.Proxies) == 0 || aPort.Proxies[0] != "BEST" {
		t.Fatalf("%s proxies = %v, want first element BEST", GroupAPort, aPort.Proxies)
	}
	if !slices.Contains(aPort.Proxies, "node-vmess") || !slices.Contains(aPort.Proxies, "node-vless") {
		t.Fatalf("%s proxies = %v, expected non-http/socks5 nodes", GroupAPort, aPort.Proxies)
	}
	if slices.Contains(aPort.Proxies, "node-http") || slices.Contains(aPort.Proxies, "node-socks5") {
		t.Fatalf("%s proxies = %v, must exclude http/socks5 nodes", GroupAPort, aPort.Proxies)
	}

	best, ok := groupsByName["BEST"]
	if !ok {
		t.Fatalf("missing BEST proxy group")
	}
	if best.Type != "url-test" {
		t.Fatalf("BEST group type = %q, want url-test", best.Type)
	}
	if slices.Contains(best.Proxies, "node-http") || slices.Contains(best.Proxies, "node-socks5") {
		t.Fatalf("BEST proxies = %v, must exclude http/socks5 nodes", best.Proxies)
	}
}

func TestProbeIngressTCPAndSOCKS5UDP(t *testing.T) {
	// 1. Mock target HTTP server (returns 405 on HEAD to also cover GET fallback)
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer targetSrv.Close()

	// 2. Mock HTTP proxy supporting both CONNECT and plain HTTP requests + Basic auth
	const wantUser, wantPass = "u1", "p1"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != wantAuth {
			w.Header().Set("Proxy-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if r.Method == http.MethodConnect {
			dst, err := net.DialTimeout("tcp", r.Host, 2*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				dst.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				dst.Close()
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() {
				defer dst.Close()
				defer conn.Close()
				_, _ = io.Copy(dst, conn)
			}()
			go func() {
				defer dst.Close()
				defer conn.Close()
				_, _ = io.Copy(conn, dst)
			}()
			return
		}

		req, err := http.NewRequestWithContext(r.Context(), r.Method, r.RequestURI, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
	}))
	defer proxySrv.Close()

	proxyHost, proxyPortStr, err := net.SplitHostPort(strings.TrimPrefix(proxySrv.URL, "http://"))
	if err != nil {
		t.Fatalf("SplitHostPort failed: %v", err)
	}
	proxyPort, _ := strconv.Atoi(proxyPortStr)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ms, err := ProbeIngressTCP(ctx, proxyHost, proxyPort, wantUser, wantPass, targetSrv.URL)
	if err != nil {
		t.Fatalf("ProbeIngressTCP failed: %v", err)
	}
	if ms < 0 {
		t.Fatalf("ProbeIngressTCP elapsed = %d, want >= 0", ms)
	}

	// Also verify CONNECT path via raw TCP tunnel to mock proxy
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				_, _ = conn.Write([]byte("HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n"))
			}(c)
		}
	}()
	tcpPort := ln.Addr().(*net.TCPAddr).Port
	if _, err := ProbeIngressTCP(ctx, "127.0.0.1", tcpPort, "", "", "http://example.com/generate_204"); err != nil {
		t.Fatalf("ProbeIngressTCP raw mock failed: %v", err)
	}

	// 3. Mock SOCKS5 UDP ASSOCIATE relay server
	type relayMode int
	const (
		modeOK relayMode = iota
		modeDrop
		modeBadTxID
	)
	var modeMu sync.Mutex
	curMode := modeOK

	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket failed: %v", err)
	}
	defer udpConn.Close()
	udpPort := udpConn.LocalAddr().(*net.UDPAddr).Port

	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			modeMu.Lock()
			m := curMode
			modeMu.Unlock()
			if m == modeDrop {
				continue
			}
			// Expect IPv4 SOCKS5 UDP header (10 bytes) + DNS payload (>= 2 bytes)
			if n < 12 || buf[3] != 0x01 {
				continue
			}
			reply := make([]byte, n)
			copy(reply, buf[:n])
			if m == modeBadTxID {
				reply[10] ^= 0xff
			}
			_, _ = udpConn.WriteTo(reply, addr)
		}
	}()

	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("SOCKS5 Listen failed: %v", err)
	}
	defer socksLn.Close()
	socksPort := socksLn.Addr().(*net.TCPAddr).Port

	go func() {
		for {
			c, err := socksLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				methods := make([]byte, int(hdr[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				// Require user/pass (0x02)
				_, _ = conn.Write([]byte{0x05, 0x02})
				var verLen [2]byte
				if _, err := io.ReadFull(conn, verLen[:]); err != nil {
					return
				}
				u := make([]byte, int(verLen[1]))
				if _, err := io.ReadFull(conn, u); err != nil {
					return
				}
				var pLen [1]byte
				if _, err := io.ReadFull(conn, pLen[:]); err != nil {
					return
				}
				p := make([]byte, int(pLen[0]))
				if _, err := io.ReadFull(conn, p); err != nil {
					return
				}
				if string(u) != wantUser || string(p) != wantPass {
					_, _ = conn.Write([]byte{0x01, 0x01})
					return
				}
				_, _ = conn.Write([]byte{0x01, 0x00})

				var req [10]byte
				if _, err := io.ReadFull(conn, req[:]); err != nil {
					return
				}
				if req[1] != 0x03 {
					return
				}
				// Reply with 0.0.0.0 + udpPort to verify fallback to probeHostFor(listenAddr)
				var resp [10]byte
				resp[0], resp[1], resp[2], resp[3] = 0x05, 0x00, 0x00, 0x01
				binary.BigEndian.PutUint16(resp[8:10], uint16(udpPort))
				_, _ = conn.Write(resp[:])

				// Keep control connection open until client closes
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	// Success case
	status, err := ProbeIngressSOCKS5UDP(ctx, "127.0.0.1", socksPort, wantUser, wantPass, "1.1.1.1:53")
	if err != nil || status != "ok" {
		t.Fatalf("ProbeIngressSOCKS5UDP(ok) = (%q, %v), want (\"ok\", nil)", status, err)
	}

	// Timeout case
	modeMu.Lock()
	curMode = modeDrop
	modeMu.Unlock()
	tCtx, tCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer tCancel()
	status, err = ProbeIngressSOCKS5UDP(tCtx, "127.0.0.1", socksPort, wantUser, wantPass, "1.1.1.1:53")
	if err == nil || status != "timeout" {
		t.Fatalf("ProbeIngressSOCKS5UDP(timeout) = (%q, %v), want (\"timeout\", non-nil)", status, err)
	}

	// Mismatched TX ID -> tcp_only
	modeMu.Lock()
	curMode = modeBadTxID
	modeMu.Unlock()
	status, err = ProbeIngressSOCKS5UDP(ctx, "127.0.0.1", socksPort, wantUser, wantPass, fmt.Sprintf("1.1.1.1:%d", 53))
	if err == nil || status != "tcp_only" {
		t.Fatalf("ProbeIngressSOCKS5UDP(badTxID) = (%q, %v), want (\"tcp_only\", non-nil)", status, err)
	}
}
