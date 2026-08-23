package bot

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"golang.org/x/net/proxy"

	"oxy/db"
	"oxy/payment"
	"oxy/wg"
)

// referralBonusDays is credited to a referrer's subscription (see
// db.CreditReferral) once one of their referrals completes: subscribes to
// the trial channel and starts the bot (see handleStart's trial-grant
// branch, referral parsing in parseReferralArg).
const referralBonusDays = 10

// socks5ProxyAddr is the local SOCKS5 proxy the bot uses to reach the
// Telegram Bot API (api.telegram.org is blocked without it from the ENTRY
// server).
const socks5ProxyAddr = "127.0.0.1:1080"

// Config holds everything the bot needs that comes from config.yaml.
type Config struct {
	Token             string
	Domain            string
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
		api:       api,
		db:        database,
		wg:        wgManager,
		cfg:       cfg,
		cryptoBot: payment.NewCryptoBotAPI(cfg.CryptoBotToken),
		platega:   payment.NewPlategaAPI(cfg.PlategaMerchantID, cfg.PlategaSecret),
	}, nil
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
		switch {
		case update.Message != nil && update.Message.IsCommand():
			b.handleCommand(update.Message)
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
	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil {
		log.Printf("bot: get user %d: %v", telegramID, err)
		b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
		return
	}

	var token string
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
		token = user.Token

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
	} else {
		// Каждый /start выпускает новую ссылку в кабинет и сразу гасит
		// предыдущую — старая переставала бы открываться.
		token, err = b.db.RegenerateToken(telegramID)
		if err != nil {
			log.Printf("bot: regenerate token for %d: %v", telegramID, err)
			b.send(chatID, "⚠️ Произошла ошибка, попробуйте позже.")
			return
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

				// This is the one point where "referred, subscribed to the
				// channel, started the bot" is all simultaneously true for
				// the first time — piggybacking on the trial grant's own
				// one-time gate (guarded above by !user.TrialUsed) means the
				// referrer can't be credited twice for the same referral.
				if user.ReferredBy != "" {
					if referrerID, err := strconv.ParseInt(user.ReferredBy, 10, 64); err != nil {
						log.Printf("bot: parse referred_by %q for %d: %v", user.ReferredBy, telegramID, err)
					} else if err := b.db.CreditReferral(referrerID, referralBonusDays); err != nil {
						log.Printf("bot: credit referral for %d (referrer %d): %v", telegramID, referrerID, err)
					} else {
						b.send(referrerID, fmt.Sprintf(
							"🎁 Ваш реферал подписался на канал и запустил бота — начислено +%d дней подписки!",
							referralBonusDays,
						))
					}
				}

				b.send(chatID, fmt.Sprintf(
					"🎉 Вам активирован бесплатный пробный период на 3 дня! Подписка активна до %s (МСК).",
					trialExpiresAt.Format("02.01.2006 15:04"),
				))
			}
		}

		if text, ok := trialNotice(user); ok {
			b.send(chatID, text)
		}
	}

	link := fmt.Sprintf("%s/lk/%s", b.cfg.Domain, token)
	text := fmt.Sprintf(
		"Для входа в личный кабинет Oxy Proxy перейдите по ссылке ниже. \n(Ссылка действует ограниченное время, "+
			"при необходимости получите новую ссылку, нажав на кнопку\n "+"\"🔐 Личный кабинет\")\n\n"+
			"👉 %s 👈",
		link,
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
			tgbotapi.NewInlineKeyboardButtonData("🎁 Реферальная программа", "referral"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send start message: %v", err)
	}

	// Диплинк из веб-кабинета (https://t.me/bot?start=pay) — оплата теперь
	// только в личном кабинете, поэтому здесь просто указываем на это же
	// сообщение с редиректом, а не открываем выбор способа оплаты.
	if payArg == "pay" {
		b.handleSubscribe(telegramID, chatID)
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
// Реферальная программа" button on /start triggers this from a callback,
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
		"🎁 *Реферальная программа*\n\n"+
			"За каждого друга, который перейдёт по вашей ссылке, подпишется на канал и запустит бота, вы получаете "+
			"+%d дней подписки.\n\n"+
			"Ваша ссылка:\n%s\n\n"+
			"Заработано дней: %d",
		referralBonusDays, link, user.ReferralEarnedDays,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("Условия", fmt.Sprintf("%s/referral", b.cfg.Domain)),
			tgbotapi.NewInlineKeyboardButtonData("Моя ссылка", "copy_ref"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("« Назад", "start"),
		),
	)

	reply := tgbotapi.NewMessage(chatID, text)
	reply.ParseMode = tgbotapi.ModeMarkdown
	reply.ReplyMarkup = keyboard
	if _, err := b.api.Send(reply); err != nil {
		log.Printf("bot: send referral message: %v", err)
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

	user, err := b.db.GetByTelegramID(telegramID)
	if err != nil {
		log.Printf("bot: get user %d: %v", telegramID, err)
		b.sendWithBackButton(chatID, "⚠️ Произошла ошибка, попробуйте позже.", false)
		return
	}

	if user == nil {
		b.sendWithBackButton(chatID, "❌ *Подписка не активна*\n\n/subscribe — оплатить", true)
		return
	}

	if text, ok := trialNotice(user); ok {
		b.sendWithBackButton(chatID, text, false)
		return
	}

	if !user.IsActive() {
		b.sendWithBackButton(chatID, "❌ *Подписка не активна*\n\n/subscribe — оплатить", true)
		return
	}

	text := fmt.Sprintf(
		"✅ *Подписка активна до %s* (осталось %d дн.)",
		user.ExpiresAt.Format("02.01.2006"), user.DaysLeft(),
	)
	if user.SubscriptionID != "" {
		text += "\nАвтопродление: активно"
	}
	b.sendWithBackButton(chatID, text, true)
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
	text := fmt.Sprintf("📄 Пользовательское соглашение Oxygen Proxy:\n\n%s/terms.html", b.cfg.Domain)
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
				"/referral — реферальная программа\n"+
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
	case "copy_ref":
		// There's no real "copy to clipboard" action a bot can trigger on
		// the user's device — this library predates Bot API 8.0's
		// copy_text button. Sending the link back wrapped in backticks is
		// the practical equivalent: every Telegram client renders inline
		// code as tap-to-copy.
		link := b.referralLink(cb.From.ID)
		b.sendMarkdown(cb.Message.Chat.ID, fmt.Sprintf("📋 Ваша реферальная ссылка:\n\n`%s`", link))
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
	// case "autorenew_no":
	// 	b.send(cb.Message.Chat.ID, "Хорошо, автопродление не подключено. Оформить его можно в любой момент через /subscribe.")
	default:
		// if months, asset, ok := parseCryptoTariffCallback(cb.Data); ok {
		// 	b.createCryptoInvoice(cb.Message.Chat.ID, cb.From.ID, months, asset)
		// 	return
		// }
		// if method, months, ok := parsePlategaTariffCallback(cb.Data); ok {
		// 	b.createPlategaPayment(cb.Message.Chat.ID, cb.From, method, months)
		// 	return
		// }
		// if months, ok := parseAutoRenewYesCallback(cb.Data); ok {
		// 	b.createPlategaSubscription(cb.Message.Chat.ID, cb.From, months)
		// }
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

// 	reply := tgbotapi.NewMessage(chatID, "💎 *Оплата криптовалютой*\n\nВыберите валюту:")
// 	reply.ParseMode = tgbotapi.ModeMarkdown
// 	reply.ReplyMarkup = keyboard
// 	if _, err := b.api.Send(reply); err != nil {
// 		log.Printf("bot: send crypto asset choice: %v", err)
// 	}
// }
//
// sendCryptoTariffsForAsset is step 2: show tariffs priced in rubles with
// an approximate amount in the already-chosen asset next to each.
//
// func (b *Bot) sendCryptoTariffsForAsset(chatID int64, asset string) {
// 	assetLower := strings.ToLower(asset)
//
// 	button := func(months int) tgbotapi.InlineKeyboardButton {
// 		price := payment.Prices[months]
// 		text := fmt.Sprintf("%d мес — %d₽", months, price)
// 		if approx, err := payment.GetCryptoPrice(months, asset); err == nil {
// 			text = fmt.Sprintf("%d мес — %d₽ (~%s %s)", months, price, approx, asset)
// 		}
// 		return tgbotapi.NewInlineKeyboardButtonData(text, fmt.Sprintf("crypto_%d_%s", months, assetLower))
// 	}
//
// 	keyboard := tgbotapi.NewInlineKeyboardMarkup(
// 		tgbotapi.NewInlineKeyboardRow(button(1)),
// 		tgbotapi.NewInlineKeyboardRow(button(3)),
// 		tgbotapi.NewInlineKeyboardRow(button(6)),
// 		tgbotapi.NewInlineKeyboardRow(button(12)),
// 	)
//
// 	reply := tgbotapi.NewMessage(chatID, fmt.Sprintf("💎 *Оплата %s*\n\nВыберите тариф:", asset))
// 	reply.ParseMode = tgbotapi.ModeMarkdown
// 	reply.ReplyMarkup = keyboard
// 	if _, err := b.api.Send(reply); err != nil {
// 		log.Printf("bot: send crypto tariffs for %s: %v", asset, err)
// 	}
// }
//
// func (b *Bot) createCryptoInvoice(chatID, telegramID int64, months int, asset string) {
// 	payURL, err := b.cryptoBot.CreateInvoice(telegramID, months, asset)
// 	if err != nil {
// 		log.Printf("bot: create invoice for %d (%d мес., %s): %v", telegramID, months, asset, err)
// 		b.send(chatID, "⚠️ Не удалось создать счёт на оплату. Попробуйте позже.")
// 		return
// 	}
//
// 	approx, err := payment.GetCryptoPrice(months, asset)
// 	if err != nil {
// 		log.Printf("bot: get crypto price for %d мес./%s: %v", months, asset, err)
// 		approx = "—"
// 	}
//
// 	text := fmt.Sprintf(
// 		"💎 *Оплата %s*\n\n"+
// 			"Тариф: %d мес. — %d₽\n"+
// 			"К оплате: %s %s\n\n"+
// 			"👉 %s\n\n"+
// 			"После оплаты подписка активируется автоматически.",
// 		asset, months, payment.Prices[months], approx, asset, payURL,
// 	)
// 	b.sendMarkdown(chatID, text)
// }
//
// plategaMethodLabels are the display labels for each Platega payment
// method, shared between the tariff-selection message and the final
// payment message.
//
// var plategaMethodLabels = map[string]string{
// 	"crypto": "💎 Крипта",
// 	"sbp":    "🏦 СБП",
// 	"card":   "💳 Карта",
// }
//
// parsePlategaTariffCallback parses "pgw_pay_{method}_{months}" callback
// data (e.g. "pgw_pay_sbp_3") produced by sendPlategaTariffs into the
// chosen method and tariff.
//
// func parsePlategaTariffCallback(data string) (method string, months int, ok bool) {
// 	rest, found := strings.CutPrefix(data, "pgw_pay_")
// 	if !found {
// 		return "", 0, false
// 	}
// 	parts := strings.SplitN(rest, "_", 2)
// 	if len(parts) != 2 {
// 		return "", 0, false
// 	}
// 	method = parts[0]
// 	if _, known := plategaMethodLabels[method]; !known {
// 		return "", 0, false
// 	}
// 	months, err := strconv.Atoi(parts[1])
// 	if err != nil {
// 		return "", 0, false
// 	}
// 	if _, ok := payment.Prices[months]; !ok {
// 		return "", 0, false
// 	}
// 	return method, months, true
// }
//
// sendPlategaTariffs is step 2 of the Platega flow: show tariffs for the
// already-chosen payment method.
//
// func (b *Bot) sendPlategaTariffs(chatID int64, method string) {
// 	button := func(months int) tgbotapi.InlineKeyboardButton {
// 		price := payment.Prices[months]
// 		text := fmt.Sprintf("%d мес — %d₽", months, price)
// 		return tgbotapi.NewInlineKeyboardButtonData(text, fmt.Sprintf("pgw_pay_%s_%d", method, months))
// 	}
//
// 	keyboard := tgbotapi.NewInlineKeyboardMarkup(
// 		tgbotapi.NewInlineKeyboardRow(button(1)),
// 		tgbotapi.NewInlineKeyboardRow(button(3)),
// 		tgbotapi.NewInlineKeyboardRow(button(6)),
// 		tgbotapi.NewInlineKeyboardRow(button(12)),
// 	)
//
// 	reply := tgbotapi.NewMessage(chatID, fmt.Sprintf("%s\n\nВыберите тариф:", plategaMethodLabels[method]))
// 	reply.ParseMode = tgbotapi.ModeMarkdown
// 	reply.ReplyMarkup = keyboard
// 	if _, err := b.api.Send(reply); err != nil {
// 		log.Printf("bot: send platega tariffs for %s: %v", method, err)
// 	}
// }
//
// plategaReturnURLs builds the return/failedUrl Platega sends the payer
// back to after paying (or cancelling) — their personal cabinet if we know
// their current token, otherwise the bare domain.
//
// func (b *Bot) plategaReturnURLs(telegramID int64) (returnURL, failURL string) {
// 	user, err := b.db.GetByTelegramID(telegramID)
// 	if err != nil || user == nil || user.Token == "" {
// 		return b.cfg.Domain, b.cfg.Domain
// 	}
// 	link := fmt.Sprintf("%s/lk/%s", b.cfg.Domain, user.Token)
// 	return link, link
// }
//
// createPlategaPayment is step 3: open the Platega payment and send the
// user its URL. The transaction is recorded via db.SavePlategaPayment so
// the web handler's webhook (which carries only the transaction ID, no
// metadata of ours) can attribute it back to this user and tariff.
//
// func (b *Bot) createPlategaPayment(chatID int64, from *tgbotapi.User, method string, months int) {
// 	methodCode, ok := payment.PlategaMethodCodeForName(method)
// 	if !ok {
// 		b.send(chatID, "⚠️ Неизвестный способ оплаты.")
// 		return
// 	}
//
// 	price := payment.Prices[months]
// 	payload := fmt.Sprintf("%d|%d", from.ID, months)
// 	returnURL, failURL := b.plategaReturnURLs(from.ID)
//
// 	transactionID, payURL, err := b.platega.CreatePayment(
// 		methodCode, price, "RUB",
// 		fmt.Sprintf("Oxy Proxy — %d мес.", months),
// 		returnURL, failURL, payload,
// 		strconv.FormatInt(from.ID, 10), plategaUserName(from),
// 	)
// 	if err != nil {
// 		log.Printf("bot: create platega payment for %d (%d мес., %s): %v", from.ID, months, method, err)
// 		b.send(chatID, "⚠️ Не удалось создать платёж. Попробуйте позже.")
// 		return
// 	}
//
// 	if err := b.db.SavePlategaPayment(transactionID, from.ID, months); err != nil {
// 		log.Printf("bot: save platega payment %s: %v", transactionID, err)
// 		b.send(chatID, "⚠️ Не удалось создать платёж. Попробуйте позже.")
// 		return
// 	}
//
// 	text := fmt.Sprintf(
// 		"%s\n\n"+
// 			"Тариф: %d мес. — %d₽\n\n"+
// 			"👉 %s\n\n"+
// 			"После оплаты подписка активируется автоматически."+
// 			"Не забудьте скопировать конфиг в личном кабинете и вставить в ios приложение",
// 		plategaMethodLabels[method], months, price, payURL,
// 	)
// 	b.sendMarkdown(chatID, text)
// }
//
// parseAutoRenewYesCallback parses "autorenew_yes_{months}" callback data
// produced by OfferAutoRenew into the tariff to bill on each future charge.
//
// func parseAutoRenewYesCallback(data string) (months int, ok bool) {
// 	rest, found := strings.CutPrefix(data, "autorenew_yes_")
// 	if !found {
// 		return 0, false
// 	}
// 	months, err := strconv.Atoi(rest)
// 	if err != nil {
// 		return 0, false
// 	}
// 	if _, ok := payment.Prices[months]; !ok {
// 		return 0, false
// 	}
// 	return months, true
// }
//
// plategaUserName picks the best available display name to send Platega as
// metadata, falling back to a stable placeholder if Telegram gave us
// neither a username nor a first name.
//
// func plategaUserName(from *tgbotapi.User) string {
// 	if from.UserName != "" {
// 		return from.UserName
// 	}
// 	if from.FirstName != "" {
// 		return from.FirstName
// 	}
// 	return fmt.Sprintf("user_%d", from.ID)
// }
//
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
//
// func (b *Bot) createPlategaSubscription(chatID int64, from *tgbotapi.User, months int) {
// 	price := payment.Prices[months]
// 	payload := fmt.Sprintf("%d|%d", from.ID, months)
// 	returnURL, failURL := b.plategaReturnURLs(from.ID)
//
// 	subscriptionID, redirectURL, err := b.platega.CreateSubscription(
// 		payment.PlategaMethodSubscription, price, "RUB",
// 		fmt.Sprintf("Oxy Proxy — автопродление %d мес.", months),
// 		returnURL, failURL, payload,
// 		strconv.FormatInt(from.ID, 10), plategaUserName(from),
// 		payment.IntervalMonth,
// 	)
// 	if err != nil {
// 		log.Printf("bot: create platega subscription for %d (%d мес.): %v", from.ID, months, err)
// 		b.send(chatID, "⚠️ Не удалось подключить автопродление. Попробуйте позже через /subscribe.")
// 		return
// 	}
//
// 	if err := b.db.SetSubscriptionID(from.ID, subscriptionID); err != nil {
// 		log.Printf("bot: save subscription id for %d: %v", from.ID, err)
// 		b.send(chatID, "⚠️ Не удалось подключить автопродление. Попробуйте позже через /subscribe.")
// 		return
// 	}
//
// 	b.send(chatID, fmt.Sprintf(
// 		"Осталось подтвердить автопродление — перейдите по ссылке:\n\n👉 %s",
// 		redirectURL,
// 	))
// }

// SendActivationNotification tells the user their payment went through and
// the subscription is now active, so they don't have to check the cabinet
// themselves. userID is the Telegram user ID, which doubles as the chat ID
// for their private chat with the bot.
func (b *Bot) SendActivationNotification(userID int64, amount, months int, ref string, expiresAt time.Time) error {
	text := fmt.Sprintf(
		"🎉 Оплата прошла успешно"+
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

// sendWithBackButton sends text with the same "« Назад" button back to
// /start that the help screen uses, so a user reached this message from a
// callback (e.g. the "📊 Статус" button) rather than typing /status can get
// back to the main menu without retyping a command.
func (b *Bot) sendWithBackButton(chatID int64, text string, markdown bool) {
	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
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
