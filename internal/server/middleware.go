package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const cspPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'"

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", cspPolicy)
		// Allow explicitly public LAN kiosk dashboards (/d/<slug>) to be embedded on wall displays.
		if !strings.HasPrefix(r.URL.Path, "/d/") {
			h.Set("X-Frame-Options", "SAMEORIGIN")
		}
		next.ServeHTTP(w, r)
	})
}

type loginBucket struct {
	attempts    []time.Time
	auditCount  int
	lastTouched time.Time
}

type loginRateLimiter struct {
	mu      sync.Mutex
	maxHits int
	window  time.Duration
	buckets map[string]*loginBucket
	lastGC  time.Time
}

func newLoginRateLimiter(maxHits int, window time.Duration) *loginRateLimiter {
	return &loginRateLimiter{
		maxHits: maxHits,
		window:  window,
		buckets: make(map[string]*loginBucket),
		lastGC:  time.Now(),
	}
}

// Allow checks whether ip is permitted to attempt login. Returns (allowed, shouldAuditFailure).
func (l *loginRateLimiter) Allow(ip string) (bool, bool) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastGC) > l.window {
		for k, b := range l.buckets {
			if now.Sub(b.lastTouched) > l.window*2 {
				delete(l.buckets, k)
			}
		}
		l.lastGC = now
	}

	b, ok := l.buckets[ip]
	if !ok {
		b = &loginBucket{}
		l.buckets[ip] = b
	}
	b.lastTouched = now

	kept := b.attempts[:0]
	for _, ts := range b.attempts {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.attempts = kept

	if len(b.attempts) >= l.maxHits {
		return false, false
	}
	b.attempts = append(b.attempts, now)
	b.auditCount++
	// Cap failed-login audit log writes per window so brute-force floods cannot bloat SQLite.
	shouldAudit := b.auditCount <= 5
	return true, shouldAudit
}

func (l *loginRateLimiter) Reset(ip string) {
	l.mu.Lock()
	delete(l.buckets, ip)
	l.mu.Unlock()
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}
