package antiabuse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"voxhold-backend/internal/httpapi"
	"voxhold-backend/internal/telemetry"
)

type clientIPContextKey struct{}

type limiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

type limiterStore struct {
	mu          sync.Mutex
	entries     map[string]*limiterEntry
	ttl         time.Duration
	maxEntries  int
	operations  uint64
	lastCleanup time.Time
}

type failureEntry struct {
	failures     int
	blockedUntil time.Time
	lastSeen     time.Time
}

type Guard struct {
	config        Config
	limiters      limiterStore
	tokenLimiters limiterStore

	failuresMu sync.Mutex
	failures   map[string]failureEntry

	connectionsMu   sync.Mutex
	connectionsIP   map[string]int
	connectionsUser map[int64]int
}

func New(config Config) *Guard {
	return &Guard{
		config: config,
		limiters: limiterStore{
			entries:    make(map[string]*limiterEntry),
			ttl:        config.EntryTTL,
			maxEntries: config.MaxRateEntries,
		},
		tokenLimiters: limiterStore{
			entries:    make(map[string]*limiterEntry),
			ttl:        config.EntryTTL,
			maxEntries: config.MaxRateEntries,
		},
		failures:        make(map[string]failureEntry),
		connectionsIP:   make(map[string]int),
		connectionsUser: make(map[int64]int),
	}
}

