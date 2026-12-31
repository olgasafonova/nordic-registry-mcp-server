// Nordic Registry MCP Server - Security middleware for HTTP transport
// Provides rate limiting, CORS, bearer token auth, and trusted-proxy handling.
package main

import (
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// recoverPanic wraps a function with panic recovery and returns an error instead of crashing
func recoverPanic(logger *slog.Logger, operation string) {
	if r := recover(); r != nil {
		logger.Error("Panic recovered",
			"operation", operation,
			"panic", r,
			"stack", string(debug.Stack()))
	}
}

// isLoopbackAddr reports whether addr binds only to a loopback interface.
// An empty host (e.g. ":8080") binds to every interface and is treated as
// non-loopback. "localhost" and any loopback IP literal (127.0.0.0/8, ::1)
// count as loopback.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// No port present; treat the whole value as the host.
		host = addr
	}
	host = strings.TrimSpace(host)
	switch host {
	case "":
		return false
	case "localhost":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// =============================================================================
// Security Middleware for HTTP Transport
// =============================================================================

// RateLimiter implements a simple token bucket rate limiter per IP
type RateLimiter struct {
	mu       sync.Mutex
	clients  map[string]*clientLimiter
	rate     int
	interval time.Duration
	cleanup  time.Duration
	stopCh   chan struct{}
	stopOnce sync.Once
}

type clientLimiter struct {
	tokens    int
	lastCheck time.Time
}

// NewRateLimiter creates a rate limiter with specified rate per interval
func NewRateLimiter(rate int, interval time.Duration) *RateLimiter {
	rl := &RateLimiter{
		clients:  make(map[string]*clientLimiter),
		rate:     rate,
		interval: interval,
		cleanup:  interval * 10,
		stopCh:   make(chan struct{}),
	}
	go rl.cleanupLoop()
	return rl
}

// Close gracefully shuts down the rate limiter cleanup loop
func (rl *RateLimiter) Close() {
	rl.stopOnce.Do(func() {
		close(rl.stopCh)
	})
}

func (rl *RateLimiter) cleanupLoop() {
	ticker := time.NewTicker(rl.cleanup)
	defer ticker.Stop()

	for {
		select {
		case <-rl.stopCh:
			return
		case <-ticker.C:
			rl.mu.Lock()
			now := time.Now()
			for ip, client := range rl.clients {
				if now.Sub(client.lastCheck) > rl.cleanup {
					delete(rl.clients, ip)
				}
			}
			rl.mu.Unlock()
		}
	}
}

// Allow checks if a request from the given IP should be allowed
func (rl *RateLimiter) Allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	client, exists := rl.clients[ip]
	if !exists {
		rl.clients[ip] = &clientLimiter{
			tokens:    rl.rate - 1,
			lastCheck: now,
		}
		return true
	}

	elapsed := now.Sub(client.lastCheck)
	refill := int(elapsed/rl.interval) * rl.rate
	client.tokens = min(client.tokens+refill, rl.rate)
	client.lastCheck = now

	if client.tokens > 0 {
		client.tokens--
		return true
	}
	return false
}

// SecurityMiddleware wraps an HTTP handler with security checks
type SecurityMiddleware struct {
	handler        http.Handler
	logger         *slog.Logger
	bearerToken    string
	allowedOrigins map[string]bool
	rateLimiter    *RateLimiter
	maxBodySize    int64
	trustedProxies []*net.IPNet
}

// SecurityConfig holds configuration for the security middleware
type SecurityConfig struct {
	BearerToken    string // #nosec G117 -- config struct field, not serialized to external output
	AllowedOrigins []string
	RateLimit      int
	MaxBodySize    int64
	TrustedProxies []string
}

const (
	DefaultMaxBodySize = 2 * 1024 * 1024
	MaxAllowedBodySize = 10 * 1024 * 1024
)

