package egress

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
)

type stubResolver struct {
	records map[string][]netip.Addr
}

func (r *stubResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if ips, ok := r.records[strings.ToLower(host)]; ok {
		return ips, nil
	}
	return nil, fmt.Errorf("no DNS record for %s", host)
}

type memListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemListener() *memListener {
	return &memListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 18080}
}

func (l *memListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	s, c := net.Pipe()
	select {
	case l.ch <- s:
		return c, nil
	case <-l.closed:
		_ = s.Close()
		_ = c.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = s.Close()
		_ = c.Close()
		return nil, ctx.Err()
	}
}

func TestPolicy_DomainMatchingAndSSRFIPBlocks(t *testing.T) {
	allowed := []string{"api.github.com", "*.githubusercontent.com"}

	goodHosts := []string{
		"api.github.com",
		"API.GITHUB.COM.",
		"raw.githubusercontent.com",
		"a.b.githubusercontent.com",
	}
	for _, h := range goodHosts {
		if !MatchAllowedDomain(h, allowed) {
			t.Errorf("expected %q to match allowlist", h)
		}
	}

	badHosts := []string{
		"",
		"github.com",
		"evil-api.github.com",
		"api.github.com.evil.com",
		"githubusercontent.com", // wildcard must not match bare apex
		"127.0.0.1",
		"[::1]",
		"169.254.169.254",
	}
	for _, h := range badHosts {
		if MatchAllowedDomain(h, allowed) {
			t.Errorf("expected %q to be rejected by allowlist", h)
		}
	}
	if MatchAllowedDomain("anything.com", []string{"*", "*.*"}) {
		t.Error("global wildcards must never match")
	}

	blockedIPs := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.5",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"224.0.0.1",
		"::1",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
	}
	for _, raw := range blockedIPs {
		addr := netip.MustParseAddr(raw)
		if !IsBlockedIP(addr) {
			t.Errorf("expected IP %s to be blocked by SSRF policy", raw)
		}
	}

	publicIPs := []string{"140.82.121.6", "93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"}
	for _, raw := range publicIPs {
		addr := netip.MustParseAddr(raw)
		if IsBlockedIP(addr) {
			t.Errorf("expected public IP %s to be allowed", raw)
		}
	}
}

