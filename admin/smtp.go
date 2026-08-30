package admin

import (
	"fmt"
	"net/smtp"
	"strings"
)

// sendOTPEmail sends the 2FA code to the admin's email over SMTP.
// smtp.SendMail negotiates STARTTLS automatically when the server
// advertises it (standard for port 587, e.g. Gmail/most transactional
// relays) — no manual TLS handling needed here.
func (h *Handler) sendOTPEmail(to, code string) error {
	if h.cfg.SMTPHost == "" {
		return fmt.Errorf("smtp not configured")
	}

	addr := h.cfg.SMTPHost + ":" + h.cfg.SMTPPort
	auth := smtp.PlainAuth("", h.cfg.SMTPUser, h.cfg.SMTPPass, h.cfg.SMTPHost)

	body := fmt.Sprintf(
		"Код для входа в админ-панель Oxy Proxy: %s\n\n"+
			"Код действителен %d минут. Если это были не вы — немедленно смените пароль администратора.",
		code, int(otpTTL.Minutes()),
	)

	msg := strings.Join([]string{
		"From: " + h.cfg.SMTPFrom,
		"To: " + to,
		"Subject: Oxy Proxy admin: код входа",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		body,
	}, "\r\n")

	return smtp.SendMail(addr, auth, h.cfg.SMTPFrom, []string{to}, []byte(msg))
}
