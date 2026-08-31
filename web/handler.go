package web

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"oxy/db"
	"oxy/payment"
	"oxy/vless"
	"oxy/wg"
)

// Config holds the SBP requisites, CryptoBot/Platega credentials and bot
// username needed to serve the personal cabinet and process payments.
type Config struct {
	Domain            string
	SBPPhone          string
	SBPBank           string
	SBPName           string
	CryptoBotToken    string
	PlategaMerchantID string
	PlategaSecret     string
	BotUsername       string
}

// Notifier sends payment-confirmation messages to users over Telegram.
// Implemented by *bot.Bot; kept as a narrow interface here so the web
// package doesn't need to import the bot package.
type Notifier interface {
	SendActivationNotification(userID int64, amount, months int, ref string, expiresAt time.Time) error

	// OfferAutoRenew is sent right after a one-time Platega payment
	// confirms, asking the user whether they'd like to switch to Platega
	// recurring billing for future renewals.
	OfferAutoRenew(userID int64, months int) error

	// NotifyReferralBonus tells telegramID (a referrer) that days days were
	// just credited to their subscription — see
	// db.CreditReferralForPayment, called from afterPaymentActivation.
	NotifyReferralBonus(telegramID int64, days int) error

	// NotifyReferredBonus tells userID (a referred user) that their own
	// welcome bonus days were just credited on their first payment — see
	// db.CreditReferralForPayment, called from afterPaymentActivation.
	NotifyReferredBonus(userID int64, days int) error
}

// subscriptionChargeCooldown guards against double-crediting a recurring
// Platega subscription charge if its webhook delivery gets retried.
// Platega's recurring-charge webhooks appear to reuse the subscription's
// own ID on every delivery (see handlePlategaSubscriptionCharge), so unlike
// one-time payments there's no distinct per-charge ID to dedupe on — real
// billing cycles are months apart, so treating anything within this window
// as a duplicate delivery rather than a new charge is safe.
const subscriptionChargeCooldown = 1 * time.Hour

// Handler serves the personal-cabinet web UI and its supporting API.
type Handler struct {
	db        *db.DB
	wg        *wg.Manager
	vless     *vless.Manager
	cfg       Config
	notifier  Notifier
	templates *template.Template
	cryptoBot *payment.CryptoBotAPI
	platega   *payment.PlategaAPI
	payLog    *log.Logger

	processedMu       sync.Mutex
	processedInvoices map[int]bool
}

// NewHandler parses the HTML templates found in templatesDir and builds a
// Handler ready to be mounted on a router. notifier may be nil (e.g. in
// tests) — payment activation still succeeds, it just skips sending the
// Telegram confirmation. vlessManager may also be nil (VLESS/XRay not
// configured on this server, e.g. xray_enabled: false) — /api/vless then
// answers 503 instead of panicking.
func NewHandler(database *db.DB, wgManager *wg.Manager, vlessManager *vless.Manager, notifier Notifier, cfg Config, templatesDir string) (*Handler, error) {
	tmpl, err := template.ParseGlob(filepath.Join(templatesDir, "*.html"))
	if err != nil {
		return nil, err
	}

	payLog, err := openPaymentLogger("payments.log")
	if err != nil {
		return nil, err
	}

	return &Handler{
		db:                database,
		wg:                wgManager,
		vless:             vlessManager,
		cfg:               cfg,
		notifier:          notifier,
		templates:         tmpl,
		cryptoBot:         payment.NewCryptoBotAPI(cfg.CryptoBotToken),
		platega:           payment.NewPlategaAPI(cfg.PlategaMerchantID, cfg.PlategaSecret),
		payLog:            payLog,
		processedInvoices: make(map[int]bool),
	}, nil
}

func openPaymentLogger(path string) (*log.Logger, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("open payments log: %w", err)
	}
	return log.New(f, "", 0), nil
}

// logPayment appends a line to payments.log, e.g.:
// [2026-07-10 19:00:00] user=123456789 amount=79 months=1 ref=REF#226937931 status=success
func (h *Handler) logPayment(userID int64, amount, months int, ref, status string) {
	h.payLog.Printf("[%s] user=%d amount=%d months=%d ref=%s status=%s",
		time.Now().Format("2006-01-02 15:04:05"), userID, amount, months, ref, status)
}

// notifyActivation sends the user a Telegram confirmation that their
// payment was received and the subscription is active. Failures (no
// notifier configured, user blocked the bot, etc.) are logged and
// otherwise ignored — a failed notification must never undo or block a
// successful activation.
func (h *Handler) notifyActivation(userID int64, amount, months int, ref string) {
	if h.notifier == nil {
		return
	}
	user, err := h.db.GetByTelegramID(userID)
	if err != nil || user == nil {
		log.Printf("web: load user for activation notification %d: %v", userID, err)
		return
	}
	if err := h.notifier.SendActivationNotification(userID, amount, months, ref, user.ExpiresAt); err != nil {
		log.Printf("web: send activation notification to %d: %v", userID, err)
	}
}