// NewSecurityMiddleware creates a new security middleware
func NewSecurityMiddleware(handler http.Handler, logger *slog.Logger, config SecurityConfig) *SecurityMiddleware {
	origins := make(map[string]bool)
	for _, o := range config.AllowedOrigins {
		origins[o] = true
	}

	var rl *RateLimiter
	if config.RateLimit > 0 {
		rl = NewRateLimiter(config.RateLimit, time.Minute)
	}

	return &SecurityMiddleware{
		handler:        handler,
		logger:         logger,
		bearerToken:    config.BearerToken,
		allowedOrigins: origins,
		rateLimiter:    rl,
		maxBodySize:    clampMaxBodySize(config.MaxBodySize),
		trustedProxies: parseTrustedProxies(config.TrustedProxies, logger),
	}
}

// clampMaxBodySize normalizes a configured body-size limit into the
// [1, MaxAllowedBodySize] range, applying the default when unset.
func clampMaxBodySize(maxBody int64) int64 {
	if maxBody <= 0 {
		return DefaultMaxBodySize
	}
	if maxBody > MaxAllowedBodySize {
		return MaxAllowedBodySize
	}
	return maxBody
}

// normalizeCIDR appends a single-host mask to bare IP literals so that
// net.ParseCIDR accepts both "10.0.0.1" and "10.0.0.0/8" style entries.
func normalizeCIDR(cidr string) string {
	if strings.Contains(cidr, "/") {
		return cidr
	}
	if strings.Contains(cidr, ":") {
		return cidr + "/128"
	}
	return cidr + "/32"
}

// parseTrustedProxies converts configured CIDR strings into networks,
// skipping blanks and logging entries that fail to parse.
func parseTrustedProxies(cidrs []string, logger *slog.Logger) []*net.IPNet {
	var trustedProxies []*net.IPNet
	for _, cidr := range cidrs {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		_, ipNet, err := net.ParseCIDR(normalizeCIDR(cidr))
		if err != nil {
			logger.Warn("Invalid trusted proxy CIDR, skipping", "cidr", cidr, "error", err)
			continue
		}
		trustedProxies = append(trustedProxies, ipNet)
	}
	return trustedProxies
}