func (g *Guard) ProtectHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clientIP := g.resolveClientIP(r)
		rateIP := g.rateKey(clientIP)
		r = r.WithContext(context.WithValue(
			r.Context(),
			clientIPContextKey{},
			clientIP,
		))

		// SDP/ICE bursts are media signaling, rather than message writes. Keep a
		// separate bounded IP bucket so joining a group call cannot exhaust the
		// ordinary API budget. The route still performs normal authentication
		// and validates both current call memberships and session identifiers.
		if conversationCallSignal(r) {
			if !g.limiters.allow("http:call-signal:"+rateIP, rate.Limit(g.config.CallSignalsPerSecond), g.config.CallSignalBurst) {
				writeRateLimitError(w, time.Second)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// Authenticated clients are limited per session token in an isolated store
		// so fake tokens cannot evict IP buckets or alter the unauthenticated IP budget.
		ipKey := "http:ip:anon:" + rateIP
		ipMultiplier := 1
		if tokenKey := bearerKey(r); tokenKey != "" {
			ipKey = "http:ip:auth:" + rateIP
			ipMultiplier = max(1, g.config.IPMultiplier)
			if !g.tokenLimiters.allow("http:token:"+tokenKey, rate.Limit(g.config.HTTPRequestsPerSecond), g.config.HTTPBurst) {
				writeRateLimitError(w, time.Second)
				return
			}
		}
		if !g.limiters.allow(
			ipKey,
			rate.Limit(g.config.HTTPRequestsPerSecond*ipMultiplier),
			g.config.HTTPBurst*ipMultiplier,
		) {
			writeRateLimitError(w, time.Second)
			return
		}

		if r.Method != http.MethodGet &&
			r.Method != http.MethodHead &&
			r.Method != http.MethodOptions &&
			!g.limiters.allow(
				"http:write:"+rateIP,
				rate.Limit(g.config.HTTPWritesPerSecond),
				g.config.HTTPWriteBurst,
			) {

			writeRateLimitError(w, time.Second)
			return
		}

		switch {
		// Password checks outside login (change, account deletion) share the
		// same budget so a stolen token cannot brute-force the password.
		case (r.Method == http.MethodPut && r.URL.Path == "/api/v1/me/password") ||
			(r.Method == http.MethodDelete && r.URL.Path == "/api/v1/account") ||
			(r.Method == http.MethodPost &&
				(r.URL.Path == "/api/v1/auth/login" ||
					r.URL.Path == "/api/v1/auth/register" ||
					r.URL.Path == "/api/v1/auth/refresh")):

			if !g.limiters.allow(
				"http:auth:"+rateIP,
				rate.Limit(float64(g.config.AuthRequestsPerMinute)/60),
				g.config.AuthBurst,
			) {
				writeRateLimitError(w, 6*time.Second)
				return
			}

		case r.Method == http.MethodPost &&
			r.URL.Path == "/api/v1/invite-links/resolve":

			if !g.limiters.allow(
				"http:invite:"+rateIP,
				rate.Limit(float64(g.config.InviteRequestsPerMinute)/60),
				g.config.InviteBurst,
			) {
				writeRateLimitError(w, 3*time.Second)
				return
			}

		case r.Method == http.MethodGet &&
			r.URL.Path == "/api/v1/ws":

			if !g.limiters.allow(
				"http:ws:"+rateIP,
				rate.Limit(float64(g.config.WebSocketConnectsPerMinute)/60),
				g.config.WebSocketConnectBurst,
			) {
				writeRateLimitError(w, 6*time.Second)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func conversationCallSignal(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/conversations/")
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(rest, "/call/signal")
	if !ok {
		return false
	}
	number, err := strconv.ParseInt(id, 10, 64)
	return err == nil && number > 0
}

func (g *Guard) AllowLogin(
	r *http.Request,
	username string,
) (bool, time.Duration) {
	now := time.Now()
	keys := g.loginFailureKeys(r, username)

	g.failuresMu.Lock()
	defer g.failuresMu.Unlock()

	g.cleanupFailuresLocked(now)

	for _, key := range keys {
		entry, ok := g.failures[key]
		if ok && now.Sub(entry.lastSeen) >= g.config.EntryTTL && !now.Before(entry.blockedUntil) {
			delete(g.failures, key)
			continue
		}
		if !ok || !now.Before(entry.blockedUntil) {
			continue
		}

		return false, time.Until(entry.blockedUntil)
	}

	return true, 0
}

func (g *Guard) RecordLoginFailure(
	r *http.Request,
	username string,
) {
	now := time.Now()

	g.failuresMu.Lock()
	defer g.failuresMu.Unlock()

	g.cleanupFailuresLocked(now)
	for _, key := range g.loginFailureKeys(r, username) {
		entry, exists := g.failures[key]
		if exists && now.Sub(entry.lastSeen) >= g.config.EntryTTL && !now.Before(entry.blockedUntil) {
			entry = failureEntry{}
		}
		if !exists && len(g.failures) >= g.config.MaxRateEntries {
			g.evictFailureLocked(now)
		}
		entry.failures++
		entry.lastSeen = now
		if entry.failures >= g.config.LoginMaxFailures {
			entry.blockedUntil = now.Add(g.config.LoginBlockDuration)
		}
		g.failures[key] = entry
	}
}

func (g *Guard) RecordLoginSuccess(
	r *http.Request,
	username string,
) {
	g.failuresMu.Lock()
	defer g.failuresMu.Unlock()

	for _, key := range g.loginFailureKeys(r, username) {
		delete(g.failures, key)
	}
}

func (g *Guard) AcquireWebSocketIP(
	r *http.Request,
) (func(), bool) {
	clientIP := g.rateKey(ClientIP(r))

	g.connectionsMu.Lock()
	defer g.connectionsMu.Unlock()

	if g.connectionsIP[clientIP] >= g.config.WebSocketMaxPerIP {
		return func() {}, false
	}

	g.connectionsIP[clientIP]++

	return sync.OnceFunc(func() {
		g.connectionsMu.Lock()
		defer g.connectionsMu.Unlock()

		g.connectionsIP[clientIP]--
		if g.connectionsIP[clientIP] == 0 {
			delete(g.connectionsIP, clientIP)
		}
	}), true
}

func (g *Guard) AcquireWebSocketUser(
	userID int64,
) (func(), bool) {
	g.connectionsMu.Lock()
	defer g.connectionsMu.Unlock()

	if g.connectionsUser[userID] >= g.config.WebSocketMaxPerUser {
		return func() {}, false
	}

	g.connectionsUser[userID]++

	return sync.OnceFunc(func() {
		g.connectionsMu.Lock()
		defer g.connectionsMu.Unlock()

		g.connectionsUser[userID]--
		if g.connectionsUser[userID] == 0 {
			delete(g.connectionsUser, userID)
		}
	}), true
}

func (g *Guard) NewWebSocketEventLimiter() func() bool {
	limiter := rate.NewLimiter(
		rate.Limit(g.config.WebSocketEventsPerSecond),
		g.config.WebSocketEventBurst,
	)

	return limiter.Allow
}

func ClientIP(r *http.Request) string {
	if value, ok := r.Context().Value(clientIPContextKey{}).(string); ok &&
		value != "" {

		return value
	}

	return remoteIP(r.RemoteAddr)
}

func (g *Guard) resolveClientIP(r *http.Request) string {
	if g.config.TrustProxyHeaders {
		if value := normalizeIP(r.Header.Get("X-Real-IP")); value != "" {
			return value
		}
	}

	return remoteIP(r.RemoteAddr)
}

func remoteIP(remoteAddress string) string {
	host, _, err := net.SplitHostPort(remoteAddress)
	if err == nil {
		if value := normalizeIP(host); value != "" {
			return value
		}
	}

	if value := normalizeIP(remoteAddress); value != "" {
		return value
	}

	return "unknown"
}

func normalizeIP(value string) string {
	address, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil {
		return ""
	}

	return address.Unmap().String()
}

func (g *Guard) loginFailureKeys(
	r *http.Request,
	username string,
) []string {
	digest := sha256.Sum256([]byte(strings.ToLower(
		strings.TrimSpace(username),
	)))
	identity := hex.EncodeToString(digest[:])
	clientIP := g.rateKey(ClientIP(r))

	return []string{
		"login:ip:" + clientIP,
		"login:pair:" + clientIP + ":" + identity,
	}
}

func (g *Guard) cleanupFailuresLocked(now time.Time) {
	if len(g.failures) < g.config.MaxRateEntries {
		return
	}

	for key, entry := range g.failures {
		if now.Sub(entry.lastSeen) >= g.config.EntryTTL &&
			!now.Before(entry.blockedUntil) {

			delete(g.failures, key)
		}
	}
}

func (s *limiterStore) allow(
	key string,
	requestsPerSecond rate.Limit,
	burst int,
) bool {
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.operations++
	if (s.operations%256 == 0 || len(s.entries) >= s.maxEntries) &&
		(s.lastCleanup.IsZero() || now.Sub(s.lastCleanup) >= time.Minute) {
		s.cleanupLocked(now)
		s.lastCleanup = now
	}

	entry, ok := s.entries[key]
	if !ok {
		if len(s.entries) >= s.maxEntries {
			s.evictOldestLocked()
		}

		entry = &limiterEntry{
			limiter: rate.NewLimiter(requestsPerSecond, burst),
		}
		s.entries[key] = entry
	}

	entry.lastSeen = now
	return entry.limiter.AllowN(now, 1)
}

func (s *limiterStore) cleanupLocked(now time.Time) {
	for key, entry := range s.entries {
		if now.Sub(entry.lastSeen) >= s.ttl {
			delete(s.entries, key)
		}
	}
}

func writeRateLimitError(
	w http.ResponseWriter,
	retryAfter time.Duration,
) {
	seconds := max(1, int(retryAfter.Round(time.Second)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	httpapi.WriteError(
		w,
		http.StatusTooManyRequests,
		"too many requests; try again later",
	)
}

// rateKey groups IPv6 clients by prefix so rotating addresses inside one
// subscriber allocation does not yield fresh rate-limit buckets.
func (g *Guard) rateKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Is4() {
		return ip
	}
	bits := g.config.IPv6PrefixBits
	if bits < 32 || bits > 128 {
		bits = 64
	}
	prefix, err := addr.Prefix(bits)
	if err != nil {
		return ip
	}
	return prefix.String()
}

const evictionSample = 16

// evictOldestLocked drops the least recently seen of a few random entries so a
// full table keeps admitting new clients in O(1).
func (s *limiterStore) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	seen := 0
	for key, entry := range s.entries {
		if seen == 0 || entry.lastSeen.Before(oldest) {
			oldestKey, oldest = key, entry.lastSeen
		}
		if seen++; seen >= evictionSample {
			break
		}
	}
	if seen > 0 {
		delete(s.entries, oldestKey)
		telemetry.Observe(telemetry.RateEvict, 0, false)
	}
}

// evictFailureLocked prefers entries whose block already expired; entries that
// are still blocking are evicted last.
func (g *Guard) evictFailureLocked(now time.Time) {
	var victim string
	var victimSeen time.Time
	victimBlocked, seen := true, 0
	for key, entry := range g.failures {
		blocked := now.Before(entry.blockedUntil)
		better := seen == 0 ||
			(victimBlocked && !blocked) ||
			(blocked == victimBlocked && entry.lastSeen.Before(victimSeen))
		if better {
			victim, victimSeen, victimBlocked = key, entry.lastSeen, blocked
		}
		if seen++; seen >= evictionSample {
			break
		}
	}
	if seen > 0 {
		delete(g.failures, victim)
		telemetry.Observe(telemetry.RateEvict, 0, false)
	}
}

// bearerKey derives a bucket key from the Authorization token without
// validating it; random fake tokens only create buckets bounded by the table.
func bearerKey(r *http.Request) string {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	digest := sha256.Sum256([]byte(parts[1]))
	return hex.EncodeToString(digest[:])[:32]
}
