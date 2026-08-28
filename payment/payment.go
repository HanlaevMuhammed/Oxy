// Package payment реализует тарифы, оплату криптовалютой через CryptoBot и
// ручную проверку оплаты по СБП для подписки Oxy Proxy.
package payment

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"oxy/db"
)

// Цены тарифов в рублях.
const (
	Price1Month  = 129
	Price3Month  = 299
	Price6Month  = 499
	Price12Month = 799
)

// Prices сопоставляет длительность тарифа (в месяцах) с его ценой в рублях.
var Prices = map[int]int{
	1:  Price1Month,
	3:  Price3Month,
	6:  Price6Month,
	12: Price12Month,
}

// Periods сопоставляет длительность тарифа (в месяцах) со сроком, на который
// продлевается подписка.
var Periods = map[int]time.Duration{
	1:  30 * 24 * time.Hour,
	3:  90 * 24 * time.Hour,
	6:  180 * 24 * time.Hour,
	12: 365 * 24 * time.Hour,
}

// PerMonthPrice возвращает цену тарифа в пересчёте на один месяц.
func PerMonthPrice(months int) int {
	price, ok := Prices[months]
	if !ok || months == 0 {
		return 0
	}
	return price / months
}

// MonthsForAmount подбирает тариф по сумме перевода — используется при
// ручной проверке оплаты по СБП.
func MonthsForAmount(amount float64) (months int, ok bool) {
	for m, price := range Prices {
		if int(amount) == price {
			return m, true
		}
	}
	return 0, false
}

// Тикеры криптовалют, которыми можно оплатить подписку.
const (
	AssetUSDT = "USDT"
	AssetTON  = "TON"
	AssetBTC  = "BTC"
)

// SupportedAssets перечисляет валюты, которые бот предлагает при оплате
// криптой, в порядке отображения.
var SupportedAssets = []string{AssetUSDT, AssetTON, AssetBTC}

// NormalizeAsset сопоставляет код валюты (в любом регистре, как приходит в
// callback-данных вида "crypto_1_usdt") с её тикером для Crypto Pay API,
// сообщая false, если валюта не поддерживается.
func NormalizeAsset(code string) (asset string, ok bool) {
	upper := strings.ToUpper(code)
	for _, a := range SupportedAssets {
		if a == upper {
			return a, true
		}
	}
	return "", false
}

// cryptoRatesRUB — приблизительный курс рубля к каждой валюте, используемый
// только для предпоказа суммы в чате бота (например, "~1.43 USDT") до того,
// как пользователь откроет счёт. Сам инвойс создаётся в рублях
// (currency_type=fiat), и точную сумму в криптовалюте по актуальному курсу
// считает CryptoBot в момент оплаты — эти значения не участвуют в реальном
// расчёте платежа.
var cryptoRatesRUB = map[string]float64{
	AssetUSDT: 90,
	AssetTON:  500,
	AssetBTC:  8_000_000,
}

// GetCryptoPrice возвращает приблизительную сумму в выбранной криптовалюте
// для тарифа — только для отображения в сообщении бота.
func GetCryptoPrice(months int, asset string) (string, error) {
	price, ok := Prices[months]
	if !ok {
		return "", fmt.Errorf("неизвестный тариф: %d мес.", months)
	}
	rate, ok := cryptoRatesRUB[asset]
	if !ok {
		return "", fmt.Errorf("неизвестная валюта: %s", asset)
	}

	decimals := 2
	if asset == AssetBTC {
		decimals = 8
	}
	return strconv.FormatFloat(float64(price)/rate, 'f', decimals, 64), nil
}

// GenerateRef создаёт короткий идентификатор конкретного платежа вида
// "REF#" + 9 случайных цифр (например, "REF#226937931") — им можно
// сослаться на платёж в payments.log и в уведомлении пользователю.
func GenerateRef() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	if err != nil {
		// crypto/rand отказал — значит сломан источник энтропии в системе;
		// не валим платёжный флоу из-за этого, берём резервный вариант.
		return fmt.Sprintf("REF#%09d", time.Now().UnixNano()%1_000_000_000)
	}
	return fmt.Sprintf("REF#%09d", n.Int64())
}

