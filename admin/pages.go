package admin

import (
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"oxy/db"
)

const paymentsPerPage = 50

// serverStatusView is one server's row in the dashboard's server-status
// table — see serverMetricsView (monitor.go) for the fuller version used
// on the dedicated metrics page.
type serverStatusView struct {
	Name      string
	Enabled   bool
	Metric    db.ServerMetric
	HasMetric bool
}

type dashboardView struct {
	CSRFToken    string
	TotalUsers   int
	ActiveUsers  int
	RevenueTotal int
	RevenueMonth int
	Servers      []serverStatusView
	RecentAlerts []db.Alert
}

// dashboardPage handles GET /admin — user/revenue counts, latest server
// status, and the most recent alerts. Sub-query failures are logged and
// treated as "0"/empty rather than failing the whole page — a dashboard
// with one stale stat beats a 500 for what's fundamentally a convenience
// overview, not a source of truth in itself.
func (h *Handler) dashboardPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	totalUsers, err := h.db.CountUsers()
	if err != nil {
		log.Printf("admin: count users: %v", err)
	}
	activeUsers, err := h.db.CountActiveUsers()
	if err != nil {
		log.Printf("admin: count active users: %v", err)
	}
	revenueTotal, err := h.db.SumRevenue(time.Time{})
	if err != nil {
		log.Printf("admin: sum total revenue: %v", err)
	}
	revenueMonth, err := h.db.SumRevenue(time.Now().AddDate(0, 0, -30))
	if err != nil {
		log.Printf("admin: sum monthly revenue: %v", err)
	}
	metrics, err := h.db.LatestMetrics()
	if err != nil {
		log.Printf("admin: latest metrics: %v", err)
	}
	alerts, err := h.db.ListAlerts(10)
	if err != nil {
		log.Printf("admin: list alerts: %v", err)
	}

	servers := make([]serverStatusView, 0, len(h.cfg.Servers))
	for _, s := range h.cfg.Servers {
		m, has := metrics[s.Name]
		servers = append(servers, serverStatusView{
			Name:      s.Name,
			Enabled:   s.Enabled,
			Metric:    m,
			HasMetric: has,
		})
	}

	renderHTML(w, h.templates, "dashboard.html", dashboardView{
		CSRFToken:    sess.csrfToken,
		TotalUsers:   totalUsers,
		ActiveUsers:  activeUsers,
		RevenueTotal: revenueTotal,
		RevenueMonth: revenueMonth,
		Servers:      servers,
		RecentAlerts: alerts,
	})
}

type usersPageView struct {
	CSRFToken string
	Query     string
	Users     []db.User
}

// usersPage handles GET /admin/users?q=... — search by exact Telegram ID
// or email substring (see db.SearchUsers); an empty query lists the most
// recently created accounts.
func (h *Handler) usersPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	users, err := h.db.SearchUsers(query, 50)
	if err != nil {
		log.Printf("admin: search users %q: %v", query, err)
	}

	renderHTML(w, h.templates, "users.html", usersPageView{
		CSRFToken: sess.csrfToken,
		Query:     query,
		Users:     users,
	})
}

type userDetailView struct {
	CSRFToken string
	User      *db.User
}

func (h *Handler) userDetailPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	telegramID, err := strconv.ParseInt(chi.URLParam(r, "telegramID"), 10, 64)
	if err != nil {
		http.Error(w, "bad telegram id", http.StatusBadRequest)
		return
	}

	user, err := h.db.GetByTelegramID(telegramID)
	if err != nil {
		log.Printf("admin: get user %d: %v", telegramID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		http.NotFound(w, r)
		return
	}

	renderHTML(w, h.templates, "user_detail.html", userDetailView{
		CSRFToken: sess.csrfToken,
		User:      user,
	})
}

func userDetailRedirect(w http.ResponseWriter, r *http.Request, telegramID int64) {
	http.Redirect(w, r, "/admin/users/"+strconv.FormatInt(telegramID, 10), http.StatusSeeOther)
}