// afterPaymentActivation runs everything that happens once a payment has
// just been credited to userID's subscription — logging, the one-time
// referral payment bonus, and the Telegram activation notification. Called
// from every payment-success path (manual SBP check, CryptoBot webhook,
// Platega webhook, Platega recurring charge) right after
// payment.ActivateSubscription succeeds, so a first payment is credited
// regardless of which rail it came in on. Referral credit runs before the
// activation notification so a referred user's own bonus days are already
// reflected in the expiry date that notification reports.
func (h *Handler) afterPaymentActivation(userID int64, amount, months int, ref string) {
	h.logPayment(userID, amount, months, ref, "success")

	referrerID, credited, err := h.db.CreditReferralForPayment(userID)
	if err != nil {
		log.Printf("web: credit referral for payment by %d: %v", userID, err)
	} else if credited && h.notifier != nil {
		if err := h.notifier.NotifyReferralBonus(referrerID, db.ReferralReferrerBonusDays); err != nil {
			log.Printf("web: notify referral bonus to %d: %v", referrerID, err)
		}
		if err := h.notifier.NotifyReferredBonus(userID, db.ReferralUserBonusDays); err != nil {
			log.Printf("web: notify referred bonus to %d: %v", userID, err)
		}
	}

	h.notifyActivation(userID, amount, months, ref)
}

// Routes returns the chi router with every endpoint mounted.
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()

	r.Route("/lk/{token}", func(r chi.Router) {
		r.Get("/", h.landing)
		r.Get("/tariffs", h.tariffsPage)
		r.Get("/cart", h.cartPage)
		r.Get("/config", h.configPage)
	})

	r.Get("/privacy", h.privacyPage)
	r.Get("/instruction", h.instructionPage)
	r.Get("/referral", h.referralPage)

	r.Post("/api/rotate", h.rotate)
	r.Get("/api/config", h.apiConfig)
	r.Get("/api/vless", h.vlessConfig)
	r.Get("/api/config/raw", h.rawConfig)
	r.Get("/api/sub", h.subscription)
	r.Get("/api/clash", h.clashSub)
	r.Get("/api/happ", h.happConfig)
	r.Get("/api/happc", h.happCrypto)
	r.Get("/api/create-invoice", h.createInvoice)
	r.Post("/api/autorenew", h.autoRenew)
	r.Post("/api/check-payment", h.checkPayment)
	r.Post("/api/crypto-webhook", h.cryptoWebhook)
	r.Post("/api/create-platega-payment", h.createPlategaPayment)
	r.Post("/api/platega-webhook", h.plategaWebhook)
	r.Post("/api/cancel-subscription", h.cancelSubscription)

	return r
}

// noCache marks a response as never to be cached by the browser — the
// personal cabinet always reflects live subscription/config state.
func noCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

func renderHTML(w http.ResponseWriter, tmpl *template.Template, name string, data interface{}) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	noCache(w)
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("web: render %s: %v", name, err)
	}
}

type dashboardView struct {
	Token       string
	ClientIP    string
	DaysLeft    int
	ExpiresAt   string
	AutoRenew   bool
	BotUsername string
}

type expiredView struct {
	Token       string
	BotUsername string
}

type linkExpiredView struct {
	BotUsername string
}

type tariffView struct {
	Months       int
	Price        int
	PerMonth     int
	ShowPerMonth bool
}

type tariffsPageView struct {
	Token   string
	Tariffs []tariffView
}

type cartPageView struct {
	Token        string
	PricesJSON   template.JS
	HasActiveSub bool
}

type configPageView struct {
	Token  string
	SubURL string
}

func tariffs() []tariffView {
	return []tariffView{
		{Months: 1, Price: payment.Price1Month},
		{Months: 3, Price: payment.Price3Month, PerMonth: payment.PerMonthPrice(3), ShowPerMonth: true},
		{Months: 6, Price: payment.Price6Month, PerMonth: payment.PerMonthPrice(6), ShowPerMonth: true},
		{Months: 12, Price: payment.Price12Month, PerMonth: payment.PerMonthPrice(12), ShowPerMonth: true},
	}
}

// resolveToken looks up the user for token and checks it's still within its
// 24h validity window (see db.User.TokenValid). A nil, nil result covers
// both "no such token" and "expired token" — callers must not distinguish
// the two in their response, so a guessed token can't be used to probe
// which tokens ever existed.
func (h *Handler) resolveToken(token string) (*db.User, error) {
	user, err := h.db.GetByToken(token)
	if err != nil {
		return nil, err
	}
	if user == nil || !user.TokenValid() {
		return nil, nil
	}
	return user, nil
}

// resolveSubscriptionToken looks up the user for token without requiring
// TokenValid()'s 24h freshness window (unlike resolveToken) — used by the
// VPN-client-facing subscription endpoints (subscription, clashSub), which
// are meant to be pasted into a client once and keep working for the life
// of the subscription: the client re-polls that exact URL on its own
// schedule and has no way to learn a freshly rotated token, so gating it on
// "was this token minted in the last 24h" would eventually 401 every
// installed client regardless of whether the subscription itself is still
// active. Callers must still check IsActive() themselves — this only
// removes the freshness gate, not the "does this account have anything
// active" one.
func (h *Handler) resolveSubscriptionToken(token string) (*db.User, error) {
	if token == "" {
		return nil, nil
	}
	return h.db.GetByToken(token)
}

func (h *Handler) renderLinkExpired(w http.ResponseWriter) {
	renderHTML(w, h.templates, "link_expired.html", linkExpiredView{BotUsername: h.cfg.BotUsername})
}

