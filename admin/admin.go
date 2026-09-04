// Package admin serves the operator-facing dashboard at /admin: 2FA login
// (email + password, then a one-time code emailed to the admin), user
// management, payment history, server metrics/alerts, and basic IP
// ban/rate-limit security controls. Entirely separate from web.Handler,
// which serves the public site and the per-user cabinet — admin auth is
// session-cookie based, not the token-in-URL scheme the cabinet uses,
// since an admin session represents one operator, not one subscriber.
package admin

import (
	"context"
	"html/template"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"oxy/db"
	"oxy/vless"
	"oxy/wg"
)

// Config holds everything admin.Handler needs beyond the shared db/wg/vless
// managers: the operator's own credentials, SMTP settings for sending 2FA
// codes, and the set of servers to monitor (see cmd/metrics-agent).
type Config struct {
	AdminEmail        string // e.g. "admin@example.com"
	AdminPasswordHash string // bcrypt hash — see main.go's -hash-password flag to generate one; never store the plaintext password anywhere
	SMTPHost          string
	SMTPPort          string
	SMTPUser          string
	SMTPPass          string
	SMTPFrom          string

	Servers      []ServerMonitoring
	MetricsToken string // shared bearer token every metrics agent requires (see cmd/metrics-agent)
}

// ServerMonitoring is one physical server to poll every 60s (see
// monitor.go's StartMonitoring) — built by main.go from config.yaml's
// monitored_servers list.
type ServerMonitoring struct {
	Name string // display name, e.g. "Нидерланды" — also the server_metrics/alerts key, so must be unique and stable across restarts
	Host string // bare host/IP, e.g. "77.221.148.146" — used only for the ssh hint in alert messages, not for polling
	// MetricsURL is where the metrics agent's /metrics endpoint is
	// reachable, e.g. "http://77.221.148.146:9100/metrics" — "" means this
	// server is configured but not currently pollable and is skipped
	// entirely, same as Enabled: false.
	MetricsURL string
	Enabled    bool // false = configured but not polled (e.g. a broken/decommissioned location)
}

// Alerter delivers a monitoring/security alert to the operator over
// Telegram. Implemented by *bot.Bot; kept as a narrow interface here so
// this package doesn't need to import bot (mirrors web.Notifier).
type Alerter interface {
	SendAdminAlert(text string) error
}

// session is one logged-in admin session, keyed by an opaque token stored
// in the oxy_admin_session cookie.
type session struct {
	csrfToken string
	expiresAt time.Time
}

// pendingLogin is a password-verified-but-not-yet-2FA-confirmed login,
// keyed by an opaque token stored in the oxy_admin_pending cookie.
type pendingLogin struct {
	code      string
	expiresAt time.Time
	attempts  int
}

// Handler serves the admin panel. Sessions and pending-2FA logins are kept
// in memory only (not persisted to SQLite) — a restart logs the operator
// out, which is an acceptable tradeoff for a single admin, single-instance
// deployment, and simpler than reconciling session state across a restart.
type Handler struct {
	db      *db.DB
	wg      *wg.Manager
	vless   *vless.Manager
	alerter Alerter
	cfg     Config

	templates  *template.Template
	httpClient *http.Client

	mu       sync.Mutex
	sessions map[string]session
	pending  map[string]pendingLogin

	rateMu      sync.Mutex
	rateBuckets map[string]*rateBucket

	alertMu     sync.Mutex
	lastAlertAt map[string]time.Time
}

// NewHandler parses admin's HTML templates and builds a Handler. alerter
// may be nil (alerts are then just logged/recorded to the DB, never sent
// over Telegram) — matches how web.NewHandler tolerates a nil notifier.
func NewHandler(database *db.DB, wgManager *wg.Manager, vlessManager *vless.Manager, alerter Alerter, cfg Config, templatesDir string) (*Handler, error) {
	tmpl, err := template.ParseGlob(filepath.Join(templatesDir, "*.html"))
	if err != nil {
		return nil, err
	}

	return &Handler{
		db:      database,
		wg:      wgManager,
		vless:   vlessManager,
		alerter: alerter,
		cfg:     cfg,

		templates:  tmpl,
		httpClient: &http.Client{Timeout: 8 * time.Second},

		sessions: make(map[string]session),
		pending:  make(map[string]pendingLogin),

		rateBuckets: make(map[string]*rateBucket),
		lastAlertAt: make(map[string]time.Time),
	}, nil
}

