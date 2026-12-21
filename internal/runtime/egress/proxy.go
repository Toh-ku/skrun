package egress

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// BlockEvent captures a rejected outbound request for audit logging (never containing credentials).
type BlockEvent struct {
	Timestamp  time.Time
	SkillName  string
	TargetHost string
	TargetPort int
	Reason     string
}

// Config configures an egress allowlist Proxy instance.
type Config struct {
	ListenAddr   string
	AllowedPorts []int
	Resolver     IPResolver
	DialContext  func(ctx context.Context, network, addr string) (net.Conn, error)
	OnBlock      func(BlockEvent)
}

type sessionPolicy struct {
	skillName      string
	password       string
	allowedDomains []string
}

// Proxy is a lightweight pure-Go HTTP forward and HTTPS CONNECT proxy enforcing
// per-skill domain allowlists, per-session authentication, and IP-level SSRF blocking (ADR-0011).
type Proxy struct {
	allowedPorts []int
	resolver     IPResolver
	dialRaw      func(ctx context.Context, network, addr string) (net.Conn, error)
	onBlock      func(BlockEvent)

	mu       sync.RWMutex
	sessions map[string]sessionPolicy // username -> policy
	ln       net.Listener
	httpSrv  *http.Server
	closed   bool
}

// NewProxy constructs a new allowlist egress Proxy. Call Start or StartListener to serve.
func NewProxy(cfg Config) *Proxy {
	ports := append([]int(nil), cfg.AllowedPorts...)
	if len(ports) == 0 {
		ports = append([]int(nil), defaultAllowedPorts...)
	}
	return &Proxy{
		allowedPorts: ports,
		resolver:     cfg.Resolver,
		dialRaw:      cfg.DialContext,
		onBlock:      cfg.OnBlock,
		sessions:     make(map[string]sessionPolicy),
	}
}

// Start binds a TCP listener on listenAddr (defaulting to "127.0.0.1:0") and begins serving.
func (p *Proxy) Start(listenAddr string) error {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen egress proxy on %q: %w", addr, err)
	}
	return p.StartListener(ln)
}

// StartListener begins serving the proxy over an existing net.Listener.
func (p *Proxy) StartListener(ln net.Listener) error {
	if ln == nil {
		return errors.New("egress proxy listener is required")
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("egress proxy is closed")
	}
	if p.httpSrv != nil {
		p.mu.Unlock()
		return nil
	}
	p.ln = ln
	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
	}
	p.httpSrv = srv
	p.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

// Addr returns the active listener address string, or empty if not started.
func (p *Proxy) Addr() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

// Port returns the active listener TCP port, or 0 if not started or non-TCP.
func (p *Proxy) Port() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.ln == nil {
		return 0
	}
	if tcpAddr, ok := p.ln.Addr().(*net.TCPAddr); ok {
		return tcpAddr.Port
	}
	return 0
}

// RegisterSkill issues fresh per-session random Basic auth credentials bound strictly
// to skillName and allowedDomains.
func (p *Proxy) RegisterSkill(skillName string, allowedDomains []string) (username, password string, err error) {
	if strings.TrimSpace(skillName) == "" {
		return "", "", errors.New("skill name is required")
	}
	if len(allowedDomains) == 0 {
		return "", "", errors.New("allowed_domains must not be empty")
	}
	u, err := randomHex(12)
	if err != nil {
		return "", "", fmt.Errorf("generate proxy username: %w", err)
	}
	pw, err := randomHex(20)
	if err != nil {
		return "", "", fmt.Errorf("generate proxy password: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return "", "", errors.New("egress proxy is closed")
	}
	p.sessions[u] = sessionPolicy{
		skillName:      skillName,
		password:       pw,
		allowedDomains: append([]string(nil), allowedDomains...),
	}
	return u, pw, nil
}

// Unregister removes a registered session credential.
func (p *Proxy) Unregister(username string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sessions, username)
}

// Close shuts down the proxy server and drops all registered session policies.
func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	srv := p.httpSrv
	ln := p.ln
	p.sessions = nil
	p.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return srv.Shutdown(ctx)
	}
	if ln != nil {
		return ln.Close()
	}
	return nil
}

// ServeHTTP handles both HTTPS CONNECT tunneling and plain HTTP forward proxy requests.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	policy, ok := p.authenticate(r.Header.Get("Proxy-Authorization"))
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="skrun-egress"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}

	if r.Method == http.MethodConnect {
		p.handleConnect(w, r, policy)
		return
	}
	p.handleHTTPForward(w, r, policy)
}

