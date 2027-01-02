package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jerryjuche/koder/internal/auth"
	"github.com/jerryjuche/koder/internal/config"
	"github.com/jerryjuche/koder/internal/store"
)

type contextKey string

const (
	claimsContextKey contextKey = "claims"
	reqIDContextKey  contextKey = "request_id"
)

// generateRequestID creates a short, unique request identifier for tracing.
func generateRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("req%d", time.Now().UnixNano()%100000)
	}
	return hex.EncodeToString(b)
}

// requestLoggingSkipPaths are infrastructure endpoints that produce no user
// traffic value in request logs. Platform health probes (Render/Azure) hit
// these at fixed intervals, and each hit would otherwise emit a full log line
// plus a fresh request ID / CSP nonce — noise that buries real traffic.
var requestLoggingSkipPaths = map[string]struct{}{
	"/health":  {},
	"/version": {},
}

// RequestLoggingMiddleware logs every request with method, path, status, duration, and correlation ID.
func RequestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, skip := requestLoggingSkipPaths[r.URL.Path]; skip {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		reqID := generateRequestID()
		r = r.WithContext(context.WithValue(r.Context(), reqIDContextKey, reqID))
		w.Header().Set("X-Request-ID", reqID)

		lrw := &loggingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(lrw, r)

		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", lrw.statusCode,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", reqID,
			"remote", r.Header.Get("X-Forwarded-For"),
		)
	})
}

type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func (lrw *loggingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := lrw.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	}
	return nil, nil, fmt.Errorf("websocket: response does not implement http.Hijacker")
}

// Flush implements http.Flusher so streaming responses (SSE, long-polling)
// work through the logging wrapper. Without it, the wrapper silently hides the
// underlying writer's Flush and any handler's w.(http.Flusher) assertion fails,
// degrading streaming endpoints to their buffered fallback.
func (lrw *loggingResponseWriter) Flush() {
	if flusher, ok := lrw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying ResponseWriter to http.ResponseController so
// streaming handlers can extend their write deadline through this wrapper.
func (lrw *loggingResponseWriter) Unwrap() http.ResponseWriter {
	return lrw.ResponseWriter
}

// Compile-time guard: the logging wrapper must stay a streaming-capable
// ResponseWriter. If it ever drops Flush (or another required optional
// interface), this line fails the build instead of degrading production.
var _ http.Flusher = (*loggingResponseWriter)(nil)

// RateLimiter implements a per-user sliding window rate limiter.
type RateLimiter struct {
	mu      sync.RWMutex
	limits  map[string]*userRateLimit
	maxReqs int
	window  time.Duration
	stopCh  chan struct{}
	stopped bool
}

type userRateLimit struct {
	count       int
	windowStart time.Time
}

// NewRateLimiter creates a new rate limiter allowing maxReqs requests per window duration.
func NewRateLimiter(maxReqs int, window time.Duration) *RateLimiter {
	rl := &RateLimiter{
		limits:  make(map[string]*userRateLimit),
		maxReqs: maxReqs,
		window:  window,
		stopCh:  make(chan struct{}),
	}
	// Periodic cleanup of stale entries (every 2x window duration)
	go func() {
		ticker := time.NewTicker(window * 2)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				rl.mu.Lock()
				now := time.Now()
				for k, v := range rl.limits {
					if now.Sub(v.windowStart) > rl.window*2 {
						delete(rl.limits, k)
					}
				}
				rl.mu.Unlock()
			case <-rl.stopCh:
				return
			}
		}
	}()
	return rl
}

// Stop terminates the cleanup goroutine and prevents goroutine leak on shutdown.
func (rl *RateLimiter) Stop() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if !rl.stopped {
		close(rl.stopCh)
		rl.stopped = true
	}
}

// Allow checks if a user is allowed to proceed. Returns true + 0 if allowed,
// or false + retryAfter duration if rate limited.
func (rl *RateLimiter) Allow(userID string) (bool, time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	entry, exists := rl.limits[userID]

	if !exists || now.Sub(entry.windowStart) >= rl.window {
		rl.limits[userID] = &userRateLimit{
			count:       1,
			windowStart: now,
		}
		return true, 0
	}

	entry.count++
	if entry.count <= rl.maxReqs {
		return true, 0
	}

	elapsed := now.Sub(entry.windowStart)
	retryAfter := rl.window - elapsed
	return false, retryAfter
}

