package engine

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ProbeIngressTCP 通过本地混合代理端口发起 HTTP HEAD（若返回 405 则回退 GET）探测连通性与延迟。
func ProbeIngressTCP(ctx context.Context, listenAddr string, port int, user, pass, targetURL string) (int, error) {
	if port <= 0 {
		return 0, fmt.Errorf("invalid proxy port: %d", port)
	}
	if targetURL == "" {
		targetURL = SpeedTestURL
	}

	host := strings.Trim(probeHostFor(listenAddr), "[]")
	proxyURL := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	if user != "" {
		proxyURL.User = url.UserPassword(user, pass)
	}

	tr := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr}
	if dl, ok := ctx.Deadline(); ok {
		d := time.Until(dl)
		if d <= 0 {
			return 0, context.DeadlineExceeded
		}
		client.Timeout = d
	}

	start := time.Now()
	doReq := func(method string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
		if err != nil {
			return nil, err
		}
		return client.Do(req)
	}

	resp, err := doReq(http.MethodHead)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusMethodNotAllowed {
		resp, err = doReq(http.MethodGet)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
	}

	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("unexpected HTTP status: %d", resp.StatusCode)
	}
	elapsed := int(time.Since(start).Milliseconds())
	if elapsed < 0 {
		elapsed = 0
	}
	return elapsed, nil
}

// ProbeIngressSOCKS5UDP 通过本地 SOCKS5 端口发起 UDP ASSOCIATE 并发送最小 DNS A 查询，
// 返回状态 "ok" | "tcp_only" | "timeout"。
func ProbeIngressSOCKS5UDP(ctx context.Context, listenAddr string, port int, user, pass, dnsAddr string) (string, error) {
	if port <= 0 {
		return "tcp_only", fmt.Errorf("invalid proxy port: %d", port)
	}
	if dnsAddr == "" {
		dnsAddr = "1.1.1.1:53"
	}

	host := strings.Trim(probeHostFor(listenAddr), "[]")
	tcpAddr := net.JoinHostPort(host, strconv.Itoa(port))

	tcpConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", tcpAddr)
	if err != nil {
		return classifyProbeErr(ctx, err)
	}
	defer tcpConn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = tcpConn.SetDeadline(dl)
	}

	// 1. SOCKS5 greeting
	if err := socks5Handshake(tcpConn, user, pass); err != nil {
		return classifyProbeErr(ctx, err)
	}

	// 2. UDP ASSOCIATE
	req := []byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
	if _, err := tcpConn.Write(req); err != nil {
		return classifyProbeErr(ctx, err)
	}

	bndAddr, bndPort, err := readSOCKS5Reply(tcpConn)
	if err != nil {
		return classifyProbeErr(ctx, err)
	}

	relayHost := strings.Trim(bndAddr, "[]")
	if ip := net.ParseIP(relayHost); ip != nil && ip.IsUnspecified() {
		relayHost = host
	}

	// 3. Dial UDP relay while keeping TCP control connection open
	udpConn, err := (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort(relayHost, strconv.Itoa(int(bndPort))))
	if err != nil {
		return classifyProbeErr(ctx, err)
	}
	defer udpConn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = udpConn.SetDeadline(dl)
	} else {
		_ = udpConn.SetDeadline(time.Now().Add(5 * time.Second))
	}

	// 4. Build SOCKS5 UDP header + minimal DNS A-query for cloudflare.com
	udpHeader, err := buildSOCKS5UDPHeader(dnsAddr)
	if err != nil {
		return "tcp_only", err
	}
	txID, dnsQuery, err := buildMinimalDNSQuery()
	if err != nil {
		return "tcp_only", err
	}

	pkt := make([]byte, 0, len(udpHeader)+len(dnsQuery))
	pkt = append(pkt, udpHeader...)
	pkt = append(pkt, dnsQuery...)
	if _, err := udpConn.Write(pkt); err != nil {
		return classifyProbeErr(ctx, err)
	}

	// 5. Read UDP reply, strip SOCKS5 UDP header, verify DNS Transaction ID
	buf := make([]byte, 4096)
	n, err := udpConn.Read(buf)
	if err != nil {
		return classifyProbeErr(ctx, err)
	}

	payload, err := stripSOCKS5UDPHeader(buf[:n])
	if err != nil {
		return "tcp_only", err
	}
	if len(payload) < 2 || payload[0] != txID[0] || payload[1] != txID[1] {
		return "tcp_only", fmt.Errorf("DNS transaction ID mismatch")
	}
	return "ok", nil
}

func classifyProbeErr(ctx context.Context, err error) (string, error) {
	if ctx.Err() != nil {
		return "timeout", err
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout", err
	}
	return "tcp_only", err
}