// ActivateSubscription продлевает подписку пользователя на выбранный тариф.
// Если подписка ещё активна, продление считается от даты её окончания,
// иначе — от текущего момента.
func ActivateSubscription(database *db.DB, telegramID int64, months int) error {
	period, ok := Periods[months]
	if !ok {
		return fmt.Errorf("неизвестный тариф: %d мес.", months)
	}

	user, err := database.GetByTelegramID(telegramID)
	if err != nil {
		return fmt.Errorf("get user: %w", err)
	}
	if user == nil {
		return fmt.Errorf("user %d not found", telegramID)
	}

	base := time.Now()
	if user.IsActive() {
		base = user.ExpiresAt
	}

	return database.UpdateExpiry(telegramID, base.Add(period))
}

// CheckSBPPayment — заглушка проверки оплаты по СБП. Банковский эквайринг
// ещё не подключён, поэтому подтвердить платёж по СБП автоматически
// невозможно: функция всегда сообщает "не найден", пока не появится
// реальная интеграция с эквайрингом.
func CheckSBPPayment(telegramID int64, amount float64) (bool, error) {
	return false, nil
}

const cryptoBotBaseURL = "https://pay.crypt.bot/api"

// AllAcceptedAssets lists every cryptocurrency CryptoBot may offer a payer
// when an invoice isn't restricted to one specific asset up front — used
// by callers (like the web cart) where the user picks their coin inside
// CryptoBot's own invoice page rather than in a prior chat step.
const AllAcceptedAssets = "USDT,TON,BTC,ETH,LTC,BNB,TRX,USDC"

// CryptoBotAPI — клиент Crypto Pay API (https://pay.crypt.bot) для создания
// и проверки инвойсов на оплату в криптовалюте.
type CryptoBotAPI struct {
	Token      string
	httpClient *http.Client
}

// NewCryptoBotAPI создаёт клиент CryptoBot с заданным токеном приложения.
func NewCryptoBotAPI(token string) *CryptoBotAPI {
	return &CryptoBotAPI{
		Token:      token,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

type cryptoBotGetMeResponse struct {
	Ok     bool `json:"ok"`
	Result struct {
		AppID int    `json:"app_id"`
		Name  string `json:"name"`
	} `json:"result"`
	Error struct {
		Code int    `json:"code"`
		Name string `json:"name"`
	} `json:"error"`
}

// GetMe validates the token by calling the getMe method and returns the
// CryptoBot app's display name. Intended to be called once at startup so a
// bad or expired token is caught immediately instead of failing silently on
// the first real invoice.
func (c *CryptoBotAPI) GetMe() (appName string, err error) {
	req, err := http.NewRequest(http.MethodGet, cryptoBotBaseURL+"/getMe", nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Crypto-Pay-API-Token", c.Token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("cryptobot request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}

	var out cryptoBotGetMeResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}
	if !out.Ok {
		return "", fmt.Errorf("cryptobot error: %s", out.Error.Name)
	}

	return out.Result.Name, nil
}

type cryptoBotInvoiceResponse struct {
	Ok     bool `json:"ok"`
	Result struct {
		InvoiceID     int    `json:"invoice_id"`
		BotInvoiceURL string `json:"bot_invoice_url"`
	} `json:"result"`
	Error struct {
		Code int    `json:"code"`
		Name string `json:"name"`
	} `json:"error"`
}

// CreateInvoice создаёт в CryptoBot инвойс на тариф в рублях: сумма
// передаётся напрямую в RUB (currency_type=fiat) с единственной разрешённой
// к оплате валютой asset (уже выбранной пользователем в боте), а CryptoBot
// сам конвертирует рубли в неё по своему актуальному курсу. Возвращает
// bot_invoice_url — актуальную ссылку на оплату внутри Telegram-бота
// CryptoBot (pay_url считается устаревшим).
func (c *CryptoBotAPI) CreateInvoice(userID int64, months int, asset string) (payURL string, err error) {
	price, ok := Prices[months]
	if !ok {
		return "", fmt.Errorf("неизвестный тариф: %d мес.", months)
	}

	form := url.Values{}
	form.Set("currency_type", "fiat")
	form.Set("fiat", "RUB")
	form.Set("amount", strconv.Itoa(price))
	form.Set("accepted_assets", asset)
	form.Set("description", fmt.Sprintf("Oxy Proxy — %d мес.", months))
	form.Set("payload", fmt.Sprintf("%d|%d", userID, months))

	req, err := http.NewRequest(http.MethodPost, cryptoBotBaseURL+"/createInvoice", strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Crypto-Pay-API-Token", c.Token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("cryptobot request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}

	var out cryptoBotInvoiceResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}
	if !out.Ok {
		return "", fmt.Errorf("cryptobot error: %s", out.Error.Name)
	}

	return out.Result.BotInvoiceURL, nil
}

