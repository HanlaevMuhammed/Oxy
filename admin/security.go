package admin

import (
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"oxy/db"
)

const (
	rateLimitWindow = time.Minute
	rateLimitMax    = 120 // requests per IP per window, across the whole site (web + admin)
)

// rateBucket is a fixed-window request counter for one IP.
type rateBucket struct {
	mu          sync.Mutex
	count       int
	windowStart time.Time
}

// SecurityMiddleware is meant to be applied at the top level, in front of
// both the public site/API and the admin panel (see main.go) — checks the
// ban list and enforces a basic per-IP rate limit before anything else
// runs.
func (h *Handler) SecurityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)

		banned, err := h.db.IsBanned(ip)
		if err != nil {
			log.Printf("admin: check ban list for %s: %v", ip, err)
		} else if banned {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		if h.rateLimited(ip) {
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// rateLimited reports whether ip has exceeded rateLimitMax requests in the
// current rateLimitWindow, incrementing its counter either way.
//
// h.rateBuckets grows by one entry per distinct IP ever seen and is never
// pruned — acceptable for this service's actual traffic volume (each
// bucket is a handful of bytes; even tens of thousands of distinct IPs
// over months is not a real memory concern), but worth revisiting with an
// eviction policy if that assumption ever stops holding.
func (h *Handler) rateLimited(ip string) bool {
	h.rateMu.Lock()
	b, ok := h.rateBuckets[ip]
	if !ok {
		b = &rateBucket{windowStart: time.Now()}
		h.rateBuckets[ip] = b
	}
	h.rateMu.Unlock()

	b.mu.Lock()
	defer b.mu.Unlock()

	if time.Since(b.windowStart) > rateLimitWindow {
		b.windowStart = time.Now()
		b.count = 0
	}
	b.count++
	return b.count > rateLimitMax
}

type securityPageView struct {
	CSRFToken     string
	BannedIPs     []db.BannedIP
	LoginAttempts []db.LoginAttempt
}

// securityPage handles GET /admin/security — currently banned IPs and a
// recent admin-login audit trail (see db.RecordLoginAttempt).
func (h *Handler) securityPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	banned, err := h.db.ListBannedIPs()
	if err != nil {
		log.Printf("admin: list banned ips: %v", err)
	}
	attempts, err := h.db.RecentLoginAttempts(50)
	if err != nil {
		log.Printf("admin: recent login attempts: %v", err)
	}

	renderHTML(w, h.templates, "security.html", securityPageView{
		CSRFToken:     sess.csrfToken,
		BannedIPs:     banned,
		LoginAttempts: attempts,
	})
}

// banIPHandler handles POST /admin/security/ban.
func (h *Handler) banIPHandler(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.FormValue("ip"))
	reason := strings.TrimSpace(r.FormValue("reason"))
	if net.ParseIP(ip) == nil {
		http.Error(w, "invalid ip address", http.StatusBadRequest)
		return
	}
	if err := h.db.BanIP(ip, reason); err != nil {
		log.Printf("admin: ban ip %s: %v", ip, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/security", http.StatusSeeOther)
}

// unbanIPHandler handles POST /admin/security/unban.
func (h *Handler) unbanIPHandler(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.FormValue("ip"))
	if err := h.db.UnbanIP(ip); err != nil {
		log.Printf("admin: unban ip %s: %v", ip, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/security", http.StatusSeeOther)
}
