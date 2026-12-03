package server

import (
	"net"
	"net/http"
	"net/netip"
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

func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	if len(s.cfg.TrustedProxies) == 0 {
		return host
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !isTrustedProxy(peer, s.cfg.TrustedProxies) {
		return host
	}
	// Walk all X-Forwarded-For header values as one right-to-left chain, stopping at the first
	// hop not in TrustedProxies. Fail closed to peer host on any empty or malformed entry, if all
	// hops are trusted, or if no X-Forwarded-For header was sent (never skipping past an
	// unparseable entry or falling back to forgeable X-Real-IP).
	if xffVals := r.Header.Values("X-Forwarded-For"); len(xffVals) > 0 {
		for vi := len(xffVals) - 1; vi >= 0; vi-- {
			parts := strings.Split(xffVals[vi], ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if cand == "" {
					return host
				}
				addr, err := netip.ParseAddr(cand)
				if err != nil {
					return host
				}
				addr = addr.Unmap()
				if !isTrustedProxy(addr, s.cfg.TrustedProxies) {
					return addr.String()
				}
			}
		}
	}
	return host
}

func isTrustedProxy(addr netip.Addr, nets []netip.Prefix) bool {
	addr = addr.Unmap()
	for _, p := range nets {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
