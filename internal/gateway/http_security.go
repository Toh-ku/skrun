package gateway

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// wrapHTTPSecurity enforces ADR-0006 local HTTP transport protections:
//  1. Rejects cross-origin browser requests from non-loopback Origins (HTTP 403).
//  2. Enforces optional static Bearer token authentication with constant-time compare (HTTP 401).
func wrapHTTPSecurity(next http.Handler, authToken string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			if !isAllowedOrigin(origin) {
				http.Error(w, "forbidden: non-loopback Origin is not allowed", http.StatusForbidden)
				return
			}
		}

		if authToken != "" {
			if !matchesBearerToken(r.Header.Get("Authorization"), authToken) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="skrun"`)
				http.Error(w, "unauthorized: valid Bearer token required", http.StatusUnauthorized)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func isAllowedOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

func isLoopbackAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		host = trimmed
	}
	return isLoopbackHost(host)
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.Trim(host, "[]"))
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func matchesBearerToken(authHeader, expectedToken string) bool {
	trimmed := strings.TrimSpace(authHeader)
	if len(trimmed) < len("Bearer ") {
		return false
	}
	prefix := trimmed[:len("Bearer ")]
	if !strings.EqualFold(prefix, "Bearer ") {
		return false
	}
	provided := strings.TrimSpace(trimmed[len("Bearer "):])
	if len(provided) != len(expectedToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expectedToken)) == 1
}