// Routes returns the chi router for every /admin/* endpoint — mount it at
// "/admin" (e.g. r.Mount("/admin", adminHandler.Routes())), since every
// path here is relative to that prefix.
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/login", h.loginPage)
	r.Post("/login", h.login)
	r.Get("/verify", h.verifyPage)
	r.Post("/verify", h.verify)
	r.Post("/logout", h.logout)

	r.Group(func(r chi.Router) {
		r.Use(h.requireAuth)

		r.Get("/", h.dashboardPage)
		r.Get("/users", h.usersPage)
		r.Get("/users/{telegramID}", h.userDetailPage)
		r.Post("/users/{telegramID}/extend", h.extendUser)
		r.Post("/users/{telegramID}/revoke", h.revokeUser)
		r.Post("/users/{telegramID}/reset", h.resetUser)
		r.Get("/payments", h.paymentsPage)
		r.Get("/metrics", h.metricsPage)
		r.Get("/alerts", h.alertsPage)
		r.Get("/security", h.securityPage)
		r.Post("/security/ban", h.banIPHandler)
		r.Post("/security/unban", h.unbanIPHandler)
		r.Get("/promo", h.promoPage)
		r.Post("/promo/create", h.createPromoHandler)
	})

	return r
}

// clientIP returns the caller's real IP: X-Forwarded-For/X-Real-IP if (and
// only if) the immediate connection is from localhost — i.e. nginx
// reverse-proxying on the same box, per this project's standard deploy —
// otherwise the direct connection's own address. Trusting those headers
// unconditionally would let any client spoof its IP to dodge bans/rate
// limits.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if host == "127.0.0.1" || host == "::1" {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if first := strings.SplitN(xff, ",", 2)[0]; first != "" {
				return strings.TrimSpace(first)
			}
		}
		if xrip := r.Header.Get("X-Real-IP"); xrip != "" {
			return xrip
		}
	}
	return host
}

func renderHTML(w http.ResponseWriter, tmpl *template.Template, name string, data interface{}) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("admin: render %s: %v", name, err)
	}
}

type sessionCtxKey struct{}

func sessionFromContext(r *http.Request) session {
	sess, _ := r.Context().Value(sessionCtxKey{}).(session)
	return sess
}

func withSession(r *http.Request, sess session) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessionCtxKey{}, sess))
}

// raiseAlert records an alert permanently (regardless of whether the
// Telegram delivery below succeeds) and, if an Alerter is configured,
// notifies the operator immediately — for events that should always fire
// (security incidents), unlike raiseAlertWithCooldown below.
func (h *Handler) raiseAlert(severity, message string) {
	if err := h.db.RecordAlert(severity, message); err != nil {
		log.Printf("admin: record alert: %v", err)
	}
	if h.alerter == nil {
		return
	}
	if err := h.alerter.SendAdminAlert("[" + strings.ToUpper(severity) + "] " + message); err != nil {
		log.Printf("admin: send alert via telegram: %v", err)
	}
}

// raiseAlertWithCooldown is raiseAlert, but suppressed if the same key
// already fired within cooldown — used by the monitoring goroutine so an
// ongoing outage doesn't re-page the operator every 60s for as long as it
// lasts.
func (h *Handler) raiseAlertWithCooldown(key, severity, message string, cooldown time.Duration) {
	h.alertMu.Lock()
	last, seen := h.lastAlertAt[key]
	if seen && time.Since(last) < cooldown {
		h.alertMu.Unlock()
		return
	}
	h.lastAlertAt[key] = time.Now()
	h.alertMu.Unlock()

	h.raiseAlert(severity, message)
}