// extendUser handles POST /admin/users/{telegramID}/extend — adds the
// submitted number of days, stacking onto any remaining time exactly like
// a normal paid renewal (see db.ExtendSubscription).
func (h *Handler) extendUser(w http.ResponseWriter, r *http.Request) {
	telegramID, err := strconv.ParseInt(chi.URLParam(r, "telegramID"), 10, 64)
	if err != nil {
		http.Error(w, "bad telegram id", http.StatusBadRequest)
		return
	}
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || days <= 0 {
		http.Error(w, "days must be a positive integer", http.StatusBadRequest)
		return
	}

	if err := h.db.ExtendSubscription(telegramID, days); err != nil {
		log.Printf("admin: extend subscription for %d: %v", telegramID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	userDetailRedirect(w, r, telegramID)
}

// revokeUser handles POST /admin/users/{telegramID}/revoke — ends the
// subscription immediately without touching WireGuard/VLESS peer material,
// so a later re-extension doesn't need a fresh config.
func (h *Handler) revokeUser(w http.ResponseWriter, r *http.Request) {
	telegramID, err := strconv.ParseInt(chi.URLParam(r, "telegramID"), 10, 64)
	if err != nil {
		http.Error(w, "bad telegram id", http.StatusBadRequest)
		return
	}
	if err := h.db.RevokeSubscription(telegramID); err != nil {
		log.Printf("admin: revoke subscription for %d: %v", telegramID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	userDetailRedirect(w, r, telegramID)
}

// resetUser handles POST /admin/users/{telegramID}/reset — provisions a
// fresh WireGuard peer (and VLESS UUID, if XRay is configured on this
// server) for the user, exactly like the cabinet's own "Обновить" action —
// reused rather than reimplemented, so this stays correct if that logic
// ever changes.
func (h *Handler) resetUser(w http.ResponseWriter, r *http.Request) {
	telegramID, err := strconv.ParseInt(chi.URLParam(r, "telegramID"), 10, 64)
	if err != nil {
		http.Error(w, "bad telegram id", http.StatusBadRequest)
		return
	}

	if _, err := h.wg.RotateConfig(h.db, telegramID); err != nil {
		log.Printf("admin: reset wireguard config for %d: %v", telegramID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.vless != nil {
		if err := h.vless.RotateConfig(h.db, telegramID); err != nil {
			// Logged, not fatal: the WireGuard reset above already
			// succeeded, and failing the whole request would hide that
			// from the operator.
			log.Printf("admin: reset vless config for %d: %v", telegramID, err)
		}
	}
	userDetailRedirect(w, r, telegramID)
}

type paymentsPageView struct {
	CSRFToken string
	Payments  []db.Payment
	Page      int
	PagePrev  int
	PageNext  int
	HasMore   bool
}

// paymentsPage handles GET /admin/payments?page=N. Go templates have no
// arithmetic operators, so PagePrev/PageNext are computed here rather than
// as "{{.Page - 1}}" in payments.html.
func (h *Handler) paymentsPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}

	payments, err := h.db.ListPayments(paymentsPerPage, (page-1)*paymentsPerPage)
	if err != nil {
		log.Printf("admin: list payments: %v", err)
	}

	renderHTML(w, h.templates, "payments.html", paymentsPageView{
		CSRFToken: sess.csrfToken,
		Payments:  payments,
		Page:      page,
		PagePrev:  page - 1,
		PageNext:  page + 1,
		HasMore:   len(payments) == paymentsPerPage,
	})
}

type alertsPageView struct {
	CSRFToken string
	Alerts    []db.Alert
}

// alertsPage handles GET /admin/alerts — the full alert log (server
// down/high load, security incidents), newest first.
func (h *Handler) alertsPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	alerts, err := h.db.ListAlerts(200)
	if err != nil {
		log.Printf("admin: list alerts: %v", err)
	}

	renderHTML(w, h.templates, "alerts.html", alertsPageView{
		CSRFToken: sess.csrfToken,
		Alerts:    alerts,
	})
}

type promoPageView struct {
	CSRFToken string
	Error     string
	Codes     []db.PromoCode
}

// promoPage handles GET /admin/promo — the promo code creation form plus
// every code ever created, newest first.
func (h *Handler) promoPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	codes, err := h.db.ListPromoCodes()
	if err != nil {
		log.Printf("admin: list promo codes: %v", err)
	}

	renderHTML(w, h.templates, "promo.html", promoPageView{
		CSRFToken: sess.csrfToken,
		Codes:     codes,
	})
}

// createPromoHandler handles POST /admin/promo/create. Re-renders the
// promo page with an inline error on bad input, matching how the rest of
// the admin panel reports form mistakes, rather than a bare 400 — an
// operator filling this out gets to see what they typed and fix the
// specific field, not just retype the whole thing.
func (h *Handler) createPromoHandler(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	code := strings.TrimSpace(r.FormValue("code"))
	days, daysErr := strconv.Atoi(r.FormValue("days"))
	maxUses, usesErr := strconv.Atoi(r.FormValue("max_uses"))

	var formErr string
	switch {
	case code == "":
		formErr = "код не может быть пустым"
	case daysErr != nil || days <= 0:
		formErr = "количество дней должно быть положительным числом"
	case usesErr != nil || maxUses <= 0:
		formErr = "лимит использований должен быть положительным числом"
	}

	if formErr == "" {
		if err := h.db.CreatePromoCode(code, days, maxUses); err != nil {
			log.Printf("admin: create promo code %q: %v", code, err)
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				formErr = "такой код уже существует"
			} else {
				formErr = "внутренняя ошибка"
			}
		}
	}

	if formErr != "" {
		codes, err := h.db.ListPromoCodes()
		if err != nil {
			log.Printf("admin: list promo codes: %v", err)
		}
		renderHTML(w, h.templates, "promo.html", promoPageView{
			CSRFToken: sess.csrfToken,
			Error:     formErr,
			Codes:     codes,
		})
		return
	}

	http.Redirect(w, r, "/admin/promo", http.StatusSeeOther)
}