func writeTokenExpired(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, map[string]string{"status": "error", "message": "token expired"})
}

// landing serves /lk/{token}: the subscription overview hub. Active
// subscribers see dashboard.html, everyone else sees expired.html. If the
// subscription is active and no WireGuard config exists yet, one is
// provisioned here so it's ready before the user ever opens the config
// page — an existing config is never regenerated.
func (h *Handler) landing(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		h.renderLinkExpired(w)
		return
	}

	if err := h.db.MarkTokenUsed(user.TelegramID); err != nil {
		log.Printf("web: mark token used: %v", err)
	}

	if !user.IsActive() {
		renderHTML(w, h.templates, "expired.html", expiredView{
			Token:       token,
			BotUsername: h.cfg.BotUsername,
		})
		return
	}

	if user.Config == "" {
		if _, err := h.wg.RotateConfig(h.db, user.TelegramID); err != nil {
			log.Printf("web: provision initial config: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		user, err = h.db.GetByToken(token)
		if err != nil || user == nil {
			log.Printf("web: reload user after provisioning: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	renderHTML(w, h.templates, "dashboard.html", dashboardView{
		Token:       user.Token,
		ClientIP:    user.ClientIP,
		DaysLeft:    user.DaysLeft(),
		ExpiresAt:   user.ExpiresAt.Format("02.01.2006"),
		AutoRenew:   user.AutoRenew,
		BotUsername: h.cfg.BotUsername,
	})
}

// tariffsPage serves /lk/{token}/tariffs — the tariff picker. Reachable
// regardless of current subscription state, since an active subscriber can
// also buy more time (it stacks onto their remaining days).
func (h *Handler) tariffsPage(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		h.renderLinkExpired(w)
		return
	}

	renderHTML(w, h.templates, "tariffs.html", tariffsPageView{
		Token:   token,
		Tariffs: tariffs(),
	})
}

// cartPage serves /lk/{token}/cart. The selected tariff itself lives in the
// browser's localStorage (set by the tariffs page) — this handler only
// supplies the token, the price table (so the page can render the order
// summary without another round-trip) and whether the user already has an
// active subscription (to show the "stacks onto your current time" note).
func (h *Handler) cartPage(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		h.renderLinkExpired(w)
		return
	}

	pricesJSON, err := json.Marshal(payment.Prices)
	if err != nil {
		log.Printf("web: marshal prices: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	renderHTML(w, h.templates, "cart.html", cartPageView{
		Token:        token,
		PricesJSON:   template.JS(pricesJSON),
		HasActiveSub: user.IsActive(),
	})
}

// configPage serves /lk/{token}/config. The WireGuard config itself is not
// server-rendered here — the page fetches it from GET /api/config on load
// and after a refresh, so both the initial view and the "Refresh" action
// share one code path.
func (h *Handler) configPage(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		h.renderLinkExpired(w)
		return
	}
	if !user.IsActive() {
		http.Redirect(w, r, "/lk/"+token, http.StatusSeeOther)
		return
	}

	renderHTML(w, h.templates, "config.html", configPageView{
		Token:  token,
		SubURL: h.cfg.Domain + "/api/sub?token=" + token,
	})
}

// privacyPage serves /privacy — a static page, not tied to any user token.
func (h *Handler) privacyPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, h.templates, "privacy.html", nil)
}

type instructionView struct {
	BotUsername string
}

func (h *Handler) instructionPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, h.templates, "instruction.html", instructionView{BotUsername: h.cfg.BotUsername})
}

type referralView struct {
	BotUsername string
}

// referralPage serves /referral — the terms of the referral program, linked
// from the bot's "Условия" button (see bot.handleReferral). A static page,
// not tied to any user token: it explains the program in general, it
// doesn't show a specific user's own link or earned days (that's what
// /referral in the bot itself, and its "Моя ссылка" button, are for).
func (h *Handler) referralPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, h.templates, "referral.html", referralView{BotUsername: h.cfg.BotUsername})
}

