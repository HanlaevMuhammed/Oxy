package bot

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"golang.org/x/net/proxy"

	"oxy/db"
	"oxy/payment"
	"oxy/wg"
)

// startDebounce is the minimum gap between two handleStart runs for the
// same user before the second is treated as a duplicate and skipped
// entirely. Guards against a user double/triple-tapping /start (or "«
// Назад") — each tap is a genuinely distinct Telegram update (confirmed via
// Run()'s update_id logging: rapid repeats showed different update_ids, not
// the same one redelivered), so nothing upstream de-duplicates them; without
// this, each one runs the full handleStart flow and sends its own cabinet-
// link message.
const startDebounce = 2 * time.Second

// socks5ProxyAddr is the local SOCKS5 proxy the bot uses to reach the
// Telegram Bot API (api.telegram.org is blocked without it from the ENTRY
// server).
const socks5ProxyAddr = "127.0.0.1:1080"

// Config holds everything the bot needs that comes from config.yaml.
type Config struct {
	Token string
	// Domain is the cabinet/API's own direct host, bypassing Cloudflare —
	// see main.Config.Domain's comment for why. WebsiteDomain is the one
	// exception: the marketing site (site/terms.html), which stays behind
	// Cloudflare and must not use Domain.
	Domain            string
	WebsiteDomain     string
	SBPPhone          string
	SBPBank           string
	SBPName           string
	CryptoBotToken    string
	PlategaMerchantID string
	PlategaSecret     string
	AdminTelegramID   int64
	TrialChannel      string
	Support           string
}

// Bot wraps the Telegram Bot API client together with the dependencies
// needed to answer commands.
type Bot struct {
	api       *tgbotapi.BotAPI
	db        *db.DB
	wg        *wg.Manager
	cfg       Config
	cryptoBot *payment.CryptoBotAPI
	platega   *payment.PlategaAPI

	// startMu guards startSeen, the last handleStart time per telegram_id
	// (see startDebounce). Grows by one entry per distinct user ever seen
	// and is never evicted — acceptable here: a time.Time per user is a few
	// bytes, and this bot's user count doesn't warrant the complexity of a
	// cleanup sweep for what stays a small map in practice.
	startMu   sync.Mutex
	startSeen map[int64]time.Time

	// promoMu guards awaitingPromo — the set of telegram IDs currently
	// expected to reply with a promo code (see handleCallback's
	// "promo_prompt" case and Run's dispatch). In memory only: a restart
	// just means an in-flight "enter your code" prompt needs the button
	// pressed again, same tradeoff as sessions/pending logins in admin.
	promoMu       sync.Mutex
	awaitingPromo map[int64]bool
}

// New creates a Bot, validating the token against the Telegram API. All
// requests go through the local SOCKS5 proxy, since the Telegram Bot API is
// not reachable directly from the ENTRY server.
func New(cfg Config, database *db.DB, wgManager *wg.Manager) (*Bot, error) {
	dialer, err := proxy.SOCKS5("tcp", socks5ProxyAddr, nil, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("init socks5 dialer: %w", err)
	}

	client := &http.Client{
		Transport: &http.Transport{
			Dial: dialer.Dial,
		},
	}

	api, err := tgbotapi.NewBotAPIWithClient(cfg.Token, tgbotapi.APIEndpoint, client)
	if err != nil {
		return nil, fmt.Errorf("init telegram bot: %w", err)
	}

	return &Bot{
		api:           api,
		db:            database,
		wg:            wgManager,
		cfg:           cfg,
		cryptoBot:     payment.NewCryptoBotAPI(cfg.CryptoBotToken),
		platega:       payment.NewPlategaAPI(cfg.PlategaMerchantID, cfg.PlategaSecret),
		startSeen:     make(map[int64]time.Time),
		awaitingPromo: make(map[int64]bool),
	}, nil
}

// recentlyStarted reports whether handleStart already ran for telegramID
// within the last startDebounce, and unconditionally records this call's
// time regardless of the answer — so the check-and-record is one atomic
// step under startMu, with no window where two near-simultaneous calls
// could both see "not recent" and both proceed.
func (b *Bot) recentlyStarted(telegramID int64) bool {
	b.startMu.Lock()
	defer b.startMu.Unlock()

	now := time.Now()
	last, seen := b.startSeen[telegramID]
	b.startSeen[telegramID] = now
	return seen && now.Sub(last) < startDebounce
}

// markAwaitingPromo records that telegramID's next plain-text message
// should be treated as a promo code entry rather than ignored (see Run's
// dispatch and consumeAwaitingPromo) — set when they press "🎟 Промокод".
func (b *Bot) markAwaitingPromo(telegramID int64) {
	b.promoMu.Lock()
	defer b.promoMu.Unlock()
	b.awaitingPromo[telegramID] = true
}

// consumeAwaitingPromo reports whether telegramID was waiting to enter a
// promo code, clearing that state unconditionally either way — a single
// plain-text reply (valid code or not) always ends the "enter your code"
// mode, so a stray later message isn't misread as another attempt without
// the button being pressed again.
func (b *Bot) consumeAwaitingPromo(telegramID int64) bool {
	b.promoMu.Lock()
	defer b.promoMu.Unlock()
	waiting := b.awaitingPromo[telegramID]
	delete(b.awaitingPromo, telegramID)
	return waiting
}

// Username returns the bot's own @username, resolved via getMe on startup.
func (b *Bot) Username() string {
	return b.api.Self.UserName
}

// Run starts the long-polling update loop. It blocks, so callers should
// run it in its own goroutine, and stops once Stop is called.
func (b *Bot) Run() {
	u := tgbotapi.NewUpdate(0)
	u.Timeout = 30

	updates := b.api.GetUpdatesChan(u)

	for update := range updates {
		// update_id logged here, not inside handleCommand, so a suspected
		// duplicate can be told apart from a genuinely repeated command:
		// the same update_id twice would mean tgbotapi redelivered it (a
		// real bug, contradicting how GetUpdatesChan's offset bookkeeping
		// reads — see the investigation this line came from); different
		// update_ids for the same telegram_id in quick succession just
		// means the user pressed /start more than once. update.Message is
		// nil for callback-query updates (button presses), so message_id
		// is only logged when there actually is one.
		if update.Message != nil {
			log.Printf("bot: Run: dispatching update_id=%d message_id=%d", update.UpdateID, update.Message.MessageID)
		} else {
			log.Printf("bot: Run: dispatching update_id=%d (callback)", update.UpdateID)
		}

		switch {
		case update.Message != nil && update.Message.IsCommand():
			b.handleCommand(update.Message)
		case update.Message != nil && b.consumeAwaitingPromo(update.Message.From.ID):
			b.handlePromoCodeInput(update.Message)
		case update.CallbackQuery != nil:
			b.handleCallback(update.CallbackQuery)
		}
	}
}

// Stop halts long-polling so Run can return, allowing a clean shutdown.
func (b *Bot) Stop() {
	b.api.StopReceivingUpdates()
}

func (b *Bot) handleCommand(msg *tgbotapi.Message) {
	switch msg.Command() {
	case "start":
		b.handleStart(msg.From.ID, msg.Chat.ID, msg.CommandArguments())
	case "subscribe":
		b.handleSubscribe(msg.From.ID, msg.Chat.ID)
	case "status":
		b.handleStatus(msg.From.ID, msg.Chat.ID)
	case "privacy":
		b.handlePrivacy(msg)
	case "terms":
		b.handleTerms(msg)
	case "instruction":
		b.handleInstruction(msg)
	case "referral":
		b.handleReferral(msg.From.ID, msg.Chat.ID)
	default:
		b.send(msg.Chat.ID, "🤔 Неизвестная команда.\n\nДоступно: /start, /subscribe, /status, /privacy, /terms, /instruction, /referral")
	}
}