func socks5Handshake(conn net.Conn, user, pass string) error {
	var greeting []byte
	if user != "" {
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greeting = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greeting); err != nil {
		return err
	}

	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return err
	}
	if choice[0] != 0x05 {
		return fmt.Errorf("unexpected SOCKS version: %d", choice[0])
	}

	switch choice[1] {
	case 0x00:
		return nil
	case 0x02:
		if user == "" {
			return fmt.Errorf("server requires username/password auth")
		}
		if len(user) > 255 || len(pass) > 255 {
			return fmt.Errorf("SOCKS5 credentials too long")
		}
		auth := make([]byte, 0, 3+len(user)+len(pass))
		auth = append(auth, 0x01, byte(len(user)))
		auth = append(auth, user...)
		auth = append(auth, byte(len(pass)))
		auth = append(auth, pass...)
		if _, err := conn.Write(auth); err != nil {
			return err
		}
		var resp [2]byte
		if _, err := io.ReadFull(conn, resp[:]); err != nil {
			return err
		}
		if resp[1] != 0x00 {
			return fmt.Errorf("SOCKS5 auth failed with status %d", resp[1])
		}
		return nil
	default:
		return fmt.Errorf("unsupported SOCKS5 auth method: 0x%02x", choice[1])
	}
}

func readSOCKS5Reply(conn net.Conn) (string, uint16, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return "", 0, err
	}
	if hdr[0] != 0x05 {
		return "", 0, fmt.Errorf("unexpected SOCKS5 reply version: %d", hdr[0])
	}
	if hdr[1] != 0x00 {
		return "", 0, fmt.Errorf("SOCKS5 UDP ASSOCIATE failed with REP=0x%02x", hdr[1])
	}

	var addr string
	switch hdr[3] {
	case 0x01:
		var ip4 [4]byte
		if _, err := io.ReadFull(conn, ip4[:]); err != nil {
			return "", 0, err
		}
		addr = net.IP(ip4[:]).String()
	case 0x03:
		var dlen [1]byte
		if _, err := io.ReadFull(conn, dlen[:]); err != nil {
			return "", 0, err
		}
		dom := make([]byte, int(dlen[0]))
		if _, err := io.ReadFull(conn, dom); err != nil {
			return "", 0, err
		}
		addr = string(dom)
	case 0x04:
		var ip6 [16]byte
		if _, err := io.ReadFull(conn, ip6[:]); err != nil {
			return "", 0, err
		}
		addr = net.IP(ip6[:]).String()
	default:
		return "", 0, fmt.Errorf("unsupported SOCKS5 ATYP: 0x%02x", hdr[3])
	}

	var portBuf [2]byte
	if _, err := io.ReadFull(conn, portBuf[:]); err != nil {
		return "", 0, err
	}
	return addr, binary.BigEndian.Uint16(portBuf[:]), nil
}

func buildSOCKS5UDPHeader(dstAddr string) ([]byte, error) {
	host, portStr, err := net.SplitHostPort(dstAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid dnsAddr %q: %w", dstAddr, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, fmt.Errorf("invalid dns port %q", portStr)
	}

	hdr := []byte{0x00, 0x00, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			hdr = append(hdr, 0x01)
			hdr = append(hdr, ip4...)
		} else {
			hdr = append(hdr, 0x04)
			hdr = append(hdr, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return nil, fmt.Errorf("invalid dns host %q", host)
		}
		hdr = append(hdr, 0x03, byte(len(host)))
		hdr = append(hdr, host...)
	}

	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(portNum))
	hdr = append(hdr, portBuf[:]...)
	return hdr, nil
}

func stripSOCKS5UDPHeader(pkt []byte) ([]byte, error) {
	if len(pkt) < 4 {
		return nil, fmt.Errorf("SOCKS5 UDP packet too short: %d", len(pkt))
	}
	if pkt[2] != 0x00 {
		return nil, fmt.Errorf("fragmented SOCKS5 UDP packet not supported: frag=%d", pkt[2])
	}

	var hdrLen int
	switch pkt[3] {
	case 0x01:
		hdrLen = 4 + 4 + 2
	case 0x03:
		if len(pkt) < 5 {
			return nil, fmt.Errorf("SOCKS5 UDP domain packet too short")
		}
		hdrLen = 4 + 1 + int(pkt[4]) + 2
	case 0x04:
		hdrLen = 4 + 16 + 2
	default:
		return nil, fmt.Errorf("unsupported SOCKS5 UDP ATYP: 0x%02x", pkt[3])
	}

	if len(pkt) < hdrLen {
		return nil, fmt.Errorf("SOCKS5 UDP packet truncated: len=%d want>=%d", len(pkt), hdrLen)
	}
	return pkt[hdrLen:], nil
}

func buildMinimalDNSQuery() ([2]byte, []byte, error) {
	var txID [2]byte
	if _, err := rand.Read(txID[:]); err != nil {
		return txID, nil, err
	}
	// Header: ID(2), Flags=0x0100(2), QDCOUNT=1(2), AN=0(2), NS=0(2), AR=0(2)
	// Question: 10cloudflare3com0, QTYPE=A(1), QCLASS=IN(1)
	query := []byte{
		txID[0], txID[1],
		0x01, 0x00,
		0x00, 0x01,
		0x00, 0x00,
		0x00, 0x00,
		0x00, 0x00,
		10, 'c', 'l', 'o', 'u', 'd', 'f', 'l', 'a', 'r', 'e',
		3, 'c', 'o', 'm',
		0x00,
		0x00, 0x01,
		0x00, 0x01,
	}
	return txID, query, nil
}