// rotate handles POST /api/rotate: it removes the caller's current
// WireGuard peer and provisions a fresh one, rolling back to the previous
// peer on any failure (see wg.Manager.RotateConfig).
func (h *Handler) rotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Token == "" {
		body.Token = r.URL.Query().Get("token")
	}
	if body.Token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "token required"})
		return
	}

	user, err := h.resolveToken(body.Token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}
	if !user.IsActive() {
		writeJSON(w, http.StatusForbidden, map[string]string{"status": "error", "message": "subscription not active"})
		return
	}

	config, err := h.wg.RotateConfig(h.db, user.TelegramID)
	if err != nil {
		log.Printf("web: rotate config: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "config": config})
}

// apiConfig handles GET /api/config?token=X. It returns the user's existing
// WireGuard config, provisioning one first only if none exists yet — an
// existing config is never regenerated by a plain read.
func (h *Handler) apiConfig(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}
	if !user.IsActive() {
		writeJSON(w, http.StatusForbidden, map[string]string{"status": "error", "message": "subscription not active"})
		return
	}

	config := user.Config
	if config == "" {
		config, err = h.wg.RotateConfig(h.db, user.TelegramID)
		if err != nil {
			log.Printf("web: provision config: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "config": config})
}

// vlessConfig handles GET /api/vless?token=X. Same authentication as
// apiConfig; returns one VLESS link (provisioning every configured
// location via vless.Manager.RotateConfig on first request, same as
// subscription) — a separate, harder-to-fingerprint transport alongside
// WireGuard, not a replacement for it.
//
// This JSON envelope only ever had room for one "config" string, and
// nothing here changes that shape (unknown what frontend code consumes
// it) — it returns whichever location sorts first in cfg.Exits (see
// exitLocations in main.go: alphabetical by slug) as a single
// representative link. For all locations, use subscription (/api/sub)
// instead, which was built for exactly that.
//
// Answers 503 if VLESS/XRay isn't configured on this server at all
// (h.vless is nil, e.g. xray_enabled: false).
func (h *Handler) vlessConfig(w http.ResponseWriter, r *http.Request) {
	if h.vless == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "error", "message": "vless not available"})
		return
	}

	token := r.URL.Query().Get("token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}
	if !user.IsActive() {
		writeJSON(w, http.StatusForbidden, map[string]string{"status": "error", "message": "subscription not active"})
		return
	}

	links, err := h.vlessLinks(user.TelegramID)
	if err != nil {
		log.Printf("web: provision vless config: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	config := ""
	if len(links) > 0 {
		config = links[0]
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "config": config})
}

// vlessLinks returns every configured location's vless:// link for
// telegramID, provisioning all of them via RotateConfig first if they
// haven't been provisioned yet. Shared by vlessConfig and subscription —
// the two HTTP handlers that both need "give me this user's current
// links," just in different response shapes.
func (h *Handler) vlessLinks(telegramID int64) ([]string, error) {
	// Always run, not just when the user has zero locations: someone
	// migrated in from before multi-location existed already has exactly
	// one (their old vless_uuid, backfilled as "netherlands" — see db's
	// migrate()), and a zero-only check would never top up the other
	// configured locations for them. ProvisionMissingLocations only fills
	// in what's actually absent, so this is a cheap no-op for anyone
	// already fully provisioned — it doesn't re-touch existing locations.
	if err := h.vless.ProvisionMissingLocations(h.db, telegramID); err != nil {
		return nil, fmt.Errorf("provision vless locations: %w", err)
	}
	locationUUIDs, err := h.db.GetVlessLocationUUIDs(telegramID)
	if err != nil {
		return nil, fmt.Errorf("load vless locations: %w", err)
	}
	return h.vless.GenerateExitConfigs(locationUUIDs), nil
}

// rawConfig handles GET /api/config/raw?token=X. Same
// authentication/provisioning as apiConfig, but for VPN client apps (Happ,
// Streisand, etc.) that expect a plain wg-quick config file at a URL
// rather than a JSON envelope — so unlike apiConfig, any failure (bad
// token, expired token, inactive subscription) is reported as a plain 401,
// not a JSON body with its own status field.
func (h *Handler) rawConfig(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil || !user.IsActive() {
		noCache(w)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	config := user.Config
	if config == "" {
		config, err = h.wg.RotateConfig(h.db, user.TelegramID)
		if err != nil {
			log.Printf("web: provision config: %v", err)
			noCache(w)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	noCache(w)
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(config))
}

// subscription handles GET /api/sub?token=X — the Happ VPN client's
// subscription URL (paste this one URL into Happ's "add subscription" flow
// instead of copy-pasting a raw link; Happ then re-fetches it periodically,
// so a UUID rotation is picked up automatically). Authenticated via
// resolveSubscriptionToken, not resolveToken — this URL is meant to keep
// working indefinitely once pasted into Happ, not just within the 24h
// freshness window a cabinet-link token gets (see bot.Bot.handleStart,
// which for this reason no longer rotates an active user's token on every
// /start). Same provisioning as vlessConfig, but the response body is
// Happ's expected subscription format: one vless:// link per line, the
// whole list base64-encoded as plain text — not the {"status":"ok",...}
// JSON envelope /api/vless uses. One line per configured exit location
// (see vlessLinks, vless.Manager.GenerateExitConfigs) — Happ shows each as
// its own selectable server, named by that location's Fragment.
// Answers 503 if VLESS/XRay isn't configured on this server (h.vless nil).
func (h *Handler) subscription(w http.ResponseWriter, r *http.Request) {
	if h.vless == nil {
		noCache(w)
		http.Error(w, "vless not available", http.StatusServiceUnavailable)
		return
	}

	token := r.URL.Query().Get("token")

	user, err := h.resolveSubscriptionToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil || !user.IsActive() {
		noCache(w)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	links, err := h.vlessLinks(user.TelegramID)
	if err != nil {
		log.Printf("web: provision vless config for subscription: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	encoded := base64.StdEncoding.EncodeToString([]byte(strings.Join(links, "\n") + "\n"))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	noCache(w)
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(encoded))
}

// wgQuickFields holds the handful of fields a Clash WireGuard proxy needs,
// pulled out of a wg-quick config generated by wg.Manager.BuildClientConfig.
type wgQuickFields struct {
	PrivateKey   string
	Address      string
	DNS          []string
	PublicKey    string
	EndpointIP   string
	EndpointPort int
}

// parseWgQuickFields parses a wg-quick config's [Interface]/[Peer] lines
// into the fields buildClashYAML needs. Returns an error if any of
// PrivateKey/PublicKey/Endpoint/Address is missing.
func parseWgQuickFields(raw string) (wgQuickFields, error) {
	var f wgQuickFields
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		eq := strings.Index(line, "=")
		if eq < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:eq]))
		value := strings.TrimSpace(line[eq+1:])

		switch key {
		case "privatekey":
			f.PrivateKey = value
		case "address":
			f.Address = strings.SplitN(value, "/", 2)[0]
		case "dns":
			for _, d := range strings.Split(value, ",") {
				if d = strings.TrimSpace(d); d != "" {
					f.DNS = append(f.DNS, d)
				}
			}
		case "publickey":
			f.PublicKey = value
		case "endpoint":
			host, port, err := net.SplitHostPort(value)
			if err != nil {
				return f, fmt.Errorf("parse endpoint %q: %w", value, err)
			}
			portNum, err := strconv.Atoi(port)
			if err != nil {
				return f, fmt.Errorf("parse endpoint port %q: %w", port, err)
			}
			f.EndpointIP = host
			f.EndpointPort = portNum
		}
	}

	if f.PrivateKey == "" || f.PublicKey == "" || f.EndpointIP == "" || f.Address == "" {
		return f, fmt.Errorf("incomplete wireguard config: missing required fields")
	}
	if len(f.DNS) == 0 {
		f.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	return f, nil
}

// buildClashYAML renders a minimal Clash/Mihomo config with a single
// WireGuard proxy, for VPN clients (like Happ) that support a Clash-format
// subscription instead of a raw wg-quick file.
//
// NOTE: "ip" isn't in the field list the task spec gave for the YAML
// template, but Clash/Mihomo's WireGuard proxy schema needs the tunnel's
// local address to actually initialize — omitting it would make this
// non-functional, so it's included here (from the wg-quick config's own
// Address line, which the spec did ask to extract).
func buildClashYAML(f wgQuickFields) string {
	return fmt.Sprintf(
		"proxies:\n"+
			"  - name: \"Oxy Proxy\"\n"+
			"    type: wireguard\n"+
			"    server: %s\n"+
			"    port: %d\n"+
			"    ip: %s\n"+
			"    private-key: %s\n"+
			"    public-key: %s\n"+
			"    dns: [%s]\n"+
			"    mtu: 1420\n"+
			"\n"+
			"proxy-groups:\n"+
			"  - name: \"Proxy\"\n"+
			"    type: select\n"+
			"    proxies: [\"Oxy Proxy\"]\n"+
			"\n"+
			"rules:\n"+
			"  - MATCH,Proxy\n",
		f.EndpointIP, f.EndpointPort, f.Address, f.PrivateKey, f.PublicKey, strings.Join(f.DNS, ", "),
	)
}

// clashSub handles GET /api/clash?token=X — the Happ VPN client's
// Clash-format subscription URL, same lasting-URL contract as subscription
// (see its doc comment: authenticated via resolveSubscriptionToken, not
// resolveToken, since this too is meant to be pasted once and re-polled
// indefinitely). Same provisioning as apiConfig/rawConfig, but renders the
// WireGuard config as a Clash/Mihomo proxy config instead of wg-quick text,
// base64-encoded as plain text.
func (h *Handler) clashSub(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	user, err := h.resolveSubscriptionToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil || !user.IsActive() {
		noCache(w)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	config := user.Config
	if config == "" {
		config, err = h.wg.RotateConfig(h.db, user.TelegramID)
		if err != nil {
			log.Printf("web: provision config: %v", err)
			noCache(w)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	fields, err := parseWgQuickFields(config)
	if err != nil {
		log.Printf("web: parse wireguard config for clash sub: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	encoded := base64.StdEncoding.EncodeToString([]byte(buildClashYAML(fields)))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	noCache(w)
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(encoded))
}

// buildHappURL renders a wireguard:// URL the Happ VPN client can import
// directly: wireguard://PRIVATE_KEY@ENDPOINT_IP:ENDPOINT_PORT?publickey=
// PUBLIC_KEY&address=CLIENT_IP&mtu=1420#Oxy%20Proxy. Built via net/url
// rather than plain string concatenation so base64 characters that aren't
// safe unescaped in a URL (like "/") are correctly percent-encoded.
func buildHappURL(f wgQuickFields) string {
	u := url.URL{
		Scheme: "wireguard",
		User:   url.User(f.PrivateKey),
		Host:   fmt.Sprintf("%s:%d", f.EndpointIP, f.EndpointPort),
		RawQuery: fmt.Sprintf("publickey=%s&address=%s&mtu=1420",
			url.QueryEscape(f.PublicKey), url.QueryEscape(f.Address)),
		Fragment: "Oxy Proxy",
	}
	return u.String()
}

// happConfig handles GET /api/happ?token=X. Same authentication/
// provisioning as apiConfig, but instead of returning the config it
// redirects (302) straight to a wireguard:// URL the Happ VPN client can
// import as a one-tap deep link.
func (h *Handler) happConfig(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil || !user.IsActive() {
		noCache(w)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	config := user.Config
	if config == "" {
		config, err = h.wg.RotateConfig(h.db, user.TelegramID)
		if err != nil {
			log.Printf("web: provision config: %v", err)
			noCache(w)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	fields, err := parseWgQuickFields(config)
	if err != nil {
		log.Printf("web: parse wireguard config for happ: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	noCache(w)
	http.Redirect(w, r, buildHappURL(fields), http.StatusFound)
}

const happCryptoURL = "https://crypto.happ.su/api-v2.php"

type happCryptoRequest struct {
	URL string `json:"url"`
}

// happCryptoResponse. Confirmed live against crypto.happ.su: a successful
// response is {"encrypted_link": "happ://crypt5/..."} — the other fields
// are kept as a fallback only, in case that ever changes.
//
// Also confirmed live: the endpoint's URL validation (almost certainly
// PHP's FILTER_VALIDATE_URL, which has a well-known quirk here) rejects a
// URL with a query string unless a path precedes it — host?query alone
// gets {"error":"Invalid URL format."}, but host/path?query passes. That's
// why happCrypto below sends the https://.../api/happ?token=... link
// rather than the raw wireguard://...?publickey=...#name URL (which has
// no path, plus a userinfo and fragment the validator rejects outright,
// regardless of the query-string quirk).
type happCryptoResponse struct {
	EncryptedLink string `json:"encrypted_link"`
	URL           string `json:"url"`
	EncryptedURL  string `json:"encrypted_url"`
	Result        string `json:"result"`
	Data          string `json:"data"`
}

// encryptHappURL sends a URL to Happ's crypto endpoint and returns the
// encrypted link it hands back. See happCryptoResponse for what shape of
// URL the endpoint actually accepts.
func encryptHappURL(happURL string) (string, error) {
	reqBody, err := json.Marshal(happCryptoRequest{URL: happURL})
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, happCryptoURL, strings.NewReader(string(reqBody)))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("happ crypto request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("happ crypto error: status %d: %s", resp.StatusCode, string(body))
	}

	var out happCryptoResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}

	for _, candidate := range []string{out.EncryptedLink, out.URL, out.EncryptedURL, out.Result, out.Data} {
		if candidate != "" {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("happ crypto response missing encrypted url (raw: %s)", string(body))
}

// happCrypto handles GET /api/happc?token=X. Same authentication/
// provisioning as happConfig, but instead of redirecting straight to the
// wireguard:// URL, it sends that URL to Happ's crypto API
// (crypto.happ.su) and returns the encrypted URL Happ hands back.
func (h *Handler) happCrypto(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil || !user.IsActive() {
		noCache(w)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	happLink := h.cfg.Domain + "/api/happ?token=" + token

	encryptedURL, err := encryptHappURL(happLink)
	if err != nil {
		log.Printf("web: happ crypto encrypt for telegram_id=%d: %v", user.TelegramID, err)
		noCache(w)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	noCache(w)
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(encryptedURL))
}

// createInvoice handles GET /api/create-invoice?token=X&months=Y, creating
// a CryptoBot invoice for the chosen tariff and returning its payment URL.
func (h *Handler) createInvoice(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")

	months, err := strconv.Atoi(r.URL.Query().Get("months"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "invalid months"})
		return
	}
	if _, ok := payment.Prices[months]; !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "unknown tariff"})
		return
	}

	user, err := h.resolveToken(token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}

	payURL, err := h.cryptoBot.CreateInvoice(user.TelegramID, months, payment.AllAcceptedAssets)
	if err != nil {
		log.Printf("web: create invoice for telegram_id=%d months=%d: %v", user.TelegramID, months, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error", "message": "cryptobot unavailable"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "pay_url": payURL})
}

// autoRenew handles POST /api/autorenew, persisting the user's
// auto-renewal preference. This only stores the flag — no automatic
// charging is implemented, since CryptoBot invoices require the user to
// confirm each payment themselves.
func (h *Handler) autoRenew(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token   string `json:"token"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "invalid request"})
		return
	}

	user, err := h.resolveToken(body.Token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}

	if err := h.db.SetAutoRenew(user.TelegramID, body.Enabled); err != nil {
		log.Printf("web: set autorenew: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// checkPayment handles the manual SBP verification flow: the amount the
// user claims to have transferred is matched against the tariff grid, then
// checked via CheckSBPPayment (currently always "not found" until a real
// bank/acquiring integration exists). On success it extends the
// subscription and sends the same Telegram activation notification as the
// CryptoBot webhook. WireGuard config is provisioned lazily when the user
// opens their dashboard, or explicitly via /api/rotate.
func (h *Handler) checkPayment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token  string  `json:"token"`
		Amount float64 `json:"amount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "invalid request"})
		return
	}

	user, err := h.resolveToken(body.Token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}

	months, ok := payment.MonthsForAmount(body.Amount)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
		return
	}

	paid, err := payment.CheckSBPPayment(user.TelegramID, body.Amount)
	if err != nil {
		log.Printf("web: check payment: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if !paid {
		writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
		return
	}

	ref := payment.GenerateRef()

	if err := payment.ActivateSubscription(h.db, user.TelegramID, months); err != nil {
		log.Printf("web: activate subscription: %v", err)
		h.logPayment(user.TelegramID, int(body.Amount), months, ref, "error")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	h.afterPaymentActivation(user.TelegramID, int(body.Amount), months, ref)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// cryptoWebhook receives payment notifications from CryptoBot: it verifies
// the request signature, re-checks the invoice status directly against the
// CryptoBot API and, if paid, extends the subscription (adding to any time
// already remaining) and sends the user a Telegram activation
// notification. It never touches WireGuard state — the config is
// provisioned lazily when the user opens their dashboard, or explicitly via
// /api/rotate.
func (h *Handler) cryptoWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error"})
		return
	}

	signature := r.Header.Get("Crypto-Pay-API-Signature")
	invoiceID, userID, months, amount, err := payment.ProcessCryptoWebhook(h.cryptoBot, body, signature)
	if err != nil {
		log.Printf("web: process crypto webhook: %v", err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	if h.markInvoiceProcessed(invoiceID) {
		log.Printf("web: crypto webhook: invoice %d already processed, skipping duplicate delivery", invoiceID)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	ref := payment.GenerateRef()

	if err := payment.ActivateSubscription(h.db, userID, months); err != nil {
		log.Printf("web: activate subscription via webhook: %v", err)
		h.logPayment(userID, amount, months, ref, "error")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	h.afterPaymentActivation(userID, amount, months, ref)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// createPlategaPayment handles POST /api/create-platega-payment: it opens a
// Platega payment for the chosen tariff and method, records the
// transaction-to-user mapping (see db.SavePlategaPayment — Platega's
// webhook carries no metadata of ours back, only the transaction ID) and
// returns the URL to redirect the payer to.
func (h *Handler) createPlategaPayment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token         string `json:"token"`
		Months        int    `json:"months"`
		PaymentMethod string `json:"paymentMethod"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "invalid request"})
		return
	}

	price, ok := payment.Prices[body.Months]
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "unknown tariff"})
		return
	}

	methodCode, ok := payment.PlategaMethodCodeForName(body.PaymentMethod)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "unknown payment method"})
		return
	}

	user, err := h.resolveToken(body.Token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}

	payload := fmt.Sprintf("%d|%d", user.TelegramID, body.Months)
	userName := fmt.Sprintf("user_%d", user.TelegramID)
	returnURL := h.cfg.Domain + "/lk/" + body.Token
	failURL := h.cfg.Domain + "/lk/" + body.Token + "/cart"

	transactionID, payURL, err := h.platega.CreatePayment(
		methodCode, price, "RUB",
		fmt.Sprintf("Oxy Proxy — %d мес.", body.Months),
		returnURL, failURL, payload,
		strconv.FormatInt(user.TelegramID, 10), userName,
	)
	if err != nil {
		log.Printf("web: create platega payment for telegram_id=%d months=%d method=%s: %v", user.TelegramID, body.Months, body.PaymentMethod, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error", "message": "platega unavailable"})
		return
	}

	if err := h.db.SavePlategaPayment(transactionID, user.TelegramID, body.Months); err != nil {
		log.Printf("web: save platega payment %s: %v", transactionID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "redirect_url": payURL})
}

// plategaWebhook handles POST /api/platega-webhook. Platega doesn't sign
// webhook deliveries with an HMAC — it identifies itself with the same
// X-MerchantId / X-Secret headers used for outbound API calls, so those are
// what's checked here (in constant time, since Secret is, well, secret).
// It then independently re-checks the transaction's status directly against
// Platega (rather than trusting the callback body alone) and, if confirmed,
// extends the subscription and sends the user a Telegram activation
// notification. Always responds 200 — Platega is documented to retry the
// delivery otherwise, and retrying can't help once we've decided a delivery
// is invalid or already handled.
func (h *Handler) plategaWebhook(w http.ResponseWriter, r *http.Request) {
	gotMerchantID := r.Header.Get("X-MerchantId")
	gotSecret := r.Header.Get("X-Secret")
	if gotMerchantID != h.platega.MerchantID ||
		subtle.ConstantTimeCompare([]byte(gotSecret), []byte(h.platega.Secret)) != 1 {
		log.Printf("web: platega webhook: invalid or missing merchant credentials")
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	// No real signature to check — kept for API-shape consistency with the
	// CryptoBot webhook flow above; see PlategaAPI.VerifyWebhookSignature.
	if !h.platega.VerifyWebhookSignature(body, "") {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	var update struct {
		ID            string  `json:"id"`
		Amount        float64 `json:"amount"`
		Currency      string  `json:"currency"`
		Status        string  `json:"status"`
		PaymentMethod int     `json:"paymentMethod"`
	}
	if err := json.Unmarshal(body, &update); err != nil || update.ID == "" {
		log.Printf("web: platega webhook: parse body: %v", err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	if update.Status != "CONFIRMED" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	if update.PaymentMethod == payment.PlategaMethodSubscription {
		h.handlePlategaSubscriptionCharge(w, update.ID, update.Amount)
		return
	}

	// Don't trust the callback body's status by itself — re-check directly.
	status, err := h.platega.CheckPayment(update.ID)
	if err != nil {
		log.Printf("web: platega webhook: check payment %s: %v", update.ID, err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}
	if status != "CONFIRMED" {
		log.Printf("web: platega webhook: transaction %s status is %s, not CONFIRMED on re-check", update.ID, status)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	telegramID, months, found, err := h.db.TakePlategaPayment(update.ID)
	if err != nil {
		log.Printf("web: platega webhook: take payment %s: %v", update.ID, err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "error"})
		return
	}
	if !found {
		log.Printf("web: platega webhook: transaction %s unknown or already processed, skipping", update.ID)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	ref := payment.GenerateRef()

	if err := payment.ActivateSubscription(h.db, telegramID, months); err != nil {
		log.Printf("web: activate subscription via platega webhook: %v", err)
		h.logPayment(telegramID, int(update.Amount), months, ref, "error")
		writeJSON(w, http.StatusOK, map[string]string{"status": "error"})
		return
	}

	h.afterPaymentActivation(telegramID, int(update.Amount), months, ref)
	h.offerAutoRenewIfNew(telegramID, months)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// offerAutoRenewIfNew asks the user (via the bot) whether they'd like to
// switch to Platega recurring billing, right after a one-time payment
// confirms — but only if they don't already have a subscription set up, so
// existing subscribers don't get asked again on every manual top-up.
func (h *Handler) offerAutoRenewIfNew(telegramID int64, months int) {
	if h.notifier == nil {
		return
	}
	existing, err := h.db.GetSubscriptionID(telegramID)
	if err != nil {
		log.Printf("web: check existing subscription for %d: %v", telegramID, err)
		return
	}
	if existing != "" {
		return
	}
	if err := h.notifier.OfferAutoRenew(telegramID, months); err != nil {
		log.Printf("web: offer auto-renew to %d: %v", telegramID, err)
	}
}

// handlePlategaSubscriptionCharge processes a recurring-subscription charge
// notification (paymentMethod == PlategaMethodSubscription). It's split out
// from the one-time-payment path above because it can't reuse
// db.TakePlategaPayment for attribution or dedup:
//
//   - Attribution: a one-time payment's transaction ID is one we minted and
//     registered ourselves via db.SavePlategaPayment. A recurring charge's ID
//     is not — per the docs summary this integration was built from, Platega
//     only ever hands back one ID for a subscription (at creation time,
//     labeled "transactionId (subscription ID)"), so this assumes every
//     charge notification reports that same subscription ID as "id". That's
//     an assumption, not confirmed against Platega's real docs — if it turns
//     out charges get their own distinct per-charge ID instead, this needs
//     revisiting. Either way, we look the user up by subscription ID (see
//     db.GetUserBySubscriptionID), not by a pending-payment row.
//   - Dedup: since that ID repeats on every charge for the life of the
//     subscription, a delete-once mechanism doesn't apply (it would credit
//     the first charge and then ignore every renewal after it). Instead this
//     uses subscriptionChargeCooldown — a delivery is only treated as new if
//     it's been longer than that since the last credited charge.
func (h *Handler) handlePlategaSubscriptionCharge(w http.ResponseWriter, subscriptionID string, amount float64) {
	user, err := h.db.GetUserBySubscriptionID(subscriptionID)
	if err != nil {
		log.Printf("web: platega webhook: look up subscription %s: %v", subscriptionID, err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		log.Printf("web: platega webhook: unknown subscription %s", subscriptionID)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}

	if !user.SubscriptionLastChargedAt.IsZero() && time.Since(user.SubscriptionLastChargedAt) < subscriptionChargeCooldown {
		log.Printf("web: platega webhook: subscription %s charged %s ago, treating delivery as a duplicate",
			subscriptionID, time.Since(user.SubscriptionLastChargedAt))
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	ref := payment.GenerateRef()

	if err := payment.ActivateSubscription(h.db, user.TelegramID, payment.IntervalMonth); err != nil {
		log.Printf("web: activate subscription charge %s: %v", subscriptionID, err)
		h.logPayment(user.TelegramID, int(amount), payment.IntervalMonth, ref, "error")
		writeJSON(w, http.StatusOK, map[string]string{"status": "error"})
		return
	}
	if err := h.db.MarkSubscriptionCharged(user.TelegramID); err != nil {
		log.Printf("web: mark subscription %s charged: %v", subscriptionID, err)
	}

	h.afterPaymentActivation(user.TelegramID, int(amount), payment.IntervalMonth, ref)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// cancelSubscription handles POST /api/cancel-subscription, cancelling the
// caller's Platega recurring subscription (if any) and clearing it from
// their account so future charges stop and /status no longer shows
// auto-renewal as active.
func (h *Handler) cancelSubscription(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "invalid request"})
		return
	}

	user, err := h.resolveToken(body.Token)
	if err != nil {
		log.Printf("web: get user by token: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}
	if user == nil {
		writeTokenExpired(w)
		return
	}

	if user.SubscriptionID == "" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	if err := h.platega.CancelSubscription(user.SubscriptionID); err != nil {
		log.Printf("web: cancel platega subscription %s for telegram_id=%d: %v", user.SubscriptionID, user.TelegramID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error", "message": "platega unavailable"})
		return
	}

	if err := h.db.SetSubscriptionID(user.TelegramID, ""); err != nil {
		log.Printf("web: clear subscription id for telegram_id=%d: %v", user.TelegramID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// markInvoiceProcessed reports whether invoiceID has already been credited
// (recording it as processed if this is the first time), guarding against
// CryptoBot retrying a webhook delivery and double-extending a subscription.
func (h *Handler) markInvoiceProcessed(invoiceID int) bool {
	h.processedMu.Lock()
	defer h.processedMu.Unlock()
	if h.processedInvoices[invoiceID] {
		return true
	}
	h.processedInvoices[invoiceID] = true
	return false
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	noCache(w)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("web: write json: %v", err)
	}
}