func (s *SecurityMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	clientIP := s.getClientIP(r)

	if !s.checkBodySize(w, r, clientIP) {
		return
	}
	if !s.checkRateLimit(w, r, clientIP) {
		return
	}
	origin := r.Header.Get("Origin")
	if !s.checkOrigin(w, origin, clientIP) {
		return
	}
	if !s.checkBearerToken(w, r, clientIP) {
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Cache-Control", "no-store")

	if r.Method == http.MethodOptions {
		setCORSHeaders(w, r, s.allowedOrigins)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	setCORSHeaders(w, r, s.allowedOrigins)

	s.logger.Info("HTTP request", "method", r.Method, "path", r.URL.Path, "client_ip", clientIP, "origin", origin)
	s.handler.ServeHTTP(w, r)
}

// checkBodySize rejects oversized requests and wraps the body in a
// MaxBytesReader. Returns false if the request was rejected.
func (s *SecurityMiddleware) checkBodySize(w http.ResponseWriter, r *http.Request, clientIP string) bool {
	if r.Body == nil {
		return true
	}
	if r.ContentLength > s.maxBodySize {
		s.logger.Warn("Request body too large", "client_ip", clientIP, "content_length", r.ContentLength)
		http.Error(w, fmt.Sprintf("Request body too large (max %d bytes)", s.maxBodySize), http.StatusRequestEntityTooLarge)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodySize)
	return true
}

// checkRateLimit enforces the per-IP rate limit. Returns false if the
// request was rejected.
func (s *SecurityMiddleware) checkRateLimit(w http.ResponseWriter, r *http.Request, clientIP string) bool {
	if s.rateLimiter == nil || s.rateLimiter.Allow(clientIP) {
		return true
	}
	s.logger.Warn("Rate limit exceeded", "client_ip", clientIP, "path", r.URL.Path)
	http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
	return false
}

// checkOrigin rejects requests from disallowed origins. Returns false if
// the request was rejected.
func (s *SecurityMiddleware) checkOrigin(w http.ResponseWriter, origin, clientIP string) bool {
	if origin == "" || len(s.allowedOrigins) == 0 {
		return true
	}
	if s.allowedOrigins[origin] || s.allowedOrigins["*"] {
		return true
	}
	s.logger.Warn("Origin not allowed", "origin", origin, "client_ip", clientIP)
	http.Error(w, "Origin not allowed", http.StatusForbidden)
	return false
}

// checkBearerToken enforces bearer-token auth when configured. Returns
// false if the request was rejected.
func (s *SecurityMiddleware) checkBearerToken(w http.ResponseWriter, r *http.Request, clientIP string) bool {
	if s.bearerToken == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		s.logger.Warn("Missing Bearer token", "client_ip", clientIP, "path", r.URL.Path)
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	token := strings.TrimPrefix(auth, "Bearer ")
	// ConstantTimeCompare already returns 0 when the lengths differ, so it is
	// the whole check. An explicit `len(a) != len(b) ||` guard in front of it
	// short-circuits and returns early on a length mismatch, which reintroduces
	// exactly the length-timing side channel it appears to prevent: a remote
	// prober can distinguish "wrong length" from "right length, wrong bytes" by
	// response time. The comment that used to sit here claimed the opposite,
	// which is worse than no comment, since it stops a reviewer looking twice.
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.bearerToken)) != 1 {
		s.logger.Warn("Invalid Bearer token", "client_ip", clientIP, "path", r.URL.Path)
		http.Error(w, "Invalid token", http.StatusUnauthorized)
		return false
	}
	return true
}

func setCORSHeaders(w http.ResponseWriter, r *http.Request, allowedOrigins map[string]bool) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}

	if len(allowedOrigins) > 0 {
		if allowedOrigins["*"] {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else if allowedOrigins[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
	} else {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}

	// The stateless transport has no sessions to terminate, so DELETE and
	// Mcp-Session-Id are gone. Mcp-Method and Mcp-Name are required on POST
	// from protocol revision 2026-07-28 (SEP-2243), so browser clients need
	// them allowed through preflight.
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Mcp-Protocol-Version, Mcp-Method, Mcp-Name, Mcp-Param-Org-Number")
	w.Header().Set("Access-Control-Max-Age", "86400")
}

func (s *SecurityMiddleware) getClientIP(r *http.Request) string {
	remoteIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(remoteIP); err == nil {
		remoteIP = host
	}

	if len(s.trustedProxies) == 0 || !s.isTrustedProxy(remoteIP) {
		return remoteIP
	}

	if ip := s.ipFromForwardedFor(r.Header.Get("X-Forwarded-For")); ip != "" {
		return ip
	}
	if ip := s.ipFromRealIP(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	return remoteIP
}

// ipFromForwardedFor walks an X-Forwarded-For chain right to left and
// returns the first hop that is not a trusted proxy, or "" if none.
func (s *SecurityMiddleware) ipFromForwardedFor(xff string) string {
	if xff == "" {
		return ""
	}
	ips := strings.Split(xff, ",")
	for _, ip := range slices.Backward(ips) {
		ip := strings.TrimSpace(ip)
		if ip != "" && !s.isTrustedProxy(ip) {
			return ip
		}
	}
	return ""
}

// ipFromRealIP returns the X-Real-IP value when it names a host outside
// the trusted proxy set, or "" otherwise.
func (s *SecurityMiddleware) ipFromRealIP(xri string) string {
	xri = strings.TrimSpace(xri)
	if xri != "" && !s.isTrustedProxy(xri) {
		return xri
	}
	return ""
}

func (s *SecurityMiddleware) isTrustedProxy(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, network := range s.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