// handleStart takes telegramID/chatID directly, rather than the incoming
// *tgbotapi.Message, so the "Назад" button on the help screen can trigger
// it too (a callback's cb.Message is the bot's own earlier message, not one
// from the user — From/Chat there wouldn't be the right identity). payArg
// is msg.CommandArguments() for a real /start command, or "" for the
// callback-triggered case, where there's no deep-link argument to honor.
func (b *Bot) handleStart(telegramID, chatID int64, payArg string) {
	log.Printf("bot: handleStart: enter telegram_id=%d chat_id=%d pay_arg=%q", telegramID, chatID, payArg)

	if b.recentlyStarted(telegramID) {
		log.Printf("bot: handleStart: telegram_id=%d debounced (last run <%s ago)", telegramID, startDebounce)
		return
	}

	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil {
		log.Printf("bot: get user %d: %v", telegramID, err)
		b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
		return
	}

	if user == nil {
		// The account is created immediately, regardless of channel
		// membership — trial eligibility no longer gates whether someone
		// gets a cabinet link at all (it's their only way to pay now that
		// payment is out of the bot, see handleSubscribe). Trial
		// eligibility is instead re-checked below on every later /start
		// until it's granted or the user has a paid subscription; this is
		// what lets "subscribe to the channel, then press /start again"
		// actually work.
		user, err = b.db.CreateUser(telegramID)
		if err != nil {
			log.Printf("bot: create user %d: %v", telegramID, err)
			b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
			return
		}

		// Recorded now, before this user has done anything referral-worthy,
		// so it's in place by the time a later /start reaches the
		// trial-grant branch below and can credit the referrer. Self-
		// referral (a ref_ link pointing at your own ID) is silently
		// ignored rather than stored.
		if refID, ok := parseReferralArg(payArg); ok && refID != telegramID {
			if err := b.db.SetReferredBy(telegramID, strconv.FormatInt(refID, 10)); err != nil {
				log.Printf("bot: set referred_by for %d: %v", telegramID, err)
			}
		}

		b.sendTrialOffer(chatID)
		b.finishStart(telegramID, chatID, user.Token, payArg)
		return
	}

	// One-time gate for existing accounts only — a brand-new user (the
	// branch above) never had a pre-gRPC WS subscription to begin with, so
	// there's nothing for them to re-add. Everything past this point
	// (token issuance, trial checks, the cabinet link itself) waits until
	// they've acknowledged it via handleCallback's "grpc_update_ack" case,
	// which re-enters through continueStartForExistingUser below — an
	// affected user must not see the cabinet link (with its now-stale
	// implied "just use this") before seeing the notice that it changed.
	if !user.GrpcUpdateNotified {
		b.sendGrpcUpdatePrompt(chatID)
		return
	}

	b.continueStartForExistingUser(telegramID, chatID, user, payArg)
}

// sendGrpcUpdatePrompt shows the one-time WS-to-gRPC migration notice with
// a single "Принял ✅" acknowledgement button — see handleStart's gate and
// handleCallback's "grpc_update_ack" case, which is what actually lets the
// user through to the cabinet link afterward.
func (b *Bot) sendGrpcUpdatePrompt(chatID int64) {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Принял ✅", "grpc_update_ack"),
		),
	)
	reply := tgbotapi.NewMessage(chatID, grpcUpdateMessage)
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send grpc update prompt: %v", err)
	}
}

// continueStartForExistingUser runs the token/trial-notice logic for an
// existing user who is clear of the gRPC update gate — either because
// they'd already acknowledged it on a previous /start, or because
// handleCallback's "grpc_update_ack" case just marked them notified this
// moment — then sends the cabinet link. Shared by both call sites so
// there's exactly one place this logic can drift.
func (b *Bot) continueStartForExistingUser(telegramID, chatID int64, user *db.User, payArg string) {
	var token string
	var err error

	if user.IsActive() {
		// Active subscribers keep their existing token — regenerating it
		// here would immediately break the /api/sub (or /api/clash) URL
		// already pasted into their VPN client, which re-polls that exact
		// URL on a schedule and has no way to learn a new one on its own
		// (see subscription/clashSub in web/handler.go). Use "🔄 Сбросить
		// ссылку" (see handleCallback's reset_token_do case) if a fresh
		// token is actually needed.
		token = user.Token
		log.Printf("bot: handleStart: telegram_id=%d active subscription — keeping existing token", telegramID)
	} else {
		// No active subscription (a lapsed one, or an existing account
		// that never had one) — nothing currently depends on the old
		// token staying valid, so refresh it on every /start same as
		// before.
		token, err = b.db.RegenerateToken(telegramID)
		if err != nil {
			log.Printf("bot: regenerate token for %d: %v", telegramID, err)
			b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
			return
		}
		log.Printf("bot: handleStart: telegram_id=%d no active subscription — token regenerated", telegramID)
	}

	if !user.TrialUsed && !user.IsActive() {
		// Shown on every /start while still eligible, not just the one
		// right after account creation — e.g. if the user deleted the
		// chat and lost the original offer, this is their only reminder
		// that subscribing to the channel gets them a trial.
		b.sendTrialOffer(chatID)

		// Re-checked on every /start until granted: this account was
		// created before we knew whether they'd subscribed (see above),
		// so this is the first point where membership can be confirmed.
		// Fails closed on a check error, same as the trial always has.
		// The !IsActive() guard matters now that account creation no
		// longer implies trial granting: a user can pay via the cabinet
		// without ever claiming a trial, and must not have that paid
		// time overwritten with a 72h trial if they later subscribe to
		// the channel and press /start again.
		subscribed, err := b.isChannelMember(telegramID)
		if err != nil {
			log.Printf("bot: check channel membership for %d: %v", telegramID, err)
		}
		if subscribed {
			trialExpiresAt := time.Now().Add(72 * time.Hour)
			if err := b.db.SetTrialUsed(telegramID); err != nil {
				log.Printf("bot: set trial used for %d: %v", telegramID, err)
			}
			if err := b.db.UpdateExpiry(telegramID, trialExpiresAt); err != nil {
				log.Printf("bot: activate trial for %d: %v", telegramID, err)
			}
			user.TrialUsed = true
			user.ExpiresAt = trialExpiresAt

			// Referral bonuses are no longer credited here — only on a
			// referred user's first real payment (see
			// db.CreditReferralForPayment, called from
			// web.Handler.afterPaymentActivation). The free trial isn't
			// a strong enough signal that a referral was worth
			// anything; someone can claim it and never pay at all.

			b.send(chatID, fmt.Sprintf(
				"🎉 Вам активирован бесплатный пробный период на 3 дня! Подписка активна до %s (МСК).",
				trialExpiresAt.Format("02.01.2006 15:04"),
			))
		}
	}

	text, ok := trialNotice(user)
	log.Printf("bot: handleStart: telegram_id=%d trialNotice sent=%v", telegramID, ok)
	if ok {
		b.send(chatID, text)
	}

	b.finishStart(telegramID, chatID, token, payArg)
}

// finishStart sends the cabinet link message and, for a genuine /start
// deep link, continues into the payment flow — the common tail for both a
// brand-new user and an existing one who's clear of the gRPC update gate.
func (b *Bot) finishStart(telegramID, chatID int64, token, payArg string) {
	log.Printf("bot: handleStart: telegram_id=%d sending cabinet link message", telegramID)
	b.sendCabinetLinkMessage(chatID, token)

	// Диплинк из веб-кабинета (https://t.me/bot?start=pay) — оплата теперь
	// только в личном кабинете, поэтому здесь просто указываем на это же
	// сообщение с редиректом, а не открываем выбор способа оплаты.
	if payArg == "pay" {
		b.handleSubscribe(telegramID, chatID)
	}
}

