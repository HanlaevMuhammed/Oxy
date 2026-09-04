package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// TokenTTL is how long a freshly issued access token stays valid. Tokens
// are reissued on every /start (see DB.RegenerateToken), so an old link
// simply stops working once a newer one has been issued or TokenTTL has
// passed — whichever comes first.
const TokenTTL = 24 * time.Hour

// User represents a row in the users table.
type User struct {
	ID                        int64
	TelegramID                int64
	Token                     string
	TokenCreatedAt            time.Time
	TokenUsedAt               time.Time
	Config                    string
	ClientIP                  string
	ClientPrivateKey          string
	ClientPublicKey           string
	AutoRenew                 bool
	Email                     string
	TrialUsed                 bool
	SubscriptionID            string
	SubscriptionLastChargedAt time.Time
	VlessUUID                 string
	ReferredBy                string
	ReferralEarnedDays        int
	ReferralPaymentCredited   bool
	// PartnerNumber is a permanent, sequentially-assigned identifier shown
	// on the leaderboard in place of a display name (which this schema
	// never stores) — 0 means not yet assigned. See
	// CreditReferralForPayment for when it's assigned, and migrate for the
	// one-time backfill of partners who earned days before this field
	// existed.
	PartnerNumber int
	// GrpcUpdateNotified is set once bot.handleStart has shown this user
	// the one-time "we moved WS to gRPC, re-add your subscription" notice
	// (see MarkGrpcUpdateNotified) — never shown again after that.
	GrpcUpdateNotified bool
	ExpiresAt          time.Time
	CreatedAt          time.Time
}

// IsActive reports whether the user's subscription is currently valid.
func (u *User) IsActive() bool {
	return !u.ExpiresAt.IsZero() && u.ExpiresAt.After(time.Now())
}

// DaysLeft returns the number of whole days left until expiry (never negative).
func (u *User) DaysLeft() int {
	if !u.IsActive() {
		return 0
	}
	d := int(time.Until(u.ExpiresAt).Hours() / 24)
	if d < 0 {
		return 0
	}
	return d
}

// TokenValid reports whether the user's current access token is still
// within its validity window.
func (u *User) TokenValid() bool {
	if u.Token == "" || u.TokenCreatedAt.IsZero() {
		return false
	}
	return time.Since(u.TokenCreatedAt) < TokenTTL
}

// DB wraps the underlying sql.DB connection.
type DB struct {
	conn *sql.DB
}

// Open opens (creating if necessary) the sqlite database at path and
// ensures the schema is present.
func Open(path string) (*DB, error) {
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// modernc.org/sqlite does not support concurrent writers well; a single
	// connection avoids "database is locked" errors.
	conn.SetMaxOpenConns(1)

	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	d := &DB{conn: conn}
	if err := d.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return d, nil
}

func (d *DB) Close() error {
	return d.conn.Close()
}