type cryptoBotInvoicesResponse struct {
	Ok     bool `json:"ok"`
	Result struct {
		Items []struct {
			InvoiceID int    `json:"invoice_id"`
			Status    string `json:"status"`
			Payload   string `json:"payload"`
		} `json:"items"`
	} `json:"result"`
}

// CheckInvoice запрашивает у CryptoBot статус инвойса через метод
// getInvoices с параметром invoice_ids (здесь — один ID). Если инвойс
// оплачен, разбирает payload вида "{userID}|{months}" и возвращает
// telegram ID плательщика и оплаченный тариф.
func (c *CryptoBotAPI) CheckInvoice(invoiceID int) (paid bool, userID int64, months int, err error) {
	req, err := http.NewRequest(http.MethodGet,
		fmt.Sprintf("%s/getInvoices?invoice_ids=%d", cryptoBotBaseURL, invoiceID), nil)
	if err != nil {
		return false, 0, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Crypto-Pay-API-Token", c.Token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, 0, 0, fmt.Errorf("cryptobot request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, 0, 0, fmt.Errorf("read response: %w", err)
	}

	var out cryptoBotInvoicesResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return false, 0, 0, fmt.Errorf("parse response: %w", err)
	}
	if !out.Ok || len(out.Result.Items) == 0 {
		return false, 0, 0, fmt.Errorf("invoice %d not found", invoiceID)
	}

	invoice := out.Result.Items[0]
	if invoice.Status != "paid" {
		return false, 0, 0, nil
	}

	userID, months, err = parsePayload(invoice.Payload)
	if err != nil {
		return false, 0, 0, fmt.Errorf("parse payload: %w", err)
	}

	return true, userID, months, nil
}

func parsePayload(payload string) (userID int64, months int, err error) {
	parts := strings.Split(payload, "|")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("malformed payload %q", payload)
	}
	userID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse user id: %w", err)
	}
	months, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parse months: %w", err)
	}
	return userID, months, nil
}

const plategaBaseURL = "https://app.platega.io"

// Platega payment method codes, as assigned by Platega itself.
const (
	PlategaMethodSBP          = 2
	PlategaMethodCard         = 11
	PlategaMethodCrypto       = 13
	PlategaMethodSubscription = 6
)

// IntervalMonth is Platega's subscription billing interval unit: charge
// every 3 months, crediting 3 months of service per successful charge.
const IntervalMonth = 3

// PlategaMethodCodeForName maps a payment method name ("crypto"/"sbp"/
// "card"), as used across the bot and web cart, to Platega's own method
// code. "auto" is also accepted, mapping to 0 — CreatePayment omits the
// paymentMethod field entirely for it, letting Platega's own checkout page
// show every method it supports instead of restricting to one up front.
func PlategaMethodCodeForName(name string) (int, bool) {
	switch name {
	case "crypto":
		return PlategaMethodCrypto, true
	case "sbp":
		return PlategaMethodSBP, true
	case "card":
		return PlategaMethodCard, true
	case "auto":
		return 0, true
	default:
		return 0, false
	}
}

// PlategaAPI is a client for the Platega payment gateway
// (https://app.platega.io), used for card, SBP and crypto payments.
type PlategaAPI struct {
	MerchantID string
	Secret     string
	httpClient *http.Client
}