// sendCabinetLinkMessage sends the "here's your personal cabinet link"
// message with the standard action keyboard — shared by handleStart (every
// /start) and the explicit reset flow below (handleCallback's
// reset_token_do case), so the two can't drift apart.
// mtsWarning tells MTS subscribers to add their Happ subscription over
// WiFi rather than MTS's own mobile data — MTS blocks the direct HTTPS
// connection Happ needs for that one-time step, but the VPN tunnel itself
// works fine on any provider (including MTS) once it's actually added.
// Shown alongside the cabinet link since that's the moment someone's about
// to go add the subscription.
const mtsWarning = "⚠️ Если ваш провайдер МТС — используйте WiFi для захода в ЛК и добавления подписки в Happ. После добавления VPN работает на любом провайдере."

// grpcUpdateMessage is shown exactly once per existing user (see
// db.User.GrpcUpdateNotified, handleStart's gate, and
// continueStartForExistingUser) after the WS-to-gRPC protocol switch —
// their old Happ subscription entry stops working the moment they
// re-fetch it (a fresh /api/sub only ever contains gRPC links now), so
// this has to actually reach them, and be acknowledged, before that
// surprises them as "VPN stopped working" with no explanation. Step 1
// references the "🔄 Сбросить ссылку" button on the cabinet-link message
// the user only sees after acknowledging this one (see
// sendCabinetLinkMessage) — the instructions are written assuming that
// order.
const grpcUpdateMessage = "‼️ Внимание ‼️\n\n" +
	"Мы провели масштабное обновление протоколов и перешли на новый протокол gRPC. ВПН стал быстрее и стабильнее. \n\n" +
	"👇 Что нужно сделать:\n\n" +
	"1) Нажмите \"🔄 Сбросить ссылку\"\n" +
	"2) Получите новую ссылку в личном кабинете\n" +
	"3) Удалите старую подписку в Happ\n" +
	"4) Добавьте новую ссылку из кабинета\n\n" +
	"Старые конфигурации поддерживаться не будут."

func (b *Bot) sendCabinetLinkMessage(chatID int64, token string) {
	link := fmt.Sprintf("%s/lk/%s", b.cfg.Domain, token)
	text := fmt.Sprintf(
		"Для входа в личный кабинет Oxy Proxy перейдите по ссылке ниже. \n(Ссылка действует ограниченное время, "+
			"при необходимости получите новую ссылку, нажав на кнопку\n "+"\"🔐 Личный кабинет\")\n\n"+
			"👉 %s 👈\n\n"+
			"%s",
		link, mtsWarning,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("🔐 Личный кабинет", link),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📊 Статус", "status"),
			tgbotapi.NewInlineKeyboardButtonData("❓ Помощь", "help"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🎁 Партнёрская программа", "referral"),
			tgbotapi.NewInlineKeyboardButtonData("🎟 Промокод", "promo_prompt"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🔄 Сбросить ссылку", "reset_token_confirm"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send cabinet link message: %v", err)
	}
}

// backToMenuKeyboard is the single "« Назад" button shown on the promo
// code prompt and its result — returns to the main cabinet-link menu via
// the same "start" callback the help screen's back button already uses.
func backToMenuKeyboard() tgbotapi.InlineKeyboardMarkup {
	return tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("« Назад", "start"),
		),
	)
}

// handlePromoCodeInput handles the plain-text reply after "🎟 Промокод" —
// consumeAwaitingPromo (see Run's dispatch) has already confirmed this
// user was actually asked for a code, so any text here is treated as one
// attempt, valid or not; trying again means pressing the button again.
func (b *Bot) handlePromoCodeInput(msg *tgbotapi.Message) {
	telegramID := msg.From.ID
	chatID := msg.Chat.ID
	code := strings.TrimSpace(msg.Text)

	days, err := b.db.RedeemPromoCode(code, telegramID)
	if err != nil {
		if !errors.Is(err, db.ErrPromoCodeNotFound) && !errors.Is(err, db.ErrPromoCodeExhausted) && !errors.Is(err, db.ErrPromoCodeAlreadyUsed) {
			log.Printf("bot: redeem promo code for %d: %v", telegramID, err)
		}
		reply := tgbotapi.NewMessage(chatID, "❌ Промокод неверный.")
		reply.ReplyMarkup = backToMenuKeyboard()
		if _, err := b.api.Send(reply); err != nil {
			log.Printf("bot: send promo code rejection: %v", err)
		}
		return
	}

	if err := b.db.ExtendSubscription(telegramID, days); err != nil {
		log.Printf("bot: extend subscription for %d after promo redemption: %v", telegramID, err)
		b.send(chatID, "⚠️ Промокод принят, но не удалось начислить дни. Напишите в поддержку.")
		return
	}

	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil || user == nil {
		log.Printf("bot: reload user %d after promo redemption: %v", telegramID, err)
		b.send(chatID, fmt.Sprintf("✅ Промокод активирован! Начислено %d дней.", days))
		return
	}

	reply := tgbotapi.NewMessage(chatID, fmt.Sprintf(
		"✅ Промокод активирован! Начислено %d дней. Ваша подписка продлена до %s.",
		days, user.ExpiresAt.Format("02.01.2006"),
	))
	reply.ReplyMarkup = backToMenuKeyboard()
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send promo code confirmation: %v", err)
	}
}

