package app

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// loginLimiter counts failed password checks per client IP and per user name
// in a sliding window, so nobody can keep guessing passwords.
type loginLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

const (
	limitWindow  = 15 * time.Minute
	limitPerName = 8
	limitPerIP   = 30
)

func (l *loginLimiter) recent(k string, t time.Time) []time.Time {
	keep := l.hits[k][:0]
	for _, h := range l.hits[k] {
		if t.Sub(h) < limitWindow {
			keep = append(keep, h)
		}
	}
	if len(keep) == 0 {
		delete(l.hits, k)
		return nil
	}
	l.hits[k] = keep
	return keep
}

func (l *loginLimiter) blocked(ip, name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := time.Now()
	return len(l.recent("ip:"+ip, t)) >= limitPerIP || len(l.recent("u:"+strings.ToLower(name), t)) >= limitPerName
}

func (l *loginLimiter) fail(ip, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	t := time.Now()
	l.hits["ip:"+ip] = append(l.hits["ip:"+ip], t)
	l.hits["u:"+strings.ToLower(name)] = append(l.hits["u:"+strings.ToLower(name)], t)
}

// clientIP is the address the request came from. X-Forwarded-For is only
// believed from a proxy on this machine or the local network (Caddy, nginx);
// anyone else could write any address there and get a fresh allowance with
// every request. Its last entry is the one the nearest proxy saw.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if peer := net.ParseIP(host); peer != nil && (peer.IsLoopback() || peer.IsPrivate()) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
				return ip.String()
			}
		}
	}
	return host
}

func tooManyAttempts(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "900")
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed attempts, try again in 15 minutes"})
}