// NewPlategaAPI creates a Platega client from the merchant credentials
// issued by Platega (X-MerchantId / X-Secret).
func NewPlategaAPI(merchantID, secret string) *PlategaAPI {
	return &PlategaAPI{
		MerchantID: merchantID,
		Secret:     secret,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

type plategaPaymentDetails struct {
	Amount   int    `json:"amount"`
	Currency string `json:"currency"`
}

type plategaMetadata struct {
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
}

type plategaCreateRequest struct {
	PaymentMethod  int                   `json:"paymentMethod,omitempty"`
	PaymentDetails plategaPaymentDetails `json:"paymentDetails"`
	Description    string                `json:"description"`
	Return         string                `json:"return"`
	FailedURL      string                `json:"failedUrl"`
	Payload        string                `json:"payload"`
	Metadata       plategaMetadata       `json:"metadata"`
}

type plategaCreateResponse struct {
	TransactionID string `json:"transactionId"`
	Status        string `json:"status"`
	URL           string `json:"url"`
}

// CreatePayment opens a Platega payment for one of the three supported
// rails (see PlategaMethodSBP/PlategaMethodCard/PlategaMethodCrypto),
// returning the transaction ID (needed to reconcile the later webhook/status
// check against this specific payment) and the URL to send the payer to.
func (p *PlategaAPI) CreatePayment(paymentMethod, amount int, currency, description, returnURL, failURL, payload, userID, userName string) (transactionID, paymentURL string, err error) {
	reqBody := plategaCreateRequest{
		PaymentMethod: paymentMethod,
		PaymentDetails: plategaPaymentDetails{
			Amount:   amount,
			Currency: currency,
		},
		Description: description,
		Return:      returnURL,
		FailedURL:   failURL,
		Payload:     payload,
		Metadata: plategaMetadata{
			UserID:   userID,
			UserName: userName,
		},
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, plategaBaseURL+"/v2/transaction/process", bytes.NewReader(data))
	if err != nil {
		return "", "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-MerchantId", p.MerchantID)
	req.Header.Set("X-Secret", p.Secret)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("platega request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("platega error: status %d: %s", resp.StatusCode, string(body))
	}

	var out plategaCreateResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", fmt.Errorf("parse response: %w", err)
	}
	if out.TransactionID == "" || out.URL == "" {
		return "", "", fmt.Errorf("platega response missing transaction id or url")
	}

	return out.TransactionID, out.URL, nil
}

type plategaStatusResponse struct {
	Status string `json:"status"`
}

// CheckPayment queries Platega directly for a transaction's current status
// (e.g. "PENDING", "CONFIRMED", "CANCELED") — used to re-verify a webhook's
// claimed status rather than trusting the callback body alone.
func (p *PlategaAPI) CheckPayment(transactionID string) (status string, err error) {
	req, err := http.NewRequest(http.MethodGet, plategaBaseURL+"/transaction/"+url.PathEscape(transactionID), nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("X-MerchantId", p.MerchantID)
	req.Header.Set("X-Secret", p.Secret)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("platega request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("platega error: status %d: %s", resp.StatusCode, string(body))
	}

	var out plategaStatusResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}
	if out.Status == "" {
		return "", fmt.Errorf("platega response missing status")
	}

	return out.Status, nil
}

type plategaSubscriptionCreateRequest struct {
	PaymentMethod  int                   `json:"paymentMethod"`
	Interval       int                   `json:"interval"`
	PaymentDetails plategaPaymentDetails `json:"paymentDetails"`
	Description    string                `json:"description"`
	Return         string                `json:"return"`
	FailedURL      string                `json:"failedUrl"`
	Payload        string                `json:"payload"`
	Metadata       plategaMetadata       `json:"metadata"`
}

type plategaSubscriptionCreateResponse struct {
	TransactionID string `json:"transactionId"`
	Redirect      string `json:"redirect"`
	Status        string `json:"status"`
}

// CreateSubscription opens a recurring Platega subscription (methodCode
// should be PlategaMethodSubscription — SBP/card/crypto's one-time rails
// don't support recurring charges; interval is in months, see
// IntervalMonth). Returns the subscription ID — store it via
// db.SetSubscriptionID, since later charge webhooks and
// GetSubscription/CancelSubscription all need it — and the URL the payer
// must visit to authorize the recurring charge.
func (p *PlategaAPI) CreateSubscription(methodCode, amount int, currency, description, returnURL, failURL, payload, userID, userName string, interval int) (subscriptionID, redirectURL string, err error) {
	reqBody := plategaSubscriptionCreateRequest{
		PaymentMethod: methodCode,
		Interval:      interval,
		PaymentDetails: plategaPaymentDetails{
			Amount:   amount,
			Currency: currency,
		},
		Description: description,
		Return:      returnURL,
		FailedURL:   failURL,
		Payload:     payload,
		Metadata: plategaMetadata{
			UserID:   userID,
			UserName: userName,
		},
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, plategaBaseURL+"/subscription", bytes.NewReader(data))
	if err != nil {
		return "", "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-MerchantId", p.MerchantID)
	req.Header.Set("X-Secret", p.Secret)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("platega request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("platega error: status %d: %s", resp.StatusCode, string(body))
	}

	var out plategaSubscriptionCreateResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", fmt.Errorf("parse response: %w", err)
	}
	if out.TransactionID == "" || out.Redirect == "" {
		return "", "", fmt.Errorf("platega response missing subscription id or redirect url")
	}

	return out.TransactionID, out.Redirect, nil
}