// parseReferralArg extracts the referrer's Telegram ID from a deep-link
// argument of the form "ref_<telegram_id>" (see handleReferral's link),
// e.g. from https://t.me/oxy_proxybot?start=ref_123456789.
func parseReferralArg(payArg string) (referrerID int64, ok bool) {
	rest, found := strings.CutPrefix(payArg, "ref_")
	if !found {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

// referralLink returns telegramID's own referral deep link. Opening it
// starts a chat with the bot with a ref_<telegram_id> deep-link argument
// pre-filled (see parseReferralArg), which is how a brand-new account gets
// attributed to whoever referred them.
//
// Always derived from b.Username() (in turn b.api.Self.UserName, populated
// by a real getMe call when the bot starts — see tgbotapi.NewBotAPIWithClient)
// rather than any hardcoded string, so the link is correct for whichever
// bot account the configured token actually belongs to.
func (b *Bot) referralLink(telegramID int64) string {
	return fmt.Sprintf("https://t.me/%s?start=ref_%d", b.Username(), telegramID)
}

// handleReferral takes telegramID/chatID directly, not *tgbotapi.Message —
// same reason as handleStart/handleStatus/handleSubscribe: the "🎁
// Партнёрская программа" button on /start triggers this from a callback,
// which has no real incoming message of the user's own to pass along.
func (b *Bot) handleReferral(telegramID, chatID int64) {
	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil {
		log.Printf("bot: get user %d: %v", telegramID, err)
		b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
		return
	}
	if user == nil {
		// A referral link only makes sense once the account exists — same
		// as the cabinet link (see handleStart).
		b.send(chatID, "Сначала запустите бота командой /start.")
		return
	}

	link := b.referralLink(telegramID)
	text := fmt.Sprintf(
		"🎁 *Партнёрская программа*\n\n"+
			"Пригласите друга, когда он оплатит подписку по любому тарифу из доступных, вы получите "+
			"%d дней, а он бонусные %d дней сверх оплаченного тарифа.\n\n"+
			"Каждый месяц партнёр на 1 месте в топе получает 5000₽ — подробности в «Условия».\n\n"+
			"Заработано дней в этом месяце: %d",
		db.ReferralReferrerBonusDays, db.ReferralUserBonusDays, user.ReferralEarnedDays,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("Условия", fmt.Sprintf("%s/referral", b.cfg.Domain)),
			tgbotapi.NewInlineKeyboardButtonData("Моя ссылка", "copy_ref"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("Мои партнёры", "my_referrals"),
			tgbotapi.NewInlineKeyboardButtonData("Место в топе", "referral_top"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("« Назад", "start"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ParseMode = tgbotapi.ModeMarkdown
	reply.ReplyMarkup = keyboard
	log.Printf("bot: handleReferral: telegram_id=%d sending link=%q", telegramID, link)
	sent, err := b.api.Send(reply)
	if err != nil {
		log.Printf("bot: send referral message: %v", err)
	} else {
		log.Printf("bot: handleReferral: telegram_id=%d sent message_id=%d", telegramID, sent.MessageID)
	}
}

// handleMyReferrals shows a referrer the list of users they've referred
// (see SetReferredBy) and each one's status: whether they've made their
// first payment yet (see db.CreditReferralForPayment — the actual trigger
// for the referrer's bonus) and whether they've used their free trial.
// Takes telegramID/chatID directly, not *tgbotapi.Message — reached only
// from the "Мои партнёры" button on /referral.
func (b *Bot) handleMyReferrals(telegramID, chatID int64) {
	referrals, err := b.db.GetReferralsForUser(telegramID)
	if err != nil {
		log.Printf("bot: get referrals for %d: %v", telegramID, err)
		b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
		return
	}

	text := "Вы ещё никого не пригласили."
	if len(referrals) > 0 {
		lines := make([]string, 0, len(referrals)+1)
		lines = append(lines, "👥 *Мои партнёры*")
		for _, r := range referrals {
			status := "⏳ не оплатил"
			if r.ReferralPaymentCredited {
				status = "✅ оплатил"
			}
			trial := "не использован"
			if r.TrialUsed {
				trial = "использован"
			}
			lines = append(lines, fmt.Sprintf("👤 `%d` — %s, пробный %s", r.TelegramID, status, trial))
		}
		text = strings.Join(lines, "\n")
	}

	// Back goes to /referral, not /start — this screen is reached from
	// there, so returning to the main menu instead would be a dead end for
	// anyone wanting to check their referral link or terms again.
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("« Назад", "referral"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ParseMode = tgbotapi.ModeMarkdown
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send my_referrals message: %v", err)
	}
}

// referralTopSize is how many leaderboard rows handleReferralTop shows —
// the monthly contest prize (see web/templates/referral.html) only cares
// about 1st place, but showing the top 5 gives everyone near the top
// something to see themselves close to.
const referralTopSize = 5

// handleReferralTop shows the top partners by ReferralEarnedDays — see
// db.GetReferralLeaderboard for why that's a lifetime total, not a
// month-scoped one, despite the contest text describing a monthly reset.
// Takes telegramID/chatID directly, not *tgbotapi.Message — reached only
// from the "Место в топе" button on /referral.
func (b *Bot) handleReferralTop(telegramID, chatID int64) {
	leaderboard, err := b.db.GetReferralLeaderboard()
	if err != nil {
		log.Printf("bot: get referral leaderboard: %v", err)
		b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
		return
	}

	text := "Пока никто не заработал бонусные дни за партнёров."
	if len(leaderboard) > 0 {
		myPosition := -1
		for i, e := range leaderboard {
			if e.TelegramID == telegramID {
				myPosition = i + 1
				break
			}
		}

		top := leaderboard
		if len(top) > referralTopSize {
			top = top[:referralTopSize]
		}

		lines := make([]string, 0, len(top)+3)
		lines = append(lines, "🏆 *Топ партнёров:*", "")
		for i, e := range top {
			suffix := ""
			if e.TelegramID == telegramID {
				suffix = " ← вы"
			}
			lines = append(lines, fmt.Sprintf(
				"%d. [Партнёр #%d](tg://user?id=%d) — %d дней%s",
				i+1, e.PartnerNumber, e.TelegramID, e.ReferralEarnedDays, suffix,
			))
		}

		if myPosition > referralTopSize {
			lines = append(lines, "", fmt.Sprintf(
				"Ваше место: #%d (%d дней)", myPosition, leaderboard[myPosition-1].ReferralEarnedDays,
			))
		}

		text = strings.Join(lines, "\n")
	}

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("« Назад", "referral"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ParseMode = tgbotapi.ModeMarkdown
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send referral_top message: %v", err)
	}
}

// sendTrialOffer sends the trial-eligibility reminder with a button that
// opens the trial channel directly, so subscribing doesn't require typing
// b.cfg.TrialChannel's @username in manually.
func (b *Bot) sendTrialOffer(chatID int64) {
	text := fmt.Sprintf(
		"🎁 Получите 3 дня бесплатно — подпишитесь на канал %s и нажмите /start снова",
		b.cfg.TrialChannel,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("Подписаться", "https://t.me/oxyproxytg"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send trial offer: %v", err)
	}
}

// handleSubscribe takes telegramID/chatID directly, not *tgbotapi.Message —
// same reason as handleStart: this also needs to run from the "pay" deep
// link inside handleStart, which no longer has a real incoming message to
// pass along by that point.
func (b *Bot) handleSubscribe(telegramID, chatID int64) {
	// Payment moved to the personal cabinet — see web/handler.go's payment
	// flow. The bot-side flow below (sendPaymentMethodChoice and everything
	// it leads to) is kept commented out, not deleted, in case it's needed
	// again.
	// b.sendPaymentMethodChoice(chatID)

	link := b.cabinetLink(telegramID)
	text := fmt.Sprintf("💳 Оплата доступна в личном кабинете\n\n👉 %s", link)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("🔐 Личный кабинет", link),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send subscribe message: %v", err)
	}
}

// cabinetLink returns telegramID's current personal-cabinet link, or just
// the bare domain if they have no account yet or no live token — e.g. they
// ran /subscribe without ever running /start first. Doesn't create an
// account or mint a fresh token itself: /start already owns that (and
// regenerating here too would invalidate a link /start had just sent, if
// this runs right after it via the "pay" deep link).
func (b *Bot) cabinetLink(telegramID int64) string {
	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil || user == nil || user.Token == "" {
		return b.cfg.Domain
	}
	return fmt.Sprintf("%s/lk/%s", b.cfg.Domain, user.Token)
}

// tariffsLink returns telegramID's cabinet tariffs page, or just the bare
// domain if they have no account yet or no live token — same fallback as
// cabinetLink, used by handleStatus's "Продлить" button.
func (b *Bot) tariffsLink(telegramID int64) string {
	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil || user == nil || user.Token == "" {
		return b.cfg.Domain
	}
	return fmt.Sprintf("%s/lk/%s/tariffs", b.cfg.Domain, user.Token)
}

// sendPaymentMethodChoice is step 1 of the payment flow: show the tariff
// grid and let the user pick how they'll pay, before a tariff is chosen.
//
// func (b *Bot) sendPaymentMethodChoice(chatID int64) {
// 	keyboard := tgbotapi.NewInlineKeyboardMarkup(
// 		tgbotapi.NewInlineKeyboardRow(
// 			tgbotapi.NewInlineKeyboardButtonData("💎 Крипта", "pgw_method_crypto"),
// 		),
// 		tgbotapi.NewInlineKeyboardRow(
// 			tgbotapi.NewInlineKeyboardButtonData("🏦 СБП", "pgw_method_sbp"),
// 		),
// 		tgbotapi.NewInlineKeyboardRow(
// 			tgbotapi.NewInlineKeyboardButtonData("💳 Карта", "pgw_method_card"),
// 		),
// 	)
//
// 	text := fmt.Sprintf(
// 		"💳 *Оформление подписки*\n\n"+
// 			"1 мес — %d₽\n"+
// 			"3 мес — %d₽ (%d₽/мес)\n"+
// 			"6 мес — %d₽ (%d₽/мес)\n"+
// 			"12 мес — %d₽ (%d₽/мес)\n\n"+
// 			"Выберите способ оплаты:",
// 		payment.Price1Month,
// 		payment.Price3Month, payment.PerMonthPrice(3),
// 		payment.Price6Month, payment.PerMonthPrice(6),
// 		payment.Price12Month, payment.PerMonthPrice(12),
// 	)
//
// 	reply := tgbotapi.NewMessage(chatID, text)
// 	reply.ParseMode = tgbotapi.ModeMarkdown
// 	reply.ReplyMarkup = keyboard
// 	if _, err := b.api.Send(reply); err != nil {
// 		log.Printf("bot: send payment method choice: %v", err)
// 	}
// }

// handleStatus takes telegramID/chatID directly, not *tgbotapi.Message —
// same reason as handleStart: the "📊 Статус" button on /start triggers
// this from a callback, which has no real incoming message of the user's
// own to pass along.
func (b *Bot) handleStatus(telegramID, chatID int64) {
	// TEMP: "coming soon" stub — remove this block to re-enable the real
	// handler below when launching.
	// b.send(chatID, fmt.Sprintf("📊 Статус подписки будет доступен после запуска.\n\nКанал - %s\nПоддержка - %s", b.cfg.TrialChannel, b.cfg.Support))
	// return

	tariffsLink := b.tariffsLink(telegramID)

	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil {
		log.Printf("bot: get user %d: %v", telegramID, err)
		b.sendWithBackButton(chatID, "⚠️ Произошла ошибка, попробуйте позже.", false, tariffsLink)
		return
	}

	if user == nil {
		b.sendWithBackButton(chatID, "❌ *Подписка не активна*\n\n/subscribe — оплатить", true, tariffsLink)
		return
	}

	if text, ok := trialNotice(user); ok {
		b.sendWithBackButton(chatID, text, false, tariffsLink)
		return
	}

	if !user.IsActive() {
		b.sendWithBackButton(chatID, "❌ *Подписка не активна*\n\n/subscribe — оплатить", true, tariffsLink)
		return
	}

	text := fmt.Sprintf(
		"✅ *Подписка активна до %s* (осталось %d дн.)",
		user.ExpiresAt.Format("02.01.2006"), user.DaysLeft(),
	)
	if user.SubscriptionID != "" {
		text += "\nАвтопродление: активно"
	}
	b.sendWithBackButton(chatID, text, true, tariffsLink)
}

// trialNotice reports the trial-specific message to show for user, if any
// applies right now: their trial ran out, or it's still active but less
// than 24h remain. ok is false if there's nothing trial-specific to say
// (never claimed a trial, or plenty of time/a paid subscription left).
func trialNotice(user *db.User) (text string, ok bool) {
	if !user.TrialUsed {
		return "", false
	}
	if !user.IsActive() {
		return "❌ Пробный период закончился. /subscribe — оплатить подписку", true
	}
	if time.Until(user.ExpiresAt) < 24*time.Hour {
		return "‼️ Сегодня последний день пробного периода. /subscribe — продлить подписку", true
	}
	return "", false
}

// isChannelMember reports whether telegramID currently belongs to the
// trial-gating channel (b.cfg.TrialChannel). Requires the bot account to be
// an admin of that channel — Telegram's getChatMember only answers channel
// membership queries for chats the bot administers.
func (b *Bot) isChannelMember(telegramID int64) (bool, error) {
	member, err := b.api.GetChatMember(tgbotapi.GetChatMemberConfig{
		ChatConfigWithUser: tgbotapi.ChatConfigWithUser{
			SuperGroupUsername: b.cfg.TrialChannel,
			UserID:             telegramID,
		},
	})
	if err != nil {
		return false, err
	}
	switch member.Status {
	case "creator", "administrator", "member", "restricted":
		return true, nil
	default:
		return false, nil
	}
}

func (b *Bot) handlePrivacy(msg *tgbotapi.Message) {
	text := fmt.Sprintf("🔒 Политика конфиденциальности Oxygen Proxy:\n\n%s/privacy", b.cfg.Domain)
	b.send(msg.Chat.ID, text)
}

func (b *Bot) handleTerms(msg *tgbotapi.Message) {
	// site/terms.html is served directly by nginx as a static file, not by
	// this backend — it belongs on the marketing site's (Cloudflare-fronted)
	// domain, not the cabinet/API's direct one. See Config.WebsiteDomain.
	text := fmt.Sprintf("📄 Пользовательское соглашение Oxygen Proxy:\n\n%s/terms.html", b.cfg.WebsiteDomain)
	b.send(msg.Chat.ID, text)
}

func (b *Bot) handleInstruction(msg *tgbotapi.Message) {
	text := fmt.Sprintf("📱 Инструкция по установке: %s/instruction", b.cfg.Domain)
	b.send(msg.Chat.ID, text)
}

func (b *Bot) handleCallback(cb *tgbotapi.CallbackQuery) {
	ack := tgbotapi.NewCallback(cb.ID, "")
	if _, err := b.api.Request(ack); err != nil {
		log.Printf("bot: ack callback: %v", err)
	}

	// Pressing ANY button — "« Назад" included — cancels a pending "enter
	// your code" prompt, so a later, unrelated plain-text message (e.g.
	// after navigating away) never gets misread as a promo code attempt.
	// The "promo_prompt" case below re-sets this fresh if that's what was
	// actually pressed.
	b.consumeAwaitingPromo(cb.From.ID)

	switch cb.Data {
	case "help":
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("« Назад", "start"),
			),
		)
		reply := tgbotapi.NewMessage(cb.Message.Chat.ID,
			"⚙️ По вопросам работы сервиса: @antonio1_montana1\n"+
				"💼 По важным вопросам: @hanlaevm5\n\n"+
				"Доступные команды:\n"+
				"/start — личный кабинет\n"+
				"/subscribe — подписка\n"+
				"/status — статус\n"+
				"/instruction — инструкция по установке\n"+
				"/referral — партнёрская программа\n"+
				"/privacy — политика конфиденциальности\n"+
				"/terms — пользовательское соглашение")
		reply.ReplyMarkup = keyboard
		if _, err := b.api.Send(reply); err != nil {
			log.Printf("bot: send help message: %v", err)
		}
	case "status":
		b.handleStatus(cb.From.ID, cb.Message.Chat.ID)
	case "start":
		b.handleStart(cb.From.ID, cb.Message.Chat.ID, "")
	case "referral":
		b.handleReferral(cb.From.ID, cb.Message.Chat.ID)
	case "my_referrals":
		b.handleMyReferrals(cb.From.ID, cb.Message.Chat.ID)
	case "referral_top":
		b.handleReferralTop(cb.From.ID, cb.Message.Chat.ID)
	case "copy_ref":
		// Plain text, not sendMarkdown: Telegram auto-links a bare URL in
		// plain messages regardless of parse mode, so this doesn't need
		// ParseMode at all — and the link contains underscores
		// (oxy_proxybot, ref_<id>), which legacy Markdown would otherwise
		// parse as an italic delimiter pair, splitting the link's own text.
		link := b.referralLink(cb.From.ID)
		text := fmt.Sprintf("📋 Ваша партнёрская ссылка:\n\n%s", link)

		// t.me/share/url is Telegram's own share-sheet link — opening it
		// (in Telegram or a browser) brings up Telegram's native forward
		// picker with url/text pre-filled. There's no bot-triggerable
		// native share dialog otherwise; this is the standard workaround.
		shareURL := fmt.Sprintf(
			"https://t.me/share/url?url=%s&text=%s",
			url.QueryEscape(link), url.QueryEscape("Присоединяйся к Oxy Proxy 🎁"),
		)

		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonURL("Поделиться", shareURL),
			),
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("« Назад", "start"),
			),
		)

		reply := tgbotapi.NewMessage(cb.Message.Chat.ID, text)
		reply.ReplyMarkup = keyboard
		if _, err := b.api.Send(reply); err != nil {
			log.Printf("bot: send copy_ref message: %v", err)
		}
	// Payment moved to the personal cabinet — these callbacks (and the
	// functions/parsers they call) are kept commented out, not deleted, in
	// case the bot-side payment flow is needed again.
	// case "subscribe":
	// 	b.sendPaymentMethodChoice(cb.Message.Chat.ID)
	// case "pgw_method_crypto":
	// 	b.sendPlategaTariffs(cb.Message.Chat.ID, "crypto")
	// case "pgw_method_sbp":
	// 	b.sendPlategaTariffs(cb.Message.Chat.ID, "sbp")
	// case "pgw_method_card":
	// 	b.sendPlategaTariffs(cb.Message.Chat.ID, "card")
	// // Kept as a fallback, still reachable only if something links to it
	// // directly (see payment.CryptoBotAPI) — the main /subscribe flow above
	// // now goes through Platega for all three methods, including crypto.
	// case "crypto_asset_usdt":
	// 	b.sendCryptoTariffsForAsset(cb.Message.Chat.ID, payment.AssetUSDT)
	// case "crypto_asset_ton":
	// 	b.sendCryptoTariffsForAsset(cb.Message.Chat.ID, payment.AssetTON)
	// case "crypto_asset_btc":
	// 	b.sendCryptoTariffsForAsset(cb.Message.Chat.ID, payment.AssetBTC)
	case "autorenew_no":
		b.send(cb.Message.Chat.ID, "Хорошо, автопродление не подключено. Управлять подпиской можно в личном кабинете.")
	case "reset_token_confirm":
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("✅ Да, сбросить", "reset_token_do"),
				tgbotapi.NewInlineKeyboardButtonData("« Отмена", "start"),
			),
		)
		reply := tgbotapi.NewMessage(cb.Message.Chat.ID,
			"⚠️ Это аннулирует текущую ссылку личного кабинета и ссылку подписки — если она уже "+
				"добавлена в Happ или другое приложение, там нужно будет заменить её на новую. Продолжить?")
		reply.ReplyMarkup = keyboard
		if _, err := b.api.Send(reply); err != nil {
			log.Printf("bot: send reset confirmation: %v", err)
		}
	case "reset_token_do":
		token, err := b.db.RegenerateToken(cb.From.ID)
		if err != nil {
			log.Printf("bot: reset token for %d: %v", cb.From.ID, err)
			b.send(cb.Message.Chat.ID, "⚠️ Произошла ошибка, попробуйте позже.")
			return
		}
		b.send(cb.Message.Chat.ID, "✅ Ссылка сброшена.")
		b.sendCabinetLinkMessage(cb.Message.Chat.ID, token)
	case "promo_prompt":
		b.markAwaitingPromo(cb.From.ID)
		reply := tgbotapi.NewMessage(cb.Message.Chat.ID, "Введите промокод:")
		reply.ReplyMarkup = backToMenuKeyboard()
		if _, err := b.api.Send(reply); err != nil {
			log.Printf("bot: send promo code prompt: %v", err)
		}
	case "grpc_update_ack":
		telegramID := cb.From.ID
		if err := b.db.MarkGrpcUpdateNotified(telegramID); err != nil {
			log.Printf("bot: mark grpc update notified for %d: %v", telegramID, err)
		}
		user, err := b.db.GetByTelegramID(telegramID)
		if err != nil || user == nil {
			log.Printf("bot: reload user %d after grpc update ack: %v", telegramID, err)
			b.send(cb.Message.Chat.ID, "⚠️ Произошла ошибка, попробуйте позже.")
			return
		}
		// payArg "" — an acknowledgement isn't a fresh /start deep link, so
		// there's no ?start=pay argument to carry through here.
		b.continueStartForExistingUser(telegramID, cb.Message.Chat.ID, user, "")
	default:
		// if months, asset, ok := parseCryptoTariffCallback(cb.Data); ok {
		// 	b.createCryptoInvoice(cb.Message.Chat.ID, cb.From.ID, months, asset)
		// 	return
		// }
		// if method, months, ok := parsePlategaTariffCallback(cb.Data); ok {
		// 	b.createPlategaPayment(cb.Message.Chat.ID, cb.From, method, months)
		// 	return
		// }
		if months, ok := parseAutoRenewYesCallback(cb.Data); ok {
			b.createPlategaSubscription(cb.Message.Chat.ID, cb.From, months)
		}
	}
}