func TestProxy_ForwardHTTPConnectAuthIsolationAndSSRFDefense(t *testing.T) {
	// Mock public upstream HTTP server served over an in-memory listener.
	upstreamLn := newMemListener()
	defer upstreamLn.Close()

	var sawProxyAuthHeader string
	upstreamSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawProxyAuthHeader = r.Header.Get("Proxy-Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "hello-from-upstream")
		}),
	}
	go func() { _ = upstreamSrv.Serve(upstreamLn) }()
	defer upstreamSrv.Close()

	resolver := &stubResolver{
		records: map[string][]netip.Addr{
			"api.github.com":       {netip.MustParseAddr("140.82.121.6")},
			"rebind.github.com":    {netip.MustParseAddr("169.254.169.254")}, // metadata SSRF!
			"api.openai.com":       {netip.MustParseAddr("104.18.6.192")},
		},
	}

	var (
		blocksMu sync.Mutex
		blocks   []BlockEvent
	)
	proxy := NewProxy(Config{
		Resolver: resolver,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Verify safeDial passed a validated literal IP (never the raw hostname).
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if _, perr := netip.ParseAddr(host); perr != nil {
				return nil, fmt.Errorf("expected literal IP dial target, got %q", addr)
			}
			if host == "140.82.121.6" && strings.HasSuffix(addr, ":80") {
				return upstreamLn.DialContext(ctx, network, addr)
			}
			// Simulate HTTPS CONNECT echo target for port 443.
			s, c := net.Pipe()
			go func() {
				defer s.Close()
				buf := make([]byte, 64)
				n, _ := s.Read(buf)
				_, _ = s.Write([]byte("echo:" + string(buf[:n])))
			}()
			return c, nil
		},
		OnBlock: func(ev BlockEvent) {
			blocksMu.Lock()
			blocks = append(blocks, ev)
			blocksMu.Unlock()
		},
	})

	proxyLn := newMemListener()
	if err := proxy.StartListener(proxyLn); err != nil {
		t.Fatalf("StartListener: %v", err)
	}
	defer proxy.Close()

	userA, passA, err := proxy.RegisterSkill("github-skill", []string{"api.github.com", "rebind.github.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = proxy.RegisterSkill("openai-skill", []string{"api.openai.com"})
	if err != nil {
		t.Fatal(err)
	}

	proxyURLWithAuth := &url.URL{
		Scheme: "http",
		User:   url.UserPassword(userA, passA),
		Host:   "127.0.0.1:18080",
	}
	clientWithAuth := &http.Client{
		Transport: &http.Transport{
			Proxy:       http.ProxyURL(proxyURLWithAuth),
			DialContext: proxyLn.DialContext,
		},
	}

	// 1. Missing Proxy-Authorization -> 407 Proxy Authentication Required.
	noAuthClient := &http.Client{
		Transport: &http.Transport{
			Proxy:       http.ProxyURL(&url.URL{Scheme: "http", Host: "127.0.0.1:18080"}),
			DialContext: proxyLn.DialContext,
		},
	}
	resp, err := noAuthClient.Get("http://api.github.com/repos")
	if err != nil {
		t.Fatalf("unauthenticated proxy GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Errorf("unauthenticated status = %d, want 407", resp.StatusCode)
	}

	// 2. Allowed HTTP request succeeds and strips Proxy-Authorization before upstream.
	resp, err = clientWithAuth.Get("http://api.github.com/repos")
	if err != nil {
		t.Fatalf("allowed HTTP GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello-from-upstream" {
		t.Fatalf("allowed HTTP response = %d %q", resp.StatusCode, string(body))
	}
	if sawProxyAuthHeader != "" {
		t.Errorf("Proxy-Authorization leaked to upstream server: %q", sawProxyAuthHeader)
	}

	// 3. Cross-skill isolation: github-skill cannot reach openai-skill's allowed domain -> 403 + OnBlock.
	resp, err = clientWithAuth.Get("http://api.openai.com/v1/models")
	if err != nil {
		t.Fatalf("disallowed HTTP GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("disallowed domain status = %d, want 403", resp.StatusCode)
	}

	// 4. Allowed domain resolving to 169.254.169.254 (DNS Rebinding / cloud metadata SSRF) -> 403 + OnBlock.
	resp, err = clientWithAuth.Get("http://rebind.github.com/latest/meta-data/")
	if err != nil {
		t.Fatalf("ssrf HTTP GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("SSRF metadata status = %d, want 403", resp.StatusCode)
	}

	// 5. HTTPS CONNECT tunnel succeeds for allowed domain on port 443 and blocks non-443/80 ports.
	authHdr := "Basic " + base64.StdEncoding.EncodeToString([]byte(userA+":"+passA))
	conn, err := proxyLn.DialContext(context.Background(), "tcp", "127.0.0.1:18080")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(conn, "CONNECT api.github.com:443 HTTP/1.1\r\nHost: api.github.com:443\r\nProxy-Authorization: %s\r\n\r\n", authHdr)
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		t.Fatalf("CONNECT 443 failed: status=%q err=%v", statusLine, err)
	}
	_, _ = br.ReadString('\n') // blank header terminator
	_, _ = io.WriteString(conn, "ping")
	reply := make([]byte, 9)
	if _, err := io.ReadFull(br, reply); err != nil || string(reply) != "echo:ping" {
		t.Fatalf("CONNECT tunnel payload = %q err=%v, want echo:ping", string(reply), err)
	}
	_ = conn.Close()

	// Disallowed port (e.g. 22) via CONNECT is blocked.
	conn2, err := proxyLn.DialContext(context.Background(), "tcp", "127.0.0.1:18080")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(conn2, "CONNECT api.github.com:22 HTTP/1.1\r\nHost: api.github.com:22\r\nProxy-Authorization: %s\r\n\r\n", authHdr)
	status2, _ := bufio.NewReader(conn2).ReadString('\n')
	_ = conn2.Close()
	if !strings.Contains(status2, "403") {
		t.Errorf("expected 403 for CONNECT port 22, got %q", status2)
	}

	// Verify OnBlock captured disallowed domain, SSRF metadata IP, and disallowed port.
	blocksMu.Lock()
	gotBlocks := append([]BlockEvent(nil), blocks...)
	blocksMu.Unlock()
	if len(gotBlocks) != 3 {
		t.Fatalf("expected 3 BlockEvents, got %d: %+v", len(gotBlocks), gotBlocks)
	}
	if gotBlocks[0].SkillName != "github-skill" || gotBlocks[0].TargetHost != "api.openai.com" {
		t.Errorf("unexpected block[0]: %+v", gotBlocks[0])
	}
	if gotBlocks[1].TargetHost != "rebind.github.com" || !strings.Contains(gotBlocks[1].Reason, "SSRF") {
		t.Errorf("unexpected block[1]: %+v", gotBlocks[1])
	}
	if gotBlocks[2].TargetPort != 22 {
		t.Errorf("unexpected block[2]: %+v", gotBlocks[2])
	}
}