// GetSubscription queries Platega directly for a subscription's current
// status (e.g. "ACTIVE", "CANCELED").
func (p *PlategaAPI) GetSubscription(subscriptionID string) (status string, err error) {
	req, err := http.NewRequest(http.MethodGet, plategaBaseURL+"/subscription/"+url.PathEscape(subscriptionID), nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("X-MerchantId", p.MerchantID)
	req.Header.Set("X-Secret", p.Secret)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("platega request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("platega error: status %d: %s", resp.StatusCode, string(body))
	}

	var out plategaStatusResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}
	if out.Status == "" {
		return "", fmt.Errorf("platega response missing status")
	}

	return out.Status, nil
}

// CancelSubscription stops future recurring charges for subscriptionID.
func (p *PlategaAPI) CancelSubscription(subscriptionID string) error {
	req, err := http.NewRequest(http.MethodPost, plategaBaseURL+"/subscription/"+url.PathEscape(subscriptionID)+"/cancel", nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("X-MerchantId", p.MerchantID)
	req.Header.Set("X-Secret", p.Secret)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("platega request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("platega error: status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// VerifyWebhookSignature exists for API-shape compatibility with call sites
// that check a signature before processing a webhook body (see
// CryptoBotAPI.VerifySignature for CryptoBot's real HMAC-based equivalent).
// Platega does not sign webhook deliveries at all — it identifies itself
// only via the same X-MerchantId / X-Secret headers used for outbound API
// calls, so it always returns true here. The real authentication check
// (comparing those two headers against MerchantID/Secret) happens in the
// HTTP handler, which is what actually has access to the request headers.
func (p *PlategaAPI) VerifyWebhookSignature(body []byte, signature string) bool {
	return true
}

// VerifySignature проверяет подпись вебхука CryptoBot — HMAC-SHA256 от тела
// запроса на ключе sha256(token), как описано в документации Crypto Pay
// API (заголовок Crypto-Pay-API-Signature).
func (c *CryptoBotAPI) VerifySignature(body []byte, signature string) bool {
	if signature == "" {
		return false
	}
	secret := sha256.Sum256([]byte(c.Token))
	mac := hmac.New(sha256.New, secret[:])
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signature))
}

// CryptoWebhookUpdate — тело вебхука, который CryptoBot отправляет при
// изменении статуса инвойса (update_type "invoice_paid").
type CryptoWebhookUpdate struct {
	UpdateID   int64  `json:"update_id"`
	UpdateType string `json:"update_type"`
	Payload    struct {
		InvoiceID int    `json:"invoice_id"`
		Status    string `json:"status"`
		Payload   string `json:"payload"`
	} `json:"payload"`
}

// ProcessCryptoWebhook разбирает тело вебхука CryptoBot. Подпись заголовка
// Crypto-Pay-API-Signature обязательна — запрос без неё или с неверной
// подписью отклоняется. Итоговый статус оплаты дополнительно сверяется
// напрямую через CheckInvoice, чтобы не доверять слепо телу запроса.
// Возвращает ID инвойса (для защиты от повторной обработки), telegram ID
// плательщика, оплаченный тариф (в месяцах) и сумму счёта в рублях.
func ProcessCryptoWebhook(api *CryptoBotAPI, body []byte, signature string) (invoiceID int, userID int64, months int, amountRUB int, err error) {
	if !api.VerifySignature(body, signature) {
		return 0, 0, 0, 0, fmt.Errorf("invalid or missing webhook signature")
	}

	var update CryptoWebhookUpdate
	if err := json.Unmarshal(body, &update); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("parse webhook body: %w", err)
	}
	if update.Payload.InvoiceID == 0 {
		return 0, 0, 0, 0, fmt.Errorf("webhook missing invoice_id")
	}

	paid, uid, mon, err := api.CheckInvoice(update.Payload.InvoiceID)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("check invoice: %w", err)
	}
	if !paid {
		return 0, 0, 0, 0, fmt.Errorf("invoice %d is not paid", update.Payload.InvoiceID)
	}

	return update.Payload.InvoiceID, uid, mon, Prices[mon], nil
}