// RateLimitMiddleware returns a middleware that enforces per-user rate limits
// on submission and test endpoints. Admin users are exempt.
func RateLimitMiddleware(rl *RateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := GetClaims(r.Context())
			if claims == nil {
				RespondError(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication required", nil)
				return
			}

			// Exempt admin users from rate limiting on student endpoints
			if claims.Role == "admin" {
				next.ServeHTTP(w, r)
				return
			}

			allowed, retryAfter := rl.Allow(claims.UserID)
			if !allowed {
				seconds := int(retryAfter.Seconds()) + 1
				msg := fmt.Sprintf("Too many submissions. Try again in %d seconds.", seconds)
				slog.Warn("rate_limit: denied", "user_id", claims.UserID, "retry_after_seconds", seconds)
				RespondError(w, http.StatusTooManyRequests, "RATE_LIMITED", msg, nil)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// AIRateLimitMiddleware enforces per-admin rate limits on AI assist calls.
// Unlike RateLimitMiddleware, admin users are NOT exempt — they are the target.
func AIRateLimitMiddleware(rl *RateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := GetClaims(r.Context())
			if claims == nil {
				RespondError(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication required", nil)
				return
			}

			allowed, retryAfter := rl.Allow(claims.UserID)
			if !allowed {
				seconds := int(retryAfter.Seconds()) + 1
				msg := fmt.Sprintf("AI rate limit exceeded. Try again in %d seconds.", seconds)
				slog.Warn("ai_rate_limit: denied", "user_id", claims.UserID, "retry_after_seconds", seconds)
				RespondError(w, http.StatusTooManyRequests, "AI_RATE_LIMITED", msg, nil)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// CORSMiddleware returns a middleware that applies CORS headers from config.
// Supports a single origin, comma-separated origins, or "*".
func CORSMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	origins := strings.Split(cfg.AllowedOrigin, ",")
	for i := range origins {
		origins[i] = strings.TrimSpace(origins[i])
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			allowed := origin == "" || origin == "null"

			if !allowed {
				for _, o := range origins {
					if o == "*" || o == origin {
						allowed = true
						break
					}
				}
			}

			if allowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			} else if len(origins) == 1 {
				w.Header().Set("Access-Control-Allow-Origin", origins[0])
			}

			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusOK)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AuthMiddleware validates the Authorization header or httpOnly cookie and attaches claims to the context.
func AuthMiddleware(cfg *config.Config, store store.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authorization := r.Header.Get("Authorization")

			// Fallback: read token from httpOnly cookie if no Authorization header
			if authorization == "" {
				cookie, err := r.Cookie("koder_token")
				if err == nil && cookie.Value != "" {
					authorization = "Bearer " + cookie.Value
				}
			}

			if authorization == "" {
				RespondError(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication required", nil)
				return
			}

			const bearerPrefix = "Bearer "
			if len(authorization) <= len(bearerPrefix) || authorization[:len(bearerPrefix)] != bearerPrefix {
				RespondError(w, http.StatusUnauthorized, "AUTH_REQUIRED", "Authorization header must be in Bearer format", nil)
				return
			}

			token := authorization[len(bearerPrefix):]
			claims, err := auth.VerifyToken(token, cfg.JWTSecret)
			if err != nil {
				RespondError(w, http.StatusUnauthorized, "AUTH_INVALID", "Invalid or expired token", nil)
				return
			}

			// Check if token has been revoked
			if claims.ID != "" {
				blacklisted, err := store.IsTokenBlacklisted(r.Context(), claims.ID)
				if err != nil {
					slog.Error("auth: failed to check token blacklist", "error", err)
				} else if blacklisted {
					RespondError(w, http.StatusUnauthorized, "TOKEN_REVOKED", "Token has been revoked", nil)
					return
				}
			}

			r = r.WithContext(context.WithValue(r.Context(), claimsContextKey, claims))
			next.ServeHTTP(w, r)
		})
	}
}

// OptionalAuthMiddleware validates the Authorization header or httpOnly cookie if present and attaches claims to context, but permits unauthenticated access.
func OptionalAuthMiddleware(cfg *config.Config, store store.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authorization := r.Header.Get("Authorization")
			if authorization == "" {
				cookie, err := r.Cookie("koder_token")
				if err == nil && cookie.Value != "" {
					authorization = "Bearer " + cookie.Value
				}
			}

			const bearerPrefix = "Bearer "
			if len(authorization) > len(bearerPrefix) && authorization[:len(bearerPrefix)] == bearerPrefix {
				token := authorization[len(bearerPrefix):]
				claims, err := auth.VerifyToken(token, cfg.JWTSecret)
				if err == nil && claims != nil {
					blacklisted, bErr := store.IsTokenBlacklisted(r.Context(), claims.ID)
					if bErr == nil && !blacklisted {
						ctx := context.WithValue(r.Context(), claimsContextKey, claims)
						r = r.WithContext(ctx)
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AdminOnly middleware restricts access to endpoints to users with the "admin" role.
func AdminOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := GetClaims(r.Context())
		if claims == nil || claims.Role != "admin" {
			RespondError(w, http.StatusForbidden, "FORBIDDEN", "Admin access required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// VerifiedContributorOnly restricts access to admin or verified_contributor roles.
func VerifiedContributorOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := GetClaims(r.Context())
		if claims == nil || (claims.Role != "admin" && claims.Role != "verified_contributor") {
			RespondError(w, http.StatusForbidden, "FORBIDDEN", "Verified contributor access required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// IPRateLimiter implements a per-IP sliding window rate limiter.
type IPRateLimiter struct {
	mu      sync.RWMutex
	limits  map[string]*userRateLimit
	maxReqs int
	window  time.Duration
	stopCh  chan struct{}
	stopped bool
}

// NewIPRateLimiter creates a new IP-based rate limiter allowing maxReqs per window.
func NewIPRateLimiter(maxReqs int, window time.Duration) *IPRateLimiter {
	rl := &IPRateLimiter{
		limits:  make(map[string]*userRateLimit),
		maxReqs: maxReqs,
		window:  window,
		stopCh:  make(chan struct{}),
	}
	go func() {
		ticker := time.NewTicker(window * 2)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				rl.mu.Lock()
				now := time.Now()
				for k, v := range rl.limits {
					if now.Sub(v.windowStart) > rl.window*2 {
						delete(rl.limits, k)
					}
				}
				rl.mu.Unlock()
			case <-rl.stopCh:
				return
			}
		}
	}()
	return rl
}

// Stop terminates the cleanup goroutine and prevents goroutine leak on shutdown.
func (rl *IPRateLimiter) Stop() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if !rl.stopped {
		close(rl.stopCh)
		rl.stopped = true
	}
}

// Allow checks if an IP is allowed to proceed. Returns true + 0 if allowed,
// or false + retryAfter duration if rate limited.
func (rl *IPRateLimiter) Allow(ip string) (bool, time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	entry, exists := rl.limits[ip]

	if !exists || now.Sub(entry.windowStart) >= rl.window {
		rl.limits[ip] = &userRateLimit{
			count:       1,
			windowStart: now,
		}
		return true, 0
	}

	entry.count++
	if entry.count <= rl.maxReqs {
		return true, 0
	}

	elapsed := now.Sub(entry.windowStart)
	retryAfter := rl.window - elapsed
	return false, retryAfter
}

// Middleware returns an HTTP middleware that enforces per-IP rate limits.
func (rl *IPRateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := r.Header.Get("X-Forwarded-For")
		if ip == "" {
			ip = r.Header.Get("X-Real-IP")
		}
		if ip == "" {
			ip = r.RemoteAddr
			if idx := strings.LastIndex(ip, ":"); idx != -1 {
				ip = ip[:idx]
			}
		}

		allowed, retryAfter := rl.Allow(ip)
		if !allowed {
			seconds := int(retryAfter.Seconds()) + 1
			msg := fmt.Sprintf("Too many requests. Try again in %d seconds.", seconds)
			slog.Warn("ip_rate_limit: denied", "ip", ip, "retry_after_seconds", seconds)
			RespondError(w, http.StatusTooManyRequests, "RATE_LIMITED", msg, nil)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// BodySizeLimitMiddleware restricts request body size to maxBytes.
func BodySizeLimitMiddleware(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RecoveryMiddleware catches panics in handlers and returns a 500 JSON error
// instead of crashing the goroutine.
func RecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("http: handler panic", "error", rec, "path", r.URL.Path, "method", r.Method)
				RespondError(w, http.StatusInternalServerError, "PANIC", "Internal server error", nil)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// generateCSPNonce creates a cryptographically random nonce for CSP.
func generateCSPNonce() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// SecurityHeadersMiddleware sets standard security headers on every response.
// Each response gets a unique CSP nonce exposed via X-CSP-Nonce header.
func SecurityHeadersMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nonce := generateCSPNonce()

			connectSrc := "'self' https: wss:"
			if cfg.Environment == "development" {
				connectSrc = "'self' http: https: ws: wss:"
			}

			csp := fmt.Sprintf(
				"default-src 'self'; "+
					"script-src 'self' 'nonce-%s' https://accounts.google.com https://apis.google.com https://vercel.live https://cdn.jsdelivr.net https://va.vercel-scripts.com 'unsafe-eval' 'unsafe-inline'; "+
					"style-src 'self' 'unsafe-inline' https://accounts.google.com; "+
					"style-src-elem 'self' 'unsafe-inline' https://accounts.google.com; "+
					"worker-src 'self' blob:; "+
					"img-src 'self' data: https:; "+
					"font-src 'self' data:; "+
					"connect-src %s; "+
					"object-src 'none'; "+
					"base-uri 'self'; "+
					"frame-ancestors 'none'; "+
					"frame-src https://accounts.google.com https://vercel.live; "+
					"form-action 'self';",
				nonce, connectSrc,
			)

			w.Header().Set("Content-Security-Policy", csp)
			w.Header().Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			w.Header().Set("X-CSP-Nonce", nonce)

			next.ServeHTTP(w, r)
		})
	}
}

// GetClaims extracts JWT claims from the request context.
func GetClaims(ctx context.Context) *auth.Claims {
	claims, _ := ctx.Value(claimsContextKey).(*auth.Claims)
	return claims
}
