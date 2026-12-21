package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrDomainDenied indicates a target hostname is not permitted by the skill's allowlist.
	ErrDomainDenied = errors.New("outbound domain denied by allowlist")
	// ErrPortDenied indicates a target TCP port is not allowed by the egress policy.
	ErrPortDenied = errors.New("outbound port denied by policy")
	// ErrSSRFBlocked indicates a resolved destination IP falls within a blocked private/loopback/metadata range.
	ErrSSRFBlocked = errors.New("outbound destination IP blocked by SSRF policy")

	defaultAllowedPorts = []int{80, 443}

	blockedPrefixes = []netip.Prefix{
		// IPv4 reserved, loopback, private, CGNAT, link-local / cloud metadata, multicast, broadcast.
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		// IPv6 unspecified, loopback, unique local, link-local, multicast, documentation.
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

// IPResolver resolves hostnames into IP addresses prior to SSRF validation and dialing.
type IPResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// NormalizeHost canonicalizes a hostname for allowlist comparison (lowercase, trimmed,
// without trailing dot), rejecting IP literals and control characters.
func NormalizeHost(rawHost string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(rawHost))
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return "", errors.New("empty hostname")
	}
	if strings.ContainsAny(h, " \t\r\n\x00/@:\\") {
		return "", fmt.Errorf("invalid hostname %q", rawHost)
	}
	// Reject bracketed or bare IP literals; allowlist policies only permit domain names.
	trimmedBrackets := strings.Trim(h, "[]")
	if _, err := netip.ParseAddr(trimmedBrackets); err == nil {
		return "", fmt.Errorf("raw IP literal %q is not allowed in domain allowlist mode", rawHost)
	}
	return h, nil
}

// MatchAllowedDomain checks whether host matches at least one allowed domain pattern.
//   - Exact patterns ("api.github.com") match only that exact hostname.
//   - Wildcard patterns ("*.example.com") match at least one subdomain label ("a.example.com",
//     "a.b.example.com") and NEVER match the bare apex ("example.com") or global "*".
func MatchAllowedDomain(rawHost string, allowedDomains []string) bool {
	host, err := NormalizeHost(rawHost)
	if err != nil || len(allowedDomains) == 0 {
		return false
	}

	for _, rawPattern := range allowedDomains {
		pat := strings.ToLower(strings.TrimSpace(rawPattern))
		pat = strings.TrimSuffix(pat, ".")
		if pat == "" || pat == "*" || pat == "*.*" {
			continue
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:] // ".example.com"
			if len(suffix) <= 1 || strings.Contains(suffix[1:], "*") {
				continue
			}
			// Require at least one non-empty label before the suffix.
			if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
				prefix := host[:len(host)-len(suffix)]
				if prefix != "" && !strings.HasPrefix(prefix, ".") && !strings.HasSuffix(prefix, ".") {
					return true
				}
			}
			continue
		}
		if strings.Contains(pat, "*") {
			continue
		}
		if host == pat {
			return true
		}
	}
	return false
}

// IsAllowedPort verifies port against allowedPorts (defaulting to 80 and 443).
func IsAllowedPort(port int, allowedPorts []int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	list := allowedPorts
	if len(list) == 0 {
		list = defaultAllowedPorts
	}
	return slices.Contains(list, port)
}

// IsBlockedIP reports whether ip falls into loopback, private, link-local, cloud metadata,
// CGNAT, multicast, or unspecified address ranges. IPv4-mapped IPv6 addresses are unmapped first.
func IsBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	unmapped := ip.Unmap()
	if !unmapped.IsGlobalUnicast() || unmapped.IsPrivate() || unmapped.IsLoopback() ||
		unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() ||
		unmapped.IsMulticast() || unmapped.IsUnspecified() {
		return true
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(unmapped) {
			return true
		}
	}
	return false
}

// parseHostPort splits host:port, applying defaultPort when no port is present.
func parseHostPort(hostPort string, defaultPort int) (string, int, error) {
	trimmed := strings.TrimSpace(hostPort)
	if trimmed == "" {
		return "", 0, errors.New("empty destination")
	}
	host, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		if defaultPort > 0 && !strings.Contains(trimmed, ":") {
			return trimmed, defaultPort, nil
		}
		return "", 0, fmt.Errorf("invalid host:port %q: %w", hostPort, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, port, nil
}

// safeDial resolves host via resolver, rejects if ANY returned IP is blocked (preventing
// DNS rebinding / SSRF), and dials the validated literal IP directly using dialRaw.
func safeDial(
	ctx context.Context,
	resolver IPResolver,
	dialRaw func(ctx context.Context, network, addr string) (net.Conn, error),
	host string,
	port int,
) (net.Conn, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if dialRaw == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		dialRaw = d.DialContext
	}

	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve %q: no IP addresses returned", host)
	}

	validated := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		unmapped := ip.Unmap()
		if IsBlockedIP(unmapped) {
			return nil, fmt.Errorf("%w: host %q resolved to blocked address %s", ErrSSRFBlocked, host, unmapped.String())
		}
		validated = append(validated, unmapped)
	}

	var lastErr error
	portStr := strconv.Itoa(port)
	for _, ip := range validated {
		target := net.JoinHostPort(ip.String(), portStr)
		conn, derr := dialRaw(ctx, "tcp", target)
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	return nil, lastErr
}
