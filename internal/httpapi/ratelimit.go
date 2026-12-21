package httpapi

import (
	"net/http"
	"sync"
	"time"

	"mgl-messaging/internal/auth"
)

const (
	maxLimiterBuckets = 20000
	bucketIdleTTL     = 5 * time.Minute
)

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

type RateLimiter struct {
	rate  float64
	burst float64

	mu      sync.Mutex
	buckets map[string]*tokenBucket
	lastGC  time.Time
}

func NewRateLimiter(ratePerSec, burst float64) *RateLimiter {
	if ratePerSec <= 0 {
		ratePerSec = 10
	}
	if burst < 1 {
		burst = 20
	}
	return &RateLimiter{
		rate:    ratePerSec,
		burst:   burst,
		buckets: make(map[string]*tokenBucket),
		lastGC:  time.Now(),
	}
}

func (l *RateLimiter) Allow(key string) bool {
	if l == nil || key == "" {
		return true
	}
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) >= maxLimiterBuckets || now.Sub(l.lastGC) > bucketIdleTTL {
		cutoff := now.Add(-bucketIdleTTL)
		for k, b := range l.buckets {
			if b.lastSeen.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) >= maxLimiterBuckets {
			clear(l.buckets)
		}
		l.lastGC = now
	}

	b, ok := l.buckets[key]
	if !ok {
		l.buckets[key] = &tokenBucket{
			tokens:   l.burst - 1,
			lastSeen: now,
		}
		return true
	}

	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	b.lastSeen = now

	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}

func (s *Server) searchRateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.PrincipalFromContext(r.Context())
		if !ok || !s.searchLimiter.Allow(p.UserID.String()) {
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusTooManyRequests, "rate limit exceeded")
			return
		}
		next.ServeHTTP(w, r)
	})
}
