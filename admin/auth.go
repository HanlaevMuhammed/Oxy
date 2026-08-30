package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookieName = "oxy_admin_session"
	pendingCookieName = "oxy_admin_pending"

	sessionTTL = 24 * time.Hour
	otpTTL     = 10 * time.Minute

	maxOTPAttempts             = 5
	bruteForceWindow           = 15 * time.Minute
	maxFailedLoginsBeforeAlert = 5
)

// randomToken returns a cryptographically random hex string n bytes long
// (2n hex characters) — used for both session and pending-login cookie
// values, which must not be guessable.
func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// generateOTP returns a uniformly random 6-digit code (leading zeros
// preserved) via crypto/rand — never math/rand, even for a short-lived
// login code, since it's the whole second factor.
func generateOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

type loginView struct {
	Error string
}

type verifyView struct {
	Error string
}

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	if h.validSession(r) != nil {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	renderHTML(w, h.templates, "login.html", loginView{})
}

// login handles step 1: email + password. On success it doesn't grant
// access yet — it emails a 6-digit code and hands the browser a pending-
// login cookie, leaving actual access to verify below.
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	password := r.FormValue("password")
	ip := clientIP(r)

	valid := h.cfg.AdminEmail != "" &&
		subtle.ConstantTimeCompare([]byte(strings.ToLower(email)), []byte(strings.ToLower(h.cfg.AdminEmail))) == 1
	if valid {
		if err := bcrypt.CompareHashAndPassword([]byte(h.cfg.AdminPasswordHash), []byte(password)); err != nil {
			valid = false
		}
	}

	if err := h.db.RecordLoginAttempt(ip, email, valid); err != nil {
		log.Printf("admin: record login attempt: %v", err)
	}

	if !valid {
		h.checkBruteForce(ip)
		renderHTML(w, h.templates, "login.html", loginView{Error: "Неверный email или пароль"})
		return
	}

	code, err := generateOTP()
	if err != nil {
		log.Printf("admin: generate otp: %v", err)
		renderHTML(w, h.templates, "login.html", loginView{Error: "Внутренняя ошибка, попробуйте снова"})
		return
	}
	pendingToken, err := randomToken(24)
	if err != nil {
		log.Printf("admin: generate pending token: %v", err)
		renderHTML(w, h.templates, "login.html", loginView{Error: "Внутренняя ошибка, попробуйте снова"})
		return
	}

	if err := h.sendOTPEmail(h.cfg.AdminEmail, code); err != nil {
		log.Printf("admin: send OTP email: %v", err)
		renderHTML(w, h.templates, "login.html", loginView{Error: "Не удалось отправить код на почту, попробуйте снова"})
		return
	}

	h.mu.Lock()
	h.pending[pendingToken] = pendingLogin{code: code, expiresAt: time.Now().Add(otpTTL)}
	h.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name: pendingCookieName, Value: pendingToken, Path: "/admin",
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: int(otpTTL.Seconds()),
	})
	http.Redirect(w, r, "/admin/verify", http.StatusSeeOther)
}

func (h *Handler) checkBruteForce(ip string) {
	n, err := h.db.RecentFailedLogins(ip, time.Now().Add(-bruteForceWindow))
	if err != nil {
		log.Printf("admin: check recent failed logins: %v", err)
		return
	}
	if n >= maxFailedLoginsBeforeAlert {
		h.raiseAlertWithCooldown("bruteforce:"+ip, "security",
			fmt.Sprintf("%d failed admin login attempts from %s in the last %s", n, ip, bruteForceWindow), bruteForceWindow)
	}
}

func (h *Handler) verifyPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.currentPending(r); !ok {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	renderHTML(w, h.templates, "verify.html", verifyView{})
}

func (h *Handler) currentPending(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(pendingCookieName)
	if err != nil {
		return "", false
	}
	h.mu.Lock()
	pl, ok := h.pending[cookie.Value]
	h.mu.Unlock()
	if !ok || time.Now().After(pl.expiresAt) {
		return "", false
	}
	return cookie.Value, true
}

// verify handles step 2: the 6-digit code. A match issues the real session
// cookie; too many wrong attempts invalidates the pending login entirely,
// forcing a fresh password entry rather than letting the code be brute
// forced indefinitely.
func (h *Handler) verify(w http.ResponseWriter, r *http.Request) {
	pendingToken, ok := h.currentPending(r)
	if !ok {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))

	h.mu.Lock()
	pl := h.pending[pendingToken]
	match := subtle.ConstantTimeCompare([]byte(code), []byte(pl.code)) == 1
	if !match {
		pl.attempts++
		if pl.attempts >= maxOTPAttempts {
			delete(h.pending, pendingToken)
		} else {
			h.pending[pendingToken] = pl
		}
	} else {
		delete(h.pending, pendingToken)
	}
	h.mu.Unlock()

	if !match {
		if pl.attempts >= maxOTPAttempts {
			h.raiseAlert("security", "admin 2FA: too many wrong codes, pending login invalidated")
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		renderHTML(w, h.templates, "verify.html", verifyView{Error: "Неверный код"})
		return
	}

	sessionToken, err := randomToken(32)
	if err != nil {
		log.Printf("admin: generate session token: %v", err)
		renderHTML(w, h.templates, "verify.html", verifyView{Error: "Внутренняя ошибка"})
		return
	}
	csrfToken, err := randomToken(32)
	if err != nil {
		log.Printf("admin: generate csrf token: %v", err)
		renderHTML(w, h.templates, "verify.html", verifyView{Error: "Внутренняя ошибка"})
		return
	}

	h.mu.Lock()
	h.sessions[sessionToken] = session{csrfToken: csrfToken, expiresAt: time.Now().Add(sessionTTL)}
	h.mu.Unlock()

	http.SetCookie(w, &http.Cookie{Name: pendingCookieName, Value: "", Path: "/admin", MaxAge: -1})
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: sessionToken, Path: "/admin",
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds()),
	})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		h.mu.Lock()
		delete(h.sessions, cookie.Value)
		h.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/admin", MaxAge: -1})
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// validSession returns the caller's session if their cookie names a
// current, unexpired one, else nil — doesn't redirect/error, just checks;
// used by loginPage to skip straight to the dashboard for an already
// logged-in operator.
func (h *Handler) validSession(r *http.Request) *session {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[cookie.Value]
	if !ok {
		return nil
	}
	if time.Now().After(sess.expiresAt) {
		delete(h.sessions, cookie.Value)
		return nil
	}
	return &sess
}

// requireAuth protects every non-login admin route: redirects to the
// login page without a valid session, and — for state-changing POSTs —
// additionally requires a matching CSRF token, since the session cookie
// alone (even with SameSite=Strict) shouldn't be the only thing standing
// between a form and a destructive action like revoking a subscription.
func (h *Handler) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess := h.validSession(r)
		if sess == nil {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}

		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf_token")), []byte(sess.csrfToken)) != 1 {
				http.Error(w, "invalid csrf token", http.StatusForbidden)
				return
			}
		}

		next.ServeHTTP(w, withSession(r, *sess))
	})
}