// Everything below, down to SendActivationNotification, is the bot-side
// payment flow (tariff selection, Platega, CryptoBot) — disabled now that
// payment lives only in the personal cabinet (see handleSubscribe). Kept
// commented out, not deleted, in case it's needed again.
//
// parseCryptoTariffCallback parses "crypto_{months}_{asset}" callback data
// (e.g. "crypto_3_usdt") produced by sendCryptoTariffsForAsset into the
// chosen tariff and asset ticker.
//
// func parseCryptoTariffCallback(data string) (months int, asset string, ok bool) {
// 	rest, found := strings.CutPrefix(data, "crypto_")
// 	if !found {
// 		return 0, "", false
// 	}
// 	parts := strings.SplitN(rest, "_", 2)
// 	if len(parts) != 2 {
// 		return 0, "", false
// 	}
// 	months, err := strconv.Atoi(parts[0])
// 	if err != nil {
// 		return 0, "", false
// 	}
// 	asset, ok = payment.NormalizeAsset(parts[1])
// 	if !ok {
// 		return 0, "", false
// 	}
// 	return months, asset, true
// }
//
// sendCryptoAssetChoice is step 1 of paying with crypto: let the user pick
// which currency they'll settle the invoice in before showing tariffs.
// func (b *Bot) sendCryptoAssetChoice(chatID int64) {
// 	keyboard := tgbotapi.NewInlineKeyboardMarkup(
// 		tgbotapi.NewInlineKeyboardRow(
// 			tgbotapi.NewInlineKeyboardButtonData("💎 USDT", "crypto_asset_usdt"),
// 		),
// 		tgbotapi.NewInlineKeyboardRow(
// 			tgbotapi.NewInlineKeyboardButtonData("💎 TON", "crypto_asset_ton"),
// 		),
// 		tgbotapi.NewInlineKeyboardRow(
// 			tgbotapi.NewInlineKeyboardButtonData("💎 BTC", "crypto_asset_btc"),
// 		),
// 	)