func (d *DB) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	telegram_id INTEGER UNIQUE,
	token TEXT UNIQUE,
	config TEXT,
	client_ip TEXT,
	client_private_key TEXT,
	client_public_key TEXT,
	auto_renew INTEGER NOT NULL DEFAULT 1,
	email TEXT,
	trial_used INTEGER NOT NULL DEFAULT 0,
	subscription_id TEXT,
	subscription_last_charged_at DATETIME,
	vless_uuid TEXT,
	referred_by TEXT,
	referral_earned_days INTEGER NOT NULL DEFAULT 0,
	referral_payment_credited INTEGER NOT NULL DEFAULT 0,
	partner_number INTEGER,
	token_created_at DATETIME,
	token_used_at DATETIME,
	expires_at DATETIME,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS platega_payments (
	transaction_id TEXT PRIMARY KEY,
	telegram_id INTEGER NOT NULL,
	months INTEGER NOT NULL,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- One row per (user, exit location) — a user gets a different VLESS UUID
-- per location (see vless.Manager), since a single UUID can only carry one
-- routing outcome on ENTRY's inbound. "location" is the lowercase slug
-- (e.g. "netherlands", "london") used in both the routing email tag and
-- vless.Config.Exits, not the display name.
CREATE TABLE IF NOT EXISTS vless_locations (
	telegram_id INTEGER NOT NULL,
	location TEXT NOT NULL,
	uuid TEXT NOT NULL,
	PRIMARY KEY (telegram_id, location)
);

CREATE TABLE IF NOT EXISTS payment_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	telegram_id INTEGER NOT NULL,
	amount INTEGER NOT NULL,
	months INTEGER NOT NULL,
	ref TEXT NOT NULL,
	method TEXT NOT NULL,
	status TEXT NOT NULL,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS admin_login_attempts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ip TEXT NOT NULL,
	email TEXT NOT NULL,
	success INTEGER NOT NULL,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS banned_ips (
	ip TEXT PRIMARY KEY,
	reason TEXT NOT NULL DEFAULT '',
	banned_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS server_metrics (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	server TEXT NOT NULL,
	reachable INTEGER NOT NULL,
	cpu_percent REAL NOT NULL DEFAULT 0,
	ram_percent REAL NOT NULL DEFAULT 0,
	disk_percent REAL NOT NULL DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS alerts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	severity TEXT NOT NULL,
	message TEXT NOT NULL,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_server_metrics_server_created ON server_metrics(server, created_at);
CREATE INDEX IF NOT EXISTS idx_admin_login_attempts_ip_created ON admin_login_attempts(ip, created_at);

CREATE TABLE IF NOT EXISTS promo_codes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	code TEXT UNIQUE NOT NULL,
	days INTEGER NOT NULL,
	max_uses INTEGER NOT NULL DEFAULT 1,
	used_count INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- One row per (code, user) that has ever successfully redeemed that code —
-- the actual guard against a single user redeeming the same code multiple
-- times. used_count/max_uses on promo_codes alone only cap the TOTAL
-- number of redemptions across everyone; without this table nothing would
-- stop one user from redeeming a max_uses>1 code repeatedly themselves.
CREATE TABLE IF NOT EXISTS promo_redemptions (
	code_id INTEGER NOT NULL,
	telegram_id INTEGER NOT NULL,
	redeemed_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (code_id, telegram_id)
);
`
	if _, err := d.conn.Exec(schema); err != nil {
		return err
	}

	// Columns added after the table originally shipped need to be
	// backfilled onto existing databases; SQLite has no "ADD COLUMN IF NOT
	// EXISTS", so a "duplicate column name" error from a column that's
	// already there is simply ignored.
	columns := []struct{ name, definition string }{
		{"auto_renew", "INTEGER NOT NULL DEFAULT 1"},
		{"email", "TEXT"},
		{"trial_used", "INTEGER NOT NULL DEFAULT 0"},
		{"subscription_id", "TEXT"},
		{"subscription_last_charged_at", "DATETIME"},
		{"vless_uuid", "TEXT"},
		{"token_created_at", "DATETIME"},
		{"token_used_at", "DATETIME"},
		{"referred_by", "TEXT"},
		{"referral_earned_days", "INTEGER NOT NULL DEFAULT 0"},
		{"referral_payment_credited", "INTEGER NOT NULL DEFAULT 0"},
		{"partner_number", "INTEGER"},
		{"grpc_update_notified", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range columns {
		_, err := d.conn.Exec(fmt.Sprintf("ALTER TABLE users ADD COLUMN %s %s", c.name, c.definition))
		if err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("add %s column: %w", c.name, err)
		}
	}

	// Rows created before token_created_at existed have no basis for
	// TokenValid; backfill from created_at so migration doesn't leave the
	// column simply NULL. Old accounts naturally get a fresh timestamp the
	// next time they run /start regardless.
	if _, err := d.conn.Exec(`UPDATE users SET token_created_at = created_at WHERE token_created_at IS NULL`); err != nil {
		return fmt.Errorf("backfill token_created_at: %w", err)
	}

	// One-time backfill for partners who already earned referral days
	// before partner_number existed — without this they'd show up on the
	// leaderboard as an unnumbered "Партнёр #0" until their next referral
	// payment happens to trigger CreditReferralForPayment's own
	// assignment. Numbered in signup order (by id), oldest first. Safe to
	// run on every startup: the WHERE clause excludes anyone already
	// numbered, so after the first run this matches zero rows.
	if err := d.backfillPartnerNumbers(); err != nil {
		return fmt.Errorf("backfill partner numbers: %w", err)
	}

	// One-time backfill for the multi-location migration: anyone with a
	// vless_uuid from before per-location UUIDs existed had exactly one
	// location (Netherlands, the only one that existed then) — carry that
	// UUID over as their netherlands row instead of silently orphaning it
	// and generating a fresh one, which would leave their already-shared
	// link dead. Safe to run on every startup: INSERT OR IGNORE means this
	// only ever inserts a given (telegram_id, 'netherlands') row once.
	if _, err := d.conn.Exec(
		`INSERT OR IGNORE INTO vless_locations (telegram_id, location, uuid)
		 SELECT telegram_id, 'netherlands', vless_uuid FROM users
		 WHERE vless_uuid IS NOT NULL AND vless_uuid != ''`,
	); err != nil {
		return fmt.Errorf("backfill vless_locations from vless_uuid: %w", err)
	}

	return nil
}

func (d *DB) backfillPartnerNumbers() error {
	rows, err := d.conn.Query(
		`SELECT telegram_id FROM users WHERE referral_earned_days > 0 AND partner_number IS NULL ORDER BY id ASC`,
	)
	if err != nil {
		return err
	}
	var pending []int64
	for rows.Next() {
		var telegramID int64
		if err := rows.Scan(&telegramID); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, telegramID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if len(pending) == 0 {
		return nil
	}

	next, err := d.GetNextPartnerNumber()
	if err != nil {
		return err
	}
	for _, telegramID := range pending {
		if _, err := d.conn.Exec(`UPDATE users SET partner_number = ? WHERE telegram_id = ?`, next, telegramID); err != nil {
			return err
		}
		next++
	}
	return nil
}

// sqliteTime formats t the way SQLite's own CURRENT_TIMESTAMP does
// ("2006-01-02 15:04:05", UTC) — required before binding a time.Time into
// any "created_at >= ?"-style comparison. modernc.org/sqlite serializes a
// bound time.Time parameter differently (RFC3339-ish, with a "T" and
// timezone offset) than what CURRENT_TIMESTAMP actually stores, and since
// SQLite compares DATETIME values as plain text unless told otherwise, the
// mismatched formats silently compare unequal — not an error, just wrong
// results.
func sqliteTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

func generateToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CreateUser inserts a new user row for the given telegram ID with a fresh
// access token (immediately valid for TokenTTL) and returns the created
// record.
func (d *DB) CreateUser(telegramID int64) (*User, error) {
	token, err := generateToken()
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}

	_, err = d.conn.Exec(
		`INSERT INTO users (telegram_id, token, token_created_at) VALUES (?, ?, ?)`,
		telegramID, token, time.Now(),
	)
	if err != nil {
		return nil, fmt.Errorf("insert user: %w", err)
	}

	return d.GetByTelegramID(telegramID)
}

// RegenerateToken issues a fresh access token for the user, immediately
// invalidating whatever token they had before (and clearing token_used_at
// so the new link's first use is tracked independently), and returns it.
func (d *DB) RegenerateToken(telegramID int64) (string, error) {
	token, err := generateToken()
	if err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	_, err = d.conn.Exec(
		`UPDATE users SET token = ?, token_created_at = ?, token_used_at = NULL WHERE telegram_id = ?`,
		token, time.Now(), telegramID,
	)
	if err != nil {
		return "", fmt.Errorf("update token: %w", err)
	}
	return token, nil
}

// MarkTokenUsed records the first time a token was used to open the
// cabinet, for audit purposes — it does not affect token validity, which
// is time-based only (see User.TokenValid).
func (d *DB) MarkTokenUsed(telegramID int64) error {
	_, err := d.conn.Exec(
		`UPDATE users SET token_used_at = ? WHERE telegram_id = ? AND token_used_at IS NULL`,
		time.Now(), telegramID,
	)
	return err
}

const userColumns = `id, telegram_id, token, config, client_ip, client_private_key, client_public_key, auto_renew, email, trial_used, subscription_id, subscription_last_charged_at, vless_uuid, referred_by, referral_earned_days, referral_payment_credited, partner_number, grpc_update_notified, token_created_at, token_used_at, expires_at, created_at`

func scanUser(row *sql.Row) (*User, error) {
	var u User
	var config, clientIP, privKey, pubKey, email, subscriptionID, vlessUUID, referredBy sql.NullString
	var autoRenew, trialUsed, referralEarnedDays, referralPaymentCredited, grpcUpdateNotified int64
	var partnerNumber sql.NullInt64
	var subscriptionLastChargedAt, tokenCreatedAt, tokenUsedAt, expiresAt, createdAt sql.NullTime

	err := row.Scan(&u.ID, &u.TelegramID, &u.Token, &config, &clientIP, &privKey, &pubKey, &autoRenew, &email,
		&trialUsed, &subscriptionID, &subscriptionLastChargedAt, &vlessUUID, &referredBy, &referralEarnedDays,
		&referralPaymentCredited, &partnerNumber, &grpcUpdateNotified, &tokenCreatedAt, &tokenUsedAt, &expiresAt, &createdAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	u.Config = config.String
	u.ClientIP = clientIP.String
	u.ClientPrivateKey = privKey.String
	u.ClientPublicKey = pubKey.String
	u.AutoRenew = autoRenew != 0
	u.Email = email.String
	u.TrialUsed = trialUsed != 0
	u.SubscriptionID = subscriptionID.String
	u.VlessUUID = vlessUUID.String
	u.ReferredBy = referredBy.String
	u.ReferralEarnedDays = int(referralEarnedDays)
	u.ReferralPaymentCredited = referralPaymentCredited != 0
	u.GrpcUpdateNotified = grpcUpdateNotified != 0
	if partnerNumber.Valid {
		u.PartnerNumber = int(partnerNumber.Int64)
	}
	if subscriptionLastChargedAt.Valid {
		u.SubscriptionLastChargedAt = subscriptionLastChargedAt.Time
	}
	if tokenCreatedAt.Valid {
		u.TokenCreatedAt = tokenCreatedAt.Time
	}
	if tokenUsedAt.Valid {
		u.TokenUsedAt = tokenUsedAt.Time
	}
	if expiresAt.Valid {
		u.ExpiresAt = expiresAt.Time
	}
	if createdAt.Valid {
		u.CreatedAt = createdAt.Time
	}
	return &u, nil
}

// GetByTelegramID looks up a user by their Telegram ID. Returns (nil, nil)
// if no such user exists.
func (d *DB) GetByTelegramID(telegramID int64) (*User, error) {
	row := d.conn.QueryRow(`SELECT `+userColumns+` FROM users WHERE telegram_id = ?`, telegramID)
	return scanUser(row)
}

// GetByToken looks up a user by their access token. Returns (nil, nil) if
// no such user exists. Does not check TokenValid — callers that care about
// expiry should check user.TokenValid() themselves.
func (d *DB) GetByToken(token string) (*User, error) {
	row := d.conn.QueryRow(`SELECT `+userColumns+` FROM users WHERE token = ?`, token)
	return scanUser(row)
}

// GetByEmail looks up a user by their bound email address (case
// insensitive). Returns (nil, nil) if no such user exists.
func (d *DB) GetByEmail(email string) (*User, error) {
	row := d.conn.QueryRow(`SELECT `+userColumns+` FROM users WHERE email IS NOT NULL AND lower(email) = lower(?)`, email)
	return scanUser(row)
}

// SetEmail binds an email address to the user's account, used for /status
// display and access recovery.
func (d *DB) SetEmail(telegramID int64, email string) error {
	_, err := d.conn.Exec(
		`UPDATE users SET email = ? WHERE telegram_id = ?`,
		email, telegramID,
	)
	return err
}

// UpdateConfig stores the generated WireGuard config and peer material for
// a user, identified by Telegram ID.
func (d *DB) UpdateConfig(telegramID int64, config, clientIP, clientPrivateKey, clientPublicKey string) error {
	_, err := d.conn.Exec(
		`UPDATE users SET config = ?, client_ip = ?, client_private_key = ?, client_public_key = ? WHERE telegram_id = ?`,
		config, clientIP, clientPrivateKey, clientPublicKey, telegramID,
	)
	return err
}

// UpdateExpiry sets a user's subscription expiry date.
func (d *DB) UpdateExpiry(telegramID int64, expiresAt time.Time) error {
	_, err := d.conn.Exec(
		`UPDATE users SET expires_at = ? WHERE telegram_id = ?`,
		expiresAt, telegramID,
	)
	return err
}

// SetAutoRenew updates a user's auto-renewal preference.
func (d *DB) SetAutoRenew(telegramID int64, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	_, err := d.conn.Exec(
		`UPDATE users SET auto_renew = ? WHERE telegram_id = ?`,
		value, telegramID,
	)
	return err
}

// SetSubscriptionID records (or, with an empty string, clears) the
// Platega recurring-subscription ID tied to a user's account.
func (d *DB) SetSubscriptionID(telegramID int64, subscriptionID string) error {
	_, err := d.conn.Exec(
		`UPDATE users SET subscription_id = ? WHERE telegram_id = ?`,
		subscriptionID, telegramID,
	)
	return err
}

// GetSubscriptionID returns the user's current Platega subscription ID, or
// "" if they don't have one (never opted in, or it was cancelled).
func (d *DB) GetSubscriptionID(telegramID int64) (string, error) {
	var subscriptionID sql.NullString
	row := d.conn.QueryRow(`SELECT subscription_id FROM users WHERE telegram_id = ?`, telegramID)
	if err := row.Scan(&subscriptionID); err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return subscriptionID.String, nil
}

// GetUserBySubscriptionID looks up the user a Platega subscription ID
// belongs to — used to attribute a recurring-charge webhook (which carries
// only the subscription ID, none of our own metadata) back to a user.
// Returns (nil, nil) if no user has this subscription ID.
func (d *DB) GetUserBySubscriptionID(subscriptionID string) (*User, error) {
	row := d.conn.QueryRow(`SELECT `+userColumns+` FROM users WHERE subscription_id = ?`, subscriptionID)
	return scanUser(row)
}

// MarkSubscriptionCharged records that a subscription's recurring charge
// was just credited, so a retried webhook delivery for the same charge can
// be recognized and skipped (see subscriptionChargeCooldown in the web
// package) — Platega's recurring-charge webhooks appear to reuse the
// subscription's own ID on every delivery rather than minting a fresh ID
// per charge, so there's no per-charge ID to dedupe on directly.
func (d *DB) MarkSubscriptionCharged(telegramID int64) error {
	_, err := d.conn.Exec(
		`UPDATE users SET subscription_last_charged_at = ? WHERE telegram_id = ?`,
		time.Now(), telegramID,
	)
	return err
}

// SetTrialUsed marks that a user has claimed their free trial, so they
// can't claim it again on a future /start (e.g. after it expires).
func (d *DB) SetTrialUsed(telegramID int64) error {
	_, err := d.conn.Exec(
		`UPDATE users SET trial_used = 1 WHERE telegram_id = ?`,
		telegramID,
	)
	return err
}

// MarkGrpcUpdateNotified records that telegramID has been shown the
// one-time "we moved WS to gRPC, re-add your subscription" notice (see
// bot.handleStart) — called right after sending it, so it's never shown
// to the same user twice.
func (d *DB) MarkGrpcUpdateNotified(telegramID int64) error {
	_, err := d.conn.Exec(
		`UPDATE users SET grpc_update_notified = 1 WHERE telegram_id = ?`,
		telegramID,
	)
	return err
}

// SetVlessUUID records (or, with an empty string, clears) a user's VLESS
// client UUID, mirroring how WireGuard peer material is stored — the VLESS
// URL itself (SNI, Reality keys, entry host/port) is server-wide and never
// stored per user; only the UUID is.
func (d *DB) SetVlessUUID(telegramID int64, vlessUUID string) error {
	_, err := d.conn.Exec(
		`UPDATE users SET vless_uuid = ? WHERE telegram_id = ?`,
		vlessUUID, telegramID,
	)
	return err
}

// SetReferredBy records which existing user's referral link brought in a
// brand-new account, if any — see bot.handleStart's ref_<telegram_id> deep
// link parsing. Only ever takes effect once: a no-op if the user already
// has a referrer recorded, so a later /start (e.g. with a different or
// malformed ref_ argument) can't silently reassign who gets credited.
func (d *DB) SetReferredBy(telegramID int64, referrerTelegramID string) error {
	_, err := d.conn.Exec(
		`UPDATE users SET referred_by = ? WHERE telegram_id = ? AND (referred_by IS NULL OR referred_by = '')`,
		referrerTelegramID, telegramID,
	)
	return err
}

// Referral payment bonus amounts — credited once per referred user, on
// their first real payment (see CreditReferralForPayment). Exported so
// bot.go's /referral message can describe the actual numbers instead of
// duplicating them as separate literals.
const (
	ReferralReferrerBonusDays = 30
	ReferralUserBonusDays     = 15
)

// extendExpiryTx adds days to telegramID's subscription within tx, from
// whichever is later: their current expiry (if still active) or now — so
// credited days are never lost by landing during an active subscription,
// nor backdated if it had already lapsed. A no-op, not an error, if
// telegramID doesn't match any user (e.g. a fabricated ref_ argument that
// was never a real account).
func extendExpiryTx(tx *sql.Tx, telegramID int64, days int) error {
	var expiresAt sql.NullTime
	row := tx.QueryRow(`SELECT expires_at FROM users WHERE telegram_id = ?`, telegramID)
	if err := row.Scan(&expiresAt); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}

	base := time.Now()
	if expiresAt.Valid && expiresAt.Time.After(base) {
		base = expiresAt.Time
	}
	newExpiry := base.Add(time.Duration(days) * 24 * time.Hour)

	_, err := tx.Exec(`UPDATE users SET expires_at = ? WHERE telegram_id = ?`, newExpiry, telegramID)
	return err
}

// CreditReferralForPayment credits the one-time referral payment bonus the
// first time a referred user makes a real payment (not the free trial —
// see bot.handleStart, which no longer credits anything on trial grant):
// ReferralReferrerBonusDays to whoever referred userID, ReferralUserBonusDays
// to userID themselves. Guarded by referral_payment_credited so it can only
// ever fire once per referred user — a renewal payment, or a retried
// webhook delivery for the same payment, is a safe no-op.
//
// Returns the referrer's telegram_id and credited=true only when a bonus
// was actually paid out this call, so the caller can notify the referrer;
// every no-op case (no referrer, already credited, unparseable referred_by,
// referrer not a real account) reports credited=false without error.
func (d *DB) CreditReferralForPayment(userID int64) (referrerID int64, credited bool, err error) {
	user, err := d.GetByTelegramID(userID)
	if err != nil {
		return 0, false, fmt.Errorf("get user %d: %w", userID, err)
	}
	if user == nil || user.ReferredBy == "" || user.ReferralPaymentCredited {
		return 0, false, nil
	}

	referrerID, err = strconv.ParseInt(user.ReferredBy, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("parse referred_by %q for telegram_id %d: %w", user.ReferredBy, userID, err)
	}

	tx, err := d.conn.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`UPDATE users SET referral_payment_credited = 1 WHERE telegram_id = ? AND referral_payment_credited = 0`,
		userID,
	)
	if err != nil {
		return 0, false, err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return 0, false, err
	} else if affected == 0 {
		// Claimed by a concurrent/earlier call (e.g. a retried webhook
		// delivery for the same payment) between the read above and here —
		// nothing left to do.
		return 0, false, nil
	}

	if err := extendExpiryTx(tx, userID, ReferralUserBonusDays); err != nil {
		return 0, false, fmt.Errorf("credit referred user %d: %w", userID, err)
	}
	if err := extendExpiryTx(tx, referrerID, ReferralReferrerBonusDays); err != nil {
		return 0, false, fmt.Errorf("credit referrer %d: %w", referrerID, err)
	}
	if _, err := tx.Exec(
		`UPDATE users SET referral_earned_days = referral_earned_days + ? WHERE telegram_id = ?`,
		ReferralReferrerBonusDays, referrerID,
	); err != nil {
		return 0, false, fmt.Errorf("update referral_earned_days for referrer %d: %w", referrerID, err)
	}

	// Assigned once, permanently, the first time this referrer earns any
	// days at all — checked by partner_number IS NULL, not by whether
	// referral_earned_days was previously 0, since that column resets
	// monthly (see ResetReferralLeaderboard) and must not re-trigger a
	// fresh number assignment for an existing partner.
	var hasNumber sql.NullInt64
	row := tx.QueryRow(`SELECT partner_number FROM users WHERE telegram_id = ?`, referrerID)
	switch err := row.Scan(&hasNumber); {
	case err == sql.ErrNoRows:
		// referrerID isn't a real account (e.g. a fabricated ref_
		// argument) — same tolerance extendExpiryTx already has for this.
	case err != nil:
		return 0, false, fmt.Errorf("check partner number for referrer %d: %w", referrerID, err)
	case !hasNumber.Valid:
		next, err := nextPartnerNumber(tx)
		if err != nil {
			return 0, false, fmt.Errorf("get next partner number: %w", err)
		}
		if _, err := tx.Exec(`UPDATE users SET partner_number = ? WHERE telegram_id = ?`, next, referrerID); err != nil {
			return 0, false, fmt.Errorf("assign partner number to %d: %w", referrerID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return referrerID, true, nil
}

// queryRower is satisfied by both *sql.DB and *sql.Tx, so nextPartnerNumber
// can run either standalone (GetNextPartnerNumber) or inside an existing
// transaction (CreditReferralForPayment, for atomicity with the assignment
// itself).
type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func nextPartnerNumber(q queryRower) (int, error) {
	var max sql.NullInt64
	row := q.QueryRow(`SELECT MAX(partner_number) FROM users`)
	if err := row.Scan(&max); err != nil {
		return 0, err
	}
	if !max.Valid {
		return 1, nil
	}
	return int(max.Int64) + 1, nil
}

// GetNextPartnerNumber returns the partner number that would be assigned
// to a new partner right now — one more than the highest currently
// assigned, or 1 if none have been assigned yet.
func (d *DB) GetNextPartnerNumber() (int, error) {
	return nextPartnerNumber(d.conn)
}

// DeletePeer clears the stored WireGuard peer material for a user without
// removing the account itself. Used before a fresh peer is provisioned.
func (d *DB) DeletePeer(telegramID int64) error {
	_, err := d.conn.Exec(
		`UPDATE users SET config = '', client_ip = '', client_private_key = '', client_public_key = '' WHERE telegram_id = ?`,
		telegramID,
	)
	return err
}

// SavePlategaPayment records a freshly created Platega payment so it can be
// attributed back to the right user and tariff later — Platega's webhook
// body carries only the transaction ID and payment status, not any of our
// own metadata, so this row is the only link between the two.
func (d *DB) SavePlategaPayment(transactionID string, telegramID int64, months int) error {
	_, err := d.conn.Exec(
		`INSERT INTO platega_payments (transaction_id, telegram_id, months) VALUES (?, ?, ?)`,
		transactionID, telegramID, months,
	)
	return err
}

// TakePlategaPayment looks up a pending Platega payment and deletes it in
// the same transaction, so a retried webhook delivery for the same
// transaction finds nothing the second time and can't double-credit a
// subscription. found is false if the transaction is unknown or was
// already taken by a previous call.
func (d *DB) TakePlategaPayment(transactionID string) (telegramID int64, months int, found bool, err error) {
	tx, err := d.conn.Begin()
	if err != nil {
		return 0, 0, false, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT telegram_id, months FROM platega_payments WHERE transaction_id = ?`, transactionID)
	if err := row.Scan(&telegramID, &months); err != nil {
		if err == sql.ErrNoRows {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}

	if _, err := tx.Exec(`DELETE FROM platega_payments WHERE transaction_id = ?`, transactionID); err != nil {
		return 0, 0, false, err
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, false, err
	}

	return telegramID, months, true, nil
}

// UsedIPs returns every client_ip currently assigned to a user, so the
// caller can pick the next free address from the pool.
func (d *DB) UsedIPs() (map[string]bool, error) {
	rows, err := d.conn.Query(`SELECT client_ip FROM users WHERE client_ip IS NOT NULL AND client_ip != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	used := make(map[string]bool)
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, err
		}
		used[ip] = true
	}
	return used, rows.Err()
}

// VlessUser is a minimal (telegram_id, vless_uuid) pair — everything
// vless.Manager.SyncUsers needs to re-register a provisioned user with
// XRay, without pulling the full User row it doesn't use.
type VlessUser struct {
	TelegramID int64
	VlessUUID  string
}

// VlessProvisionedUsers returns every user who currently has a VLESS
// UUID. Used by vless.Manager.SyncUsers to re-add everyone to XRay after
// a restart, since XRay keeps its VLESS client list only in memory —
// AddUser/RotateConfig never touch its on-disk config.json, so a restart
// silently drops every real user it added, leaving only config.json's
// seed/test clients.
func (d *DB) VlessProvisionedUsers() ([]VlessUser, error) {
	rows, err := d.conn.Query(`SELECT telegram_id, vless_uuid FROM users WHERE vless_uuid IS NOT NULL AND vless_uuid != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []VlessUser
	for rows.Next() {
		var u VlessUser
		if err := rows.Scan(&u.TelegramID, &u.VlessUUID); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// VlessLocationUser is one (user, location, uuid) row from vless_locations
// — the multi-location equivalent of VlessUser. A user has one of these per
// exit location they're provisioned on, each with its own UUID, since a
// single UUID can only carry one routing outcome on ENTRY's inbound (see
// vless.Manager's package doc for why).
type VlessLocationUser struct {
	TelegramID int64
	Location   string
	UUID       string
}

// VlessProvisionedLocations returns every (user, location, uuid) row, for
// vless.Manager.SyncUsers to re-register with XRay after a restart — same
// reason as VlessProvisionedUsers, extended to every location a user has
// rather than just one UUID.
func (d *DB) VlessProvisionedLocations() ([]VlessLocationUser, error) {
	rows, err := d.conn.Query(`SELECT telegram_id, location, uuid FROM vless_locations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []VlessLocationUser
	for rows.Next() {
		var u VlessLocationUser
		if err := rows.Scan(&u.TelegramID, &u.Location, &u.UUID); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetVlessLocationUUIDs returns telegramID's UUID for every exit location
// they're currently provisioned on, keyed by location slug (e.g.
// "netherlands", "london"). Empty (not an error) if they haven't been
// provisioned at all yet.
func (d *DB) GetVlessLocationUUIDs(telegramID int64) (map[string]string, error) {
	rows, err := d.conn.Query(`SELECT location, uuid FROM vless_locations WHERE telegram_id = ?`, telegramID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var location, uuid string
		if err := rows.Scan(&location, &uuid); err != nil {
			return nil, err
		}
		out[location] = uuid
	}
	return out, rows.Err()
}

// SetVlessLocationUUID records (or overwrites) telegramID's UUID for one
// location.
func (d *DB) SetVlessLocationUUID(telegramID int64, location, uuid string) error {
	_, err := d.conn.Exec(
		`INSERT OR REPLACE INTO vless_locations (telegram_id, location, uuid) VALUES (?, ?, ?)`,
		telegramID, location, uuid,
	)
	return err
}

// DeleteVlessLocations removes every location UUID telegramID has — used
// when fully revoking a user's VLESS access (see vless.Manager.RemoveUser).
func (d *DB) DeleteVlessLocations(telegramID int64) error {
	_, err := d.conn.Exec(`DELETE FROM vless_locations WHERE telegram_id = ?`, telegramID)
	return err
}

// Referral is a minimal per-referred-user summary — everything
// bot.handleMyReferrals needs to show a referrer their referral list,
// without pulling the full User row it doesn't use.
type Referral struct {
	TelegramID              int64
	TrialUsed               bool
	ReferralPaymentCredited bool
}

// GetReferralsForUser returns every user referred by referrerTelegramID
// (see SetReferredBy), for the bot's "Мои рефералы" screen. referred_by is
// stored as text (see SetReferredBy's signature), so the lookup matches
// against its string form.
func (d *DB) GetReferralsForUser(referrerTelegramID int64) ([]Referral, error) {
	rows, err := d.conn.Query(
		`SELECT telegram_id, trial_used, referral_payment_credited FROM users WHERE referred_by = ?`,
		strconv.FormatInt(referrerTelegramID, 10),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Referral
	for rows.Next() {
		var r Referral
		var trialUsed, credited int64
		if err := rows.Scan(&r.TelegramID, &trialUsed, &credited); err != nil {
			return nil, err
		}
		r.TrialUsed = trialUsed != 0
		r.ReferralPaymentCredited = credited != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// LeaderboardEntry is one row of the partner leaderboard — see
// GetReferralLeaderboard.
type LeaderboardEntry struct {
	TelegramID         int64
	ReferralEarnedDays int
	// PartnerNumber is always > 0 for anyone appearing here: it's assigned
	// (see CreditReferralForPayment) atomically with the very first
	// referral_earned_days credit that gets a user onto this leaderboard
	// at all, and the one-time migrate() backfill covers anyone who
	// started earning before partner_number existed.
	PartnerNumber int
}

// GetReferralLeaderboard returns every user with ReferralEarnedDays > 0,
// ordered highest-first, for the bot's "Топ партнёров" screen (see
// bot.handleReferralTop). Returns the full ranking rather than just a top
// slice — the caller needs it to find where a user outside the visible
// top N actually ranks, not just to render the top N itself.
//
// referral_earned_days is reset monthly by ResetReferralLeaderboard, so
// this ranks on the current month's standings, not a lifetime total.
func (d *DB) GetReferralLeaderboard() ([]LeaderboardEntry, error) {
	rows, err := d.conn.Query(
		`SELECT telegram_id, referral_earned_days, partner_number FROM users WHERE referral_earned_days > 0 ORDER BY referral_earned_days DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LeaderboardEntry
	for rows.Next() {
		var e LeaderboardEntry
		var partnerNumber sql.NullInt64
		if err := rows.Scan(&e.TelegramID, &e.ReferralEarnedDays, &partnerNumber); err != nil {
			return nil, err
		}
		e.PartnerNumber = int(partnerNumber.Int64)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ResetReferralLeaderboard zeroes referral_earned_days for every user,
// starting a fresh ranking for the partner leaderboard's monthly contest
// (see bot.handleReferralTop, web/templates/referral.html's contest rules).
//
// referral_earned_days is the same column /referral shows each user as
// "Заработано дней" — this call makes that figure month-scoped by design,
// not a lifetime total, since the contest and that display share one
// column. Callers resetting on a monthly cadence should make sure that
// display's label reflects this (see bot.handleReferral).
func (d *DB) ResetReferralLeaderboard() error {
	_, err := d.conn.Exec(`UPDATE users SET referral_earned_days = 0`)
	return err
}

// --- Admin panel: payment history ---------------------------------------

// Payment is a permanent record of a completed (or failed) transaction,
// for the admin panel's payment history — distinct from platega_payments,
// which is a short-lived pending-payment record deleted once claimed (see
// TakePlategaPayment) and was never meant to double as a durable ledger.
type Payment struct {
	ID         int64
	TelegramID int64
	Amount     int
	Months     int
	Ref        string
	Method     string
	Status     string
	CreatedAt  time.Time
}

// RecordPayment appends a permanent row to the payment history — called
// alongside the existing payments.log line (see web.Handler.logPayment),
// not instead of it.
func (d *DB) RecordPayment(telegramID int64, amount, months int, ref, method, status string) error {
	_, err := d.conn.Exec(
		`INSERT INTO payment_history (telegram_id, amount, months, ref, method, status) VALUES (?, ?, ?, ?, ?, ?)`,
		telegramID, amount, months, ref, method, status,
	)
	return err
}

// ListPayments returns the most recent payments, newest first.
func (d *DB) ListPayments(limit, offset int) ([]Payment, error) {
	rows, err := d.conn.Query(
		`SELECT id, telegram_id, amount, months, ref, method, status, created_at
		 FROM payment_history ORDER BY id DESC LIMIT ? OFFSET ?`,
		limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Payment
	for rows.Next() {
		var p Payment
		if err := rows.Scan(&p.ID, &p.TelegramID, &p.Amount, &p.Months, &p.Ref, &p.Method, &p.Status, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CountPayments returns the total number of recorded payments, for
// pagination.
func (d *DB) CountPayments() (int, error) {
	var n int
	err := d.conn.QueryRow(`SELECT COUNT(*) FROM payment_history`).Scan(&n)
	return n, err
}

// SumRevenue returns the total amount of "success"-status payments
// recorded since the given time (pass the zero time for all-time revenue).
func (d *DB) SumRevenue(since time.Time) (int, error) {
	var total sql.NullInt64
	err := d.conn.QueryRow(
		`SELECT SUM(amount) FROM payment_history WHERE status = 'success' AND created_at >= ?`,
		sqliteTime(since),
	).Scan(&total)
	return int(total.Int64), err
}

// --- Admin panel: dashboard counts ---------------------------------------

// CountUsers returns the total number of registered accounts.
func (d *DB) CountUsers() (int, error) {
	var n int
	err := d.conn.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// CountActiveUsers returns the number of accounts with a currently valid
// subscription.
func (d *DB) CountActiveUsers() (int, error) {
	// Counted in Go (via User.IsActive's own comparison), not a SQL
	// "expires_at > ?": unlike the CURRENT_TIMESTAMP-populated columns
	// sqliteTime exists for, expires_at is set via a directly-bound
	// time.Time (see UpdateExpiry), whose stored text format isn't
	// guaranteed to compare correctly against a formatted SQL parameter —
	// matches how the rest of this codebase already treats expiry
	// (User.IsActive, User.DaysLeft) as a Go-side comparison, never a SQL
	// one.
	rows, err := d.conn.Query(`SELECT expires_at FROM users WHERE expires_at IS NOT NULL`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	now := time.Now()
	count := 0
	for rows.Next() {
		var expiresAt sql.NullTime
		if err := rows.Scan(&expiresAt); err != nil {
			return 0, err
		}
		if expiresAt.Valid && expiresAt.Time.After(now) {
			count++
		}
	}
	return count, rows.Err()
}

// --- Admin panel: user search/management ----------------------------------

// SearchUsers finds accounts matching query — an exact Telegram ID if query
// parses as one, otherwise a case-insensitive substring match against
// email. Empty query returns the most recently created accounts, for
// browsing without searching for anything specific.
func (d *DB) SearchUsers(query string, limit int) ([]User, error) {
	var rows *sql.Rows
	var err error

	switch {
	case query == "":
		rows, err = d.conn.Query(`SELECT `+userColumns+` FROM users ORDER BY id DESC LIMIT ?`, limit)
	default:
		var telegramID int64
		if _, scanErr := fmt.Sscanf(query, "%d", &telegramID); scanErr == nil && fmt.Sprint(telegramID) == query {
			rows, err = d.conn.Query(`SELECT `+userColumns+` FROM users WHERE telegram_id = ? LIMIT ?`, telegramID, limit)
		} else {
			rows, err = d.conn.Query(`SELECT `+userColumns+` FROM users WHERE email IS NOT NULL AND lower(email) LIKE lower(?) ORDER BY id DESC LIMIT ?`,
				"%"+query+"%", limit)
		}
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []User
	for rows.Next() {
		u, err := scanUserRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// scanUserRows mirrors scanUser but reads from *sql.Rows (used by queries
// returning multiple users) instead of the single-row *sql.Row.
func scanUserRows(rows *sql.Rows) (*User, error) {
	var u User
	var config, clientIP, privKey, pubKey, email, subscriptionID, vlessUUID, referredBy sql.NullString
	var autoRenew, trialUsed, referralEarnedDays, referralPaymentCredited, grpcUpdateNotified int64
	var partnerNumber sql.NullInt64
	var subscriptionLastChargedAt, tokenCreatedAt, tokenUsedAt, expiresAt, createdAt sql.NullTime

	err := rows.Scan(&u.ID, &u.TelegramID, &u.Token, &config, &clientIP, &privKey, &pubKey, &autoRenew, &email,
		&trialUsed, &subscriptionID, &subscriptionLastChargedAt, &vlessUUID, &referredBy, &referralEarnedDays,
		&referralPaymentCredited, &partnerNumber, &grpcUpdateNotified, &tokenCreatedAt, &tokenUsedAt, &expiresAt, &createdAt)
	if err != nil {
		return nil, err
	}

	u.Config = config.String
	u.ClientIP = clientIP.String
	u.ClientPrivateKey = privKey.String
	u.ClientPublicKey = pubKey.String
	u.AutoRenew = autoRenew != 0
	u.Email = email.String
	u.TrialUsed = trialUsed != 0
	u.SubscriptionID = subscriptionID.String
	u.VlessUUID = vlessUUID.String
	u.ReferredBy = referredBy.String
	u.ReferralEarnedDays = int(referralEarnedDays)
	u.ReferralPaymentCredited = referralPaymentCredited != 0
	u.GrpcUpdateNotified = grpcUpdateNotified != 0
	if partnerNumber.Valid {
		u.PartnerNumber = int(partnerNumber.Int64)
	}
	if subscriptionLastChargedAt.Valid {
		u.SubscriptionLastChargedAt = subscriptionLastChargedAt.Time
	}
	if tokenCreatedAt.Valid {
		u.TokenCreatedAt = tokenCreatedAt.Time
	}
	if tokenUsedAt.Valid {
		u.TokenUsedAt = tokenUsedAt.Time
	}
	if expiresAt.Valid {
		u.ExpiresAt = expiresAt.Time
	}
	if createdAt.Valid {
		u.CreatedAt = createdAt.Time
	}
	return &u, nil
}

// ExtendSubscription adds days to a user's current expiry — from now if
// they're already expired, otherwise stacked onto their remaining time,
// matching how a normal paid renewal already stacks (see
// payment.ActivateSubscription).
func (d *DB) ExtendSubscription(telegramID int64, days int) error {
	user, err := d.GetByTelegramID(telegramID)
	if err != nil {
		return err
	}
	if user == nil {
		return fmt.Errorf("user %d not found", telegramID)
	}
	base := time.Now()
	if user.IsActive() {
		base = user.ExpiresAt
	}
	return d.UpdateExpiry(telegramID, base.AddDate(0, 0, days))
}

// RevokeSubscription immediately ends a user's subscription by setting
// their expiry into the past, without touching their WireGuard/VLESS peer
// material — a revoked user who's later re-extended keeps the same config
// rather than needing a fresh one.
func (d *DB) RevokeSubscription(telegramID int64) error {
	return d.UpdateExpiry(telegramID, time.Now().Add(-time.Hour))
}

// --- Admin panel: security (login attempts, IP bans) ----------------------

// RecordLoginAttempt logs one admin-login attempt, successful or not, for
// suspicious-activity detection (see RecentFailedLogins).
func (d *DB) RecordLoginAttempt(ip, email string, success bool) error {
	value := 0
	if success {
		value = 1
	}
	_, err := d.conn.Exec(
		`INSERT INTO admin_login_attempts (ip, email, success) VALUES (?, ?, ?)`,
		ip, email, value,
	)
	return err
}

// RecentFailedLogins counts failed admin-login attempts from ip since the
// given time — used to flag/alert on brute-force attempts against
// /admin/login.
func (d *DB) RecentFailedLogins(ip string, since time.Time) (int, error) {
	var n int
	err := d.conn.QueryRow(
		`SELECT COUNT(*) FROM admin_login_attempts WHERE ip = ? AND success = 0 AND created_at >= ?`,
		ip, sqliteTime(since),
	).Scan(&n)
	return n, err
}

// LoginAttempt is one row from admin_login_attempts, for the security page.
type LoginAttempt struct {
	IP        string
	Email     string
	Success   bool
	CreatedAt time.Time
}

// RecentLoginAttempts returns the most recent admin-login attempts, newest
// first, for the security page's audit view.
func (d *DB) RecentLoginAttempts(limit int) ([]LoginAttempt, error) {
	rows, err := d.conn.Query(
		`SELECT ip, email, success, created_at FROM admin_login_attempts ORDER BY id DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LoginAttempt
	for rows.Next() {
		var a LoginAttempt
		var success int64
		if err := rows.Scan(&a.IP, &a.Email, &success, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Success = success != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// BannedIP is one row from banned_ips.
type BannedIP struct {
	IP       string
	Reason   string
	BannedAt time.Time
}

// BanIP blocks an IP from reaching the site/API entirely (see
// admin.Handler.SecurityMiddleware) — INSERT OR REPLACE so re-banning an
// already-banned IP just updates the reason/timestamp rather than erroring.
func (d *DB) BanIP(ip, reason string) error {
	_, err := d.conn.Exec(
		`INSERT OR REPLACE INTO banned_ips (ip, reason, banned_at) VALUES (?, ?, ?)`,
		ip, reason, time.Now(),
	)
	return err
}

// UnbanIP removes an IP from the ban list. Unbanning an IP that isn't
// banned is a no-op, not an error.
func (d *DB) UnbanIP(ip string) error {
	_, err := d.conn.Exec(`DELETE FROM banned_ips WHERE ip = ?`, ip)
	return err
}

// IsBanned reports whether ip is currently on the ban list.
func (d *DB) IsBanned(ip string) (bool, error) {
	var n int
	err := d.conn.QueryRow(`SELECT COUNT(*) FROM banned_ips WHERE ip = ?`, ip).Scan(&n)
	return n > 0, err
}

// ListBannedIPs returns every currently banned IP, newest first.
func (d *DB) ListBannedIPs() ([]BannedIP, error) {
	rows, err := d.conn.Query(`SELECT ip, reason, banned_at FROM banned_ips ORDER BY banned_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []BannedIP
	for rows.Next() {
		var b BannedIP
		if err := rows.Scan(&b.IP, &b.Reason, &b.BannedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// --- Admin panel: server metrics & alerts ---------------------------------

// ServerMetric is one CPU/RAM/disk sample for one server, taken by the
// monitoring goroutine (see admin.Handler.pollServer).
type ServerMetric struct {
	Server      string
	Reachable   bool
	CPUPercent  float64
	RAMPercent  float64
	DiskPercent float64
	CreatedAt   time.Time
}

// RecordMetric stores one metrics sample. Called every 60s per server by
// the monitoring goroutine, so this table grows without bound over time —
// see PruneMetrics for the retention cleanup that keeps it in check.
func (d *DB) RecordMetric(m ServerMetric) error {
	reachable := 0
	if m.Reachable {
		reachable = 1
	}
	_, err := d.conn.Exec(
		`INSERT INTO server_metrics (server, reachable, cpu_percent, ram_percent, disk_percent) VALUES (?, ?, ?, ?, ?)`,
		m.Server, reachable, m.CPUPercent, m.RAMPercent, m.DiskPercent,
	)
	return err
}

// PruneMetrics deletes metric samples older than the given cutoff, so
// server_metrics (written to every 60s, forever, by the monitoring
// goroutine) doesn't grow unbounded on a long-running server.
func (d *DB) PruneMetrics(olderThan time.Time) error {
	_, err := d.conn.Exec(`DELETE FROM server_metrics WHERE created_at < ?`, sqliteTime(olderThan))
	return err
}

// LatestMetrics returns the most recent sample for every server that has
// at least one, keyed by server name — for the dashboard/metrics page's
// "current status" view.
func (d *DB) LatestMetrics() (map[string]ServerMetric, error) {
	rows, err := d.conn.Query(`
		SELECT server, reachable, cpu_percent, ram_percent, disk_percent, created_at
		FROM server_metrics sm
		WHERE created_at = (SELECT MAX(created_at) FROM server_metrics WHERE server = sm.server)
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]ServerMetric)
	for rows.Next() {
		var m ServerMetric
		var reachable int64
		if err := rows.Scan(&m.Server, &reachable, &m.CPUPercent, &m.RAMPercent, &m.DiskPercent, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Reachable = reachable != 0
		out[m.Server] = m
	}
	return out, rows.Err()
}

// MetricHistory returns the most recent samples for one server, newest
// first, for a simple recent-history view on the metrics page.
func (d *DB) MetricHistory(server string, limit int) ([]ServerMetric, error) {
	rows, err := d.conn.Query(
		`SELECT server, reachable, cpu_percent, ram_percent, disk_percent, created_at
		 FROM server_metrics WHERE server = ? ORDER BY id DESC LIMIT ?`,
		server, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ServerMetric
	for rows.Next() {
		var m ServerMetric
		var reachable int64
		if err := rows.Scan(&m.Server, &reachable, &m.CPUPercent, &m.RAMPercent, &m.DiskPercent, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.Reachable = reachable != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// Alert is one row from the alerts log.
type Alert struct {
	ID        int64
	Severity  string
	Message   string
	CreatedAt time.Time
}

// RecordAlert logs one alert (e.g. "ENTRY unreachable", "EXIT disk 92%")
// for the admin panel's alerts page — recorded regardless of whether the
// Telegram notification for it succeeds, so the log is a complete record
// even if the bot/Telegram API is briefly unavailable.
func (d *DB) RecordAlert(severity, message string) error {
	_, err := d.conn.Exec(
		`INSERT INTO alerts (severity, message) VALUES (?, ?)`,
		severity, message,
	)
	return err
}

// ListAlerts returns the most recent alerts, newest first.
func (d *DB) ListAlerts(limit int) ([]Alert, error) {
	rows, err := d.conn.Query(`SELECT id, severity, message, created_at FROM alerts ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Alert
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.ID, &a.Severity, &a.Message, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- Promo codes -----------------------------------------------------------

// PromoCode is one row from promo_codes, for the admin panel's promo page.
type PromoCode struct {
	ID        int64
	Code      string
	Days      int
	MaxUses   int
	UsedCount int
	CreatedAt time.Time
}

// Errors RedeemPromoCode can return, distinguished so callers (or their
// logs) can tell why a redemption failed — even if the bot currently shows
// the same generic message for all of them.
var (
	ErrPromoCodeNotFound    = errors.New("promo code not found")
	ErrPromoCodeExhausted   = errors.New("promo code has no uses left")
	ErrPromoCodeAlreadyUsed = errors.New("promo code already redeemed by this user")
)

// normalizePromoCode uppercases and trims a promo code so "save2026",
// " SAVE2026 ", and "SAVE2026" all refer to the same row — codes are
// meant to be typed by hand into a Telegram chat, and are not
// case-sensitive secrets the way a password would be.
func normalizePromoCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// CreatePromoCode creates a new redeemable promo code — the admin panel's
// creation form.
func (d *DB) CreatePromoCode(code string, days, maxUses int) error {
	_, err := d.conn.Exec(
		`INSERT INTO promo_codes (code, days, max_uses) VALUES (?, ?, ?)`,
		normalizePromoCode(code), days, maxUses,
	)
	return err
}

// ListPromoCodes returns every promo code, newest first, for the admin
// panel's promo page.
func (d *DB) ListPromoCodes() ([]PromoCode, error) {
	rows, err := d.conn.Query(`SELECT id, code, days, max_uses, used_count, created_at FROM promo_codes ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PromoCode
	for rows.Next() {
		var p PromoCode
		if err := rows.Scan(&p.ID, &p.Code, &p.Days, &p.MaxUses, &p.UsedCount, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RedeemPromoCode atomically validates and consumes one use of code for
// telegramID, returning the number of days to credit on success. Callers
// still need to apply those days themselves (e.g. via ExtendSubscription)
// — this only handles the promo code's own bookkeeping (use count, one
// redemption per user), not the subscription side effect.
//
// The three failure modes are distinguished by sentinel error (not found,
// exhausted, already used by this telegramID) rather than a single bool,
// even though the bot currently collapses all of them into one generic
// "неверный" message — that's a product choice about what to show a user,
// not a reason to throw away information a log line might want later.
//
// Runs inside one transaction so a code sitting exactly at its last use
// can't be redeemed twice by two near-simultaneous callers — in practice
// this app's single sqlite connection (see Open's SetMaxOpenConns(1))
// already serializes every query, but the transaction makes that
// atomicity a property of this function rather than an accident of how
// the connection pool happens to be configured elsewhere.
func (d *DB) RedeemPromoCode(code string, telegramID int64) (days int, err error) {
	code = normalizePromoCode(code)

	tx, err := d.conn.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var id int64
	row := tx.QueryRow(`SELECT id, days FROM promo_codes WHERE code = ?`, code)
	if err := row.Scan(&id, &days); err != nil {
		if err == sql.ErrNoRows {
			return 0, ErrPromoCodeNotFound
		}
		return 0, err
	}

	var alreadyUsed int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM promo_redemptions WHERE code_id = ? AND telegram_id = ?`,
		id, telegramID,
	).Scan(&alreadyUsed); err != nil {
		return 0, err
	}
	if alreadyUsed > 0 {
		return 0, ErrPromoCodeAlreadyUsed
	}

	res, err := tx.Exec(`UPDATE promo_codes SET used_count = used_count + 1 WHERE id = ? AND used_count < max_uses`, id)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if affected == 0 {
		return 0, ErrPromoCodeExhausted
	}

	if _, err := tx.Exec(`INSERT INTO promo_redemptions (code_id, telegram_id) VALUES (?, ?)`, id, telegramID); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return days, nil
}