func (p *Proxy) authenticate(header string) (sessionPolicy, bool) {
	trimmed := strings.TrimSpace(header)
	if len(trimmed) < len("Basic ") || !strings.EqualFold(trimmed[:len("Basic ")], "Basic ") {
		return sessionPolicy{}, false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(trimmed[len("Basic "):]))
	if err != nil {
		return sessionPolicy{}, false
	}
	user, pass, ok := strings.Cut(string(decoded), ":")
	if !ok || user == "" || pass == "" {
		return sessionPolicy{}, false
	}

	p.mu.RLock()
	policy, exists := p.sessions[user]
	p.mu.RUnlock()
	if !exists {
		return sessionPolicy{}, false
	}
	if len(pass) != len(policy.password) || subtle.ConstantTimeCompare([]byte(pass), []byte(policy.password)) != 1 {
		return sessionPolicy{}, false
	}
	return policy, true
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request, policy sessionPolicy) {
	host, port, err := parseHostPort(r.Host, 443)
	if err != nil {
		p.emitBlock(policy.skillName, r.Host, 0, "invalid_target: "+err.Error())
		http.Error(w, "forbidden: invalid destination", http.StatusForbidden)
		return
	}
	if err := p.checkPolicy(policy, host, port); err != nil {
		http.Error(w, "forbidden: "+err.Error(), http.StatusForbidden)
		return
	}

	upstreamConn, err := safeDial(r.Context(), p.resolver, p.dialRaw, host, port)
	if err != nil {
		if errors.Is(err, ErrSSRFBlocked) {
			p.emitBlock(policy.skillName, host, port, err.Error())
			http.Error(w, "forbidden: "+err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, "bad gateway: "+err.Error(), http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "proxy hijacking unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = clientConn.Close()
		_ = upstreamConn.Close()
		return
	}

	var clientReader io.Reader = clientConn
	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(clientBuf.Reader, clientConn)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstreamConn, clientReader)
		closeWrite(upstreamConn)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upstreamConn)
		closeWrite(clientConn)
	}()
	wg.Wait()
	_ = clientConn.Close()
	_ = upstreamConn.Close()
}

func (p *Proxy) handleHTTPForward(w http.ResponseWriter, r *http.Request, policy sessionPolicy) {
	if r.URL == nil || (r.URL.Scheme != "http" && r.URL.Scheme != "https") {
		http.Error(w, "bad request: absolute HTTP proxy URL required", http.StatusBadRequest)
		return
	}

	defaultPort := 80
	if r.URL.Scheme == "https" {
		defaultPort = 443
	}
	hostPort := r.URL.Host
	if hostPort == "" {
		hostPort = r.Host
	}
	host, port, err := parseHostPort(hostPort, defaultPort)
	if err != nil {
		p.emitBlock(policy.skillName, hostPort, 0, "invalid_target: "+err.Error())
		http.Error(w, "forbidden: invalid destination", http.StatusForbidden)
		return
	}
	if err := p.checkPolicy(policy, host, port); err != nil {
		http.Error(w, "forbidden: "+err.Error(), http.StatusForbidden)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _ string, addr string) (net.Conn, error) {
			dHost, dPort, perr := parseHostPort(addr, defaultPort)
			if perr != nil {
				return nil, perr
			}
			if cerr := p.checkPolicy(policy, dHost, dPort); cerr != nil {
				return nil, cerr
			}
			conn, derr := safeDial(ctx, p.resolver, p.dialRaw, dHost, dPort)
			if derr != nil && errors.Is(derr, ErrSSRFBlocked) {
				p.emitBlock(policy.skillName, dHost, dPort, derr.Error())
			}
			return conn, derr
		},
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	defer tr.CloseIdleConnections()

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, ErrDomainDenied) || errors.Is(err, ErrPortDenied) || errors.Is(err, ErrSSRFBlocked) {
			http.Error(w, "forbidden: "+err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, "bad gateway: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	dstHeaders := w.Header()
	for k, vals := range resp.Header {
		if isHopByHopHeader(k) {
			continue
		}
		for _, v := range vals {
			dstHeaders.Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) checkPolicy(policy sessionPolicy, host string, port int) error {
	if !IsAllowedPort(port, p.allowedPorts) {
		reason := fmt.Sprintf("%v: port %d", ErrPortDenied, port)
		p.emitBlock(policy.skillName, host, port, reason)
		return fmt.Errorf("%w: port %d", ErrPortDenied, port)
	}
	if !MatchAllowedDomain(host, policy.allowedDomains) {
		reason := fmt.Sprintf("%v: %s", ErrDomainDenied, host)
		p.emitBlock(policy.skillName, host, port, reason)
		return fmt.Errorf("%w: %s", ErrDomainDenied, host)
	}
	return nil
}

func (p *Proxy) emitBlock(skillName, host string, port int, reason string) {
	if p.onBlock == nil {
		return
	}
	p.onBlock(BlockEvent{
		Timestamp:  time.Now().UTC(),
		SkillName:  skillName,
		TargetHost: host,
		TargetPort: port,
		Reason:     reason,
	})
}

func stripHopByHopHeaders(h http.Header) {
	if connHdr := h.Get("Connection"); connHdr != "" {
		for _, f := range strings.Split(connHdr, ",") {
			if name := strings.TrimSpace(f); name != "" {
				h.Del(name)
			}
		}
	}
	for _, key := range []string{
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Proxy-Connection",
		"Te",
		"Trailers",
		"Transfer-Encoding",
		"Upgrade",
	} {
		h.Del(key)
	}
}

func isHopByHopHeader(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"proxy-connection", "te", "trailers", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