//		reply := tgbotapi.NewMessage(chatID, "💎 *Оплата криптовалютой*\n\nВыберите валюту:")
//		reply.ParseMode = tgbotapi.ModeMarkdown
//		reply.ReplyMarkup = keyboard
//		if _, err := b.api.Send(reply); err != nil {
//			log.Printf("bot: send crypto asset choice: %v", err)
//		}
//	}
//
// sendCryptoTariffsForAsset is step 2: show tariffs priced in rubles with
// an approximate amount in the already-chosen asset next to each.
//
//	func (b *Bot) sendCryptoTariffsForAsset(chatID int64, asset string) {
//		assetLower := strings.ToLower(asset)
//
//		button := func(months int) tgbotapi.InlineKeyboardButton {
//			price := payment.Prices[months]
//			text := fmt.Sprintf("%d мес — %d₽", months, price)
//			if approx, err := payment.GetCryptoPrice(months, asset); err == nil {
//				text = fmt.Sprintf("%d мес — %d₽ (~%s %s)", months, price, approx, asset)
//			}
//			return tgbotapi.NewInlineKeyboardButtonData(text, fmt.Sprintf("crypto_%d_%s", months, assetLower))
//		}
//
//		keyboard := tgbotapi.NewInlineKeyboardMarkup(
//			tgbotapi.NewInlineKeyboardRow(button(1)),
//			tgbotapi.NewInlineKeyboardRow(button(3)),
//			tgbotapi.NewInlineKeyboardRow(button(6)),
//			tgbotapi.NewInlineKeyboardRow(button(12)),
//		)
//
//		reply := tgbotapi.NewMessage(chatID, fmt.Sprintf("💎 *Оплата %s*\n\nВыберите тариф:", asset))
//		reply.ParseMode = tgbotapi.ModeMarkdown
//		reply.ReplyMarkup = keyboard
//		if _, err := b.api.Send(reply); err != nil {
//			log.Printf("bot: send crypto tariffs for %s: %v", asset, err)
//		}
//	}
//
//	func (b *Bot) createCryptoInvoice(chatID, telegramID int64, months int, asset string) {
//		payURL, err := b.cryptoBot.CreateInvoice(telegramID, months, asset)
//		if err != nil {
//			log.Printf("bot: create invoice for %d (%d мес., %s): %v", telegramID, months, asset, err)
//			b.send(chatID, "⚠️ Не удалось создать счёт на оплату. Попробуйте позже.")
//			return
//		}
//
//		approx, err := payment.GetCryptoPrice(months, asset)
//		if err != nil {
//			log.Printf("bot: get crypto price for %d мес./%s: %v", months, asset, err)
//			approx = "—"
//		}
//
//		text := fmt.Sprintf(
//			"💎 *Оплата %s*\n\n"+
//				"Тариф: %d мес. — %d₽\n"+
//				"К оплате: %s %s\n\n"+
//				"👉 %s\n\n"+
//				"После оплаты подписка активируется автоматически.",
//			asset, months, payment.Prices[months], approx, asset, payURL,
//		)
//		b.sendMarkdown(chatID, text)
//	}
//
// plategaMethodLabels are the display labels for each Platega payment
// method, shared between the tariff-selection message and the final
// payment message.
//
//	var plategaMethodLabels = map[string]string{
//		"crypto": "💎 Крипта",
//		"sbp":    "🏦 СБП",
//		"card":   "💳 Карта",
//	}
//
// parsePlategaTariffCallback parses "pgw_pay_{method}_{months}" callback
// data (e.g. "pgw_pay_sbp_3") produced by sendPlategaTariffs into the
// chosen method and tariff.
//
//	func parsePlategaTariffCallback(data string) (method string, months int, ok bool) {
//		rest, found := strings.CutPrefix(data, "pgw_pay_")
//		if !found {
//			return "", 0, false
//		}
//		parts := strings.SplitN(rest, "_", 2)
//		if len(parts) != 2 {
//			return "", 0, false
//		}
//		method = parts[0]
//		if _, known := plategaMethodLabels[method]; !known {
//			return "", 0, false
//		}
//		months, err := strconv.Atoi(parts[1])
//		if err != nil {
//			return "", 0, false
//		}
//		if _, ok := payment.Prices[months]; !ok {
//			return "", 0, false
//		}
//		return method, months, true
//	}
//
// sendPlategaTariffs is step 2 of the Platega flow: show tariffs for the
// already-chosen payment method.
//
//	func (b *Bot) sendPlategaTariffs(chatID int64, method string) {
//		button := func(months int) tgbotapi.InlineKeyboardButton {
//			price := payment.Prices[months]
//			text := fmt.Sprintf("%d мес — %d₽", months, price)
//			return tgbotapi.NewInlineKeyboardButtonData(text, fmt.Sprintf("pgw_pay_%s_%d", method, months))
//		}
//
//		keyboard := tgbotapi.NewInlineKeyboardMarkup(
//			tgbotapi.NewInlineKeyboardRow(button(1)),
//			tgbotapi.NewInlineKeyboardRow(button(3)),
//			tgbotapi.NewInlineKeyboardRow(button(6)),
//			tgbotapi.NewInlineKeyboardRow(button(12)),
//		)
//
//		reply := tgbotapi.NewMessage(chatID, fmt.Sprintf("%s\n\nВыберите тариф:", plategaMethodLabels[method]))
//		reply.ParseMode = tgbotapi.ModeMarkdown
//		reply.ReplyMarkup = keyboard
//		if _, err := b.api.Send(reply); err != nil {
//			log.Printf("bot: send platega tariffs for %s: %v", method, err)
//		}
//	}
//
// plategaReturnURLs builds the return/failedUrl Platega sends the payer
// back to after paying (or cancelling) — their personal cabinet if we know
// their current token, otherwise the bare domain.
func (b *Bot) plategaReturnURLs(telegramID int64) (returnURL, failURL string) {
	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil || user == nil || user.Token == "" {
		return b.cfg.Domain, b.cfg.Domain
	}
	link := fmt.Sprintf("%s/lk/%s", b.cfg.Domain, user.Token)
	return link, link
}

// createPlategaPayment is step 3: open the Platega payment and send the
// user its URL. The transaction is recorded via db.SavePlategaPayment so
// the web handler's webhook (which carries only the transaction ID, no
// metadata of ours) can attribute it back to this user and tariff.
//
//	func (b *Bot) createPlategaPayment(chatID int64, from *tgbotapi.User, method string, months int) {
//		methodCode, ok := payment.PlategaMethodCodeForName(method)
//		if !ok {
//			b.send(chatID, "⚠️ Неизвестный способ оплаты.")
//			return
//		}
//
//		price := payment.Prices[months]
//		payload := fmt.Sprintf("%d|%d", from.ID, months)
//		returnURL, failURL := b.plategaReturnURLs(from.ID)
//
//		transactionID, payURL, err := b.platega.CreatePayment(
//			methodCode, price, "RUB",
//			fmt.Sprintf("Oxy Proxy — %d мес.", months),
//			returnURL, failURL, payload,
//			strconv.FormatInt(from.ID, 10), plategaUserName(from),
//		)
//		if err != nil {
//			log.Printf("bot: create platega payment for %d (%d мес., %s): %v", from.ID, months, method, err)
//			b.send(chatID, "⚠️ Не удалось создать платёж. Попробуйте позже.")
//			return
//		}
//
//		if err := b.db.SavePlategaPayment(transactionID, from.ID, months); err != nil {
//			log.Printf("bot: save platega payment %s: %v", transactionID, err)
//			b.send(chatID, "⚠️ Не удалось создать платёж. Попробуйте позже.")
//			return
//		}
//
//		text := fmt.Sprintf(
//			"%s\n\n"+
//				"Тариф: %d мес. — %d₽\n\n"+
//				"👉 %s\n\n"+
//				"После оплаты подписка активируется автоматически."+
//				"Не забудьте скопировать конфиг в личном кабинете и вставить в ios приложение",
//			plategaMethodLabels[method], months, price, payURL,
//		)
//		b.sendMarkdown(chatID, text)
//	}
//
// parseAutoRenewYesCallback parses "autorenew_yes_{months}" callback data
// produced by OfferAutoRenew into the tariff to bill on each future charge.
func parseAutoRenewYesCallback(data string) (months int, ok bool) {
	rest, found := strings.CutPrefix(data, "autorenew_yes_")
	if !found {
		return 0, false
	}
	months, err := strconv.Atoi(rest)
	if err != nil {
		return 0, false
	}
	if _, ok := payment.Prices[months]; !ok {
		return 0, false
	}
	return months, true
}

// plategaUserName picks the best available display name to send Platega as
// metadata, falling back to a stable placeholder if Telegram gave us
// neither a username nor a first name.
func plategaUserName(from *tgbotapi.User) string {
	if from.UserName != "" {
		return from.UserName
	}
	if from.FirstName != "" {
		return from.FirstName
	}
	return fmt.Sprintf("user_%d", from.ID)
}

// createPlategaSubscription is called when the user answers "Да" to the
// post-payment auto-renew offer: opens a recurring Platega subscription
// (always via PlategaMethodSubscription — SBP/crypto don't support
// recurring charges, only cards do) and stores its ID so future charge
// webhooks and /status can find it.
//
// There's nothing to "cancel" on the one-time payment that triggered this
// offer — it already confirmed, and Platega has no cancel lifecycle for a
// CONFIRMED one-time transaction, only for a subscription (see
// PlategaAPI.CancelSubscription). The one-time payment and the new
// subscription are independent from here on.
func (b *Bot) createPlategaSubscription(chatID int64, from *tgbotapi.User, months int) {
	price := payment.Prices[months]
	payload := fmt.Sprintf("%d|%d", from.ID, months)
	returnURL, failURL := b.plategaReturnURLs(from.ID)

	subscriptionID, redirectURL, err := b.platega.CreateSubscription(
		payment.PlategaMethodSubscription, price, "RUB",
		fmt.Sprintf("Oxy Proxy — автопродление %d мес.", months),
		returnURL, failURL, payload,
		strconv.FormatInt(from.ID, 10), plategaUserName(from),
		payment.IntervalMonth,
	)
	if err != nil {
		log.Printf("bot: create platega subscription for %d (%d мес.): %v", from.ID, months, err)
		b.send(chatID, "⚠️ Не удалось подключить автопродление. Попробуйте позже в личном кабинете.")
		return
	}

	if err := b.db.SetSubscriptionID(from.ID, subscriptionID); err != nil {
		log.Printf("bot: save subscription id for %d: %v", from.ID, err)
		b.send(chatID, "⚠️ Не удалось подключить автопродление. Попробуйте позже в личном кабинете.")
		return
	}

	b.send(chatID, fmt.Sprintf(
		"Осталось подтвердить автопродление — перейдите по ссылке:\n\n👉 %s",
		redirectURL,
	))
}

// NotifyReferralBonus tells a referrer their bonus days were just credited,
// after one of their referrals made their first real payment (see
// db.CreditReferralForPayment, called from web.Handler.afterPaymentActivation
// — this is the only place that calls NotifyReferralBonus). Implements
// web.Notifier.
func (b *Bot) NotifyReferralBonus(telegramID int64, days int) error {
	text := fmt.Sprintf(
		"🎁 Ваш партнёр оплатил подписку!\nНачислено %d дней!",
		days,
	)
	_, err := b.api.Send(tgbotapi.NewMessage(telegramID, text))
	return err
}

// NotifyReferredBonus tells a referred user their own welcome bonus days
// were just credited, on their first real payment (see
// db.CreditReferralForPayment, called from web.Handler.afterPaymentActivation
// — the only place that calls NotifyReferredBonus). Implements web.Notifier.
func (b *Bot) NotifyReferredBonus(userID int64, days int) error {
	text := fmt.Sprintf("🎁 Вам начислено %d бонусных дней за первую оплату!", days)
	_, err := b.api.Send(tgbotapi.NewMessage(userID, text))
	return err
}

// SendActivationNotification tells the user their payment went through and
// the subscription is now active, so they don't have to check the cabinet
// themselves. userID is the Telegram user ID, which doubles as the chat ID
// for their private chat with the bot.
func (b *Bot) SendActivationNotification(userID int64, amount, months int, ref string, expiresAt time.Time) error {
	text := fmt.Sprintf(
		"🎉 Оплата прошла успешно\n"+
			"*Поступил платёж %d₽* (%s)\n\n"+
			"Тариф: %d мес.\n"+
			"Ваш аккаунт активирован!\n"+
			"Подписка активна до %s\n\n"+
			"Оставайтесь с нами — кислород будет всегда 🤍",
		amount, ref, months, expiresAt.Format("02.01.2006"),
	)

	msg := tgbotapi.NewMessage(userID, text)
	msg.ParseMode = tgbotapi.ModeMarkdown
	_, err := b.api.Send(msg)
	return err
}

// SendAdminAlert delivers a monitoring/security alert straight to
// cfg.AdminTelegramID — implements admin.Alerter, so the admin package's
// monitoring goroutine and security middleware can notify the operator
// without importing the bot package. A zero AdminTelegramID (not
// configured) is treated as "alerts disabled", not an error, since a
// freshly deployed server with no admin_telegram_id set shouldn't crash
// the monitoring loop.
func (b *Bot) SendAdminAlert(text string) error {
	if b.cfg.AdminTelegramID == 0 {
		return nil
	}
	msg := tgbotapi.NewMessage(b.cfg.AdminTelegramID, "🚨 "+text)
	msg.ParseMode = tgbotapi.ModeMarkdown
	_, err := b.api.Send(msg)
	return err
}

// OfferAutoRenew asks the user, right after a one-time payment confirms,
// whether they'd like to switch to Platega recurring billing for future
// renewals. Implements web.Notifier.
func (b *Bot) OfferAutoRenew(userID int64, months int) error {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("✅ Да", fmt.Sprintf("autorenew_yes_%d", months)),
			tgbotapi.NewInlineKeyboardButtonData("❌ Нет", "autorenew_no"),
		),
	)

	msg := tgbotapi.NewMessage(userID, "🔁 Включить автопродление?")
	msg.ReplyMarkup = keyboard
	_, err := b.api.Send(msg)
	return err
}

func (b *Bot) send(chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	if _, err := b.api.Send(msg); err != nil {
		log.Printf("bot: send message: %v", err)
	}
}

func (b *Bot) sendMarkdown(chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = tgbotapi.ModeMarkdown
	if _, err := b.api.Send(msg); err != nil {
		log.Printf("bot: send message: %v", err)
	}
}

// sendWithBackButton sends text with a "Продлить" button (opening the
// cabinet's tariffs page) next to the same "« Назад" button back to /start
// that the help screen uses. Used only by handleStatus, on every branch —
// whether or not a subscription is currently active, there should always
// be a way to pay right from the status screen.
func (b *Bot) sendWithBackButton(chatID int64, text string, markdown bool, tariffsLink string) {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("Продлить", tariffsLink),
			tgbotapi.NewInlineKeyboardButtonData("« Назад", "start"),
		),
	)

	msg := tgbotapi.NewMessage(chatID, text)
	if markdown {
		msg.ParseMode = tgbotapi.ModeMarkdown
	}
	msg.ReplyMarkup = keyboard
	if _, err := b.api.Send(msg); err != nil {
		log.Printf("bot: send message: %v", err)
	}
}
