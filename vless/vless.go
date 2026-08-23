// Package vless provisions and revokes VLESS clients on the local XRay
// instance, and renders the vless:// links Happ (and other VLESS-aware
// clients) import. It's an addition alongside WireGuard (see the wg
// package), not a replacement — a different transport to the same server.
// Currently plain VLESS+WS (no TLS/Reality); see vless/README.md for why.
//
// Unlike wg.Manager (which shells out to the wg CLI and rewrites the
// interface directly), XRay has no simple config-reload story: user changes
// go through its own gRPC HandlerService, running locally on the address
// configured as XrayAPIAddr (see cmd/xray-config.json's "api" inbound —
// conventionally 127.0.0.1:10085).
package vless

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	xrayvless "github.com/xtls/xray-core/proxy/vless"

	"oxy/db"
)

// Config holds the server-side VLESS+Reality settings needed to provision
// clients and render their links. Everything here is server-wide (set once
// from config.yaml) — only the per-user UUID varies, and that lives in the
// database (db.User.VlessUUID), not here.
type Config struct {
	XrayAPIAddr string // XRay's local gRPC API address, e.g. "127.0.0.1:10085"
	InboundTag  string // tag of the VLESS inbound in XRay's config.json
	PublicHost  string // host clients connect to, e.g. "oxyproxy.online" — a
	// plain DNS A record pointed straight at ENTRY; XRay's WS inbound binds
	// the public port (443) directly. The website no longer shares this
	// port — it's nginx on 8443 only now (see vless/README.md).
	Port   int    // public-facing port, e.g. 443 — not necessarily the port XRay's inbound itself listens on
	WSPath string // WebSocket upgrade path, e.g. "/ws" — must match streamSettings.wsSettings.path in XRay's own config.json exactly

	// Reality fields — unused while running plain VLESS+WS (see vless/README.md
	// for why WS replaced Reality). Kept, not deleted, in case Reality comes
	// back: NewManager no longer defaults Flow/Fingerprint, so reviving Reality
	// means setting them explicitly again from main.go, same as SNI/PublicKey/
	// ShortID already require.
	SNI         string // Reality masquerade target
	Fingerprint string // client TLS fingerprint, e.g. "chrome"
	PublicKey   string // Reality public key ("pbk")
	ShortID     string // Reality short ID ("sid")
	Flow        string // e.g. "xtls-rprx-vision" — must be empty for WS; Vision flow has no meaning without a TLS/Reality layer underneath it, and a mismatch between what's registered server-side and what the client requests silently breaks every connection
}

// Manager provisions and revokes VLESS+Reality clients via XRay's gRPC
// HandlerService and renders their vless:// links.
type Manager struct {
	cfg    Config
	conn   *grpc.ClientConn
	client command.HandlerServiceClient
	logger *log.Logger
}

// NewManager builds a Manager from the given config, filling in the usual
// Reality/VLESS defaults if omitted. It doesn't block or fail just because
// XRay isn't reachable yet — like wg.Manager, dialing is set up eagerly but
// lazily connected, so the rest of the app can still start on a fresh box
// where XRay hasn't been installed yet (see cmd/setup-xray.sh).
func NewManager(cfg Config) (*Manager, error) {
	if cfg.InboundTag == "" {
		cfg.InboundTag = "vless-in"
	}
	// No default for Flow/Fingerprint: both are Reality-specific, and
	// defaulting Flow to "xtls-rprx-vision" here previously caused every
	// client to be registered server-side with Vision flow even while
	// running plain (non-Reality) VLESS — a mismatch against what the
	// client actually requests that XRay silently rejects. Leave both
	// empty unless the caller (main.go) sets them explicitly.

	conn, err := grpc.NewClient(cfg.XrayAPIAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial xray api at %s: %w", cfg.XrayAPIAddr, err)
	}

	return &Manager{
		cfg:    cfg,
		conn:   conn,
		client: command.NewHandlerServiceClient(conn),
		logger: newActionLogger("vless.log"),
	}, nil
}

// Close releases the gRPC connection to XRay.
func (m *Manager) Close() error {
	return m.conn.Close()
}

func newActionLogger(path string) *log.Logger {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("vless: cannot open %s, falling back to stderr: %v", path, err)
		return log.New(os.Stderr, "[vless] ", log.LstdFlags)
	}
	return log.New(f, "", log.LstdFlags)
}

// clientEmail is the identifier XRay's user-management API tracks clients
// by — despite the field being called "email", it's just a required unique
// string, not a real address.
func clientEmail(telegramID int64) string {
	return fmt.Sprintf("user-%d@oxyproxy.internal", telegramID)
}

// GenerateConfig renders the vless:// link Happ (or any VLESS client)
// imports directly, in the form:
// vless://UUID@PUBLIC_HOST:PORT?type=ws&path=%2Fws&security=none&encryption=none#Oxy%20Proxy
//
// Plain VLESS over WebSocket, no TLS/Reality layer — see vless/README.md
// for why this replaced Reality (Happ connects reliably over WS; Reality
// connections were being silently dropped by a stale iptables DNAT rule
// unrelated to VLESS itself, plus real risk of Reality/uTLS fingerprint
// detection on top of that). No flow parameter: Vision flow doesn't apply
// without TLS/Reality underneath, and AddUser no longer registers one.
//
// Built via net/url (not plain string concatenation) for the userinfo
// component; the query string uses url.Values.Encode() (alphabetized,
// which also percent-encodes the path's "/" to "%2F" automatically) since
// nothing here depends on parameter order — VLESS clients parse by key.
func (m *Manager) GenerateConfig(clientUUID string) string {
	query := url.Values{}
	query.Set("type", "ws")
	query.Set("path", m.cfg.WSPath)
	query.Set("security", "none")
	query.Set("encryption", "none")

	u := url.URL{
		Scheme:   "vless",
		User:     url.User(clientUUID),
		Host:     fmt.Sprintf("%s:%d", m.cfg.PublicHost, m.cfg.Port),
		RawQuery: query.Encode(),
		Fragment: "NETHER-1",
	}
	return u.String()
}

// AddUser adds a client with the given UUID to the Reality inbound via
// XRay's gRPC API, tracked under clientEmail(telegramID).
func (m *Manager) AddUser(ctx context.Context, clientUUID string, telegramID int64) error {
	account := &xrayvless.Account{
		Id:         clientUUID,
		Flow:       m.cfg.Flow,
		Encryption: "none",
	}

	user := &protocol.User{
		Email:   clientEmail(telegramID),
		Account: serial.ToTypedMessage(account),
	}

	req := &command.AlterInboundRequest{
		Tag: m.cfg.InboundTag,
		Operation: serial.ToTypedMessage(&command.AddUserOperation{
			User: user,
		}),
	}

	if _, err := m.client.AlterInbound(ctx, req); err != nil {
		return fmt.Errorf("xray AlterInbound (add user): %w", err)
	}
	return nil
}

// RemoveUser removes the client tracked under clientEmail(telegramID) from
// the Reality inbound via XRay's gRPC API.
func (m *Manager) RemoveUser(ctx context.Context, telegramID int64) error {
	req := &command.AlterInboundRequest{
		Tag: m.cfg.InboundTag,
		Operation: serial.ToTypedMessage(&command.RemoveUserOperation{
			Email: clientEmail(telegramID),
		}),
	}

	if _, err := m.client.AlterInbound(ctx, req); err != nil {
		return fmt.Errorf("xray AlterInbound (remove user): %w", err)
	}
	return nil
}

// RotateConfig issues a fresh VLESS UUID for telegramID, swapping it in on
// XRay's Reality inbound and persisting it — mirroring
// wg.Manager.RotateConfig's shape: remove the old client (if any), add the
// new one, save, rolling back to the old UUID on any failure along the way
// so an in-progress rotation can never leave the user with no working
// client at all.
func (m *Manager) RotateConfig(database *db.DB, telegramID int64) (string, error) {
	user, err := database.GetByTelegramID(telegramID)
	if err != nil {
		return "", fmt.Errorf("load user: %w", err)
	}
	if user == nil {
		return "", fmt.Errorf("user %d not found", telegramID)
	}

	oldUUID := user.VlessUUID

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if oldUUID != "" {
		if err := m.RemoveUser(ctx, telegramID); err != nil {
			return "", fmt.Errorf("remove old user: %w", err)
		}
	}

	newUUID := uuid.NewString()

	if err := m.AddUser(ctx, newUUID, telegramID); err != nil {
		m.rollbackToOldUUID(ctx, telegramID, oldUUID)
		return "", fmt.Errorf("add user: %w", err)
	}

	config := m.GenerateConfig(newUUID)

	if err := database.SetVlessUUID(telegramID, newUUID); err != nil {
		if rmErr := m.RemoveUser(ctx, telegramID); rmErr != nil {
			m.logger.Printf("rotate config: cleanup of new user FAILED for telegram_id=%d: %v", telegramID, rmErr)
		}
		m.rollbackToOldUUID(ctx, telegramID, oldUUID)
		m.logger.Printf("rotate config: db save FAILED for telegram_id=%d: %v", telegramID, err)
		return "", fmt.Errorf("save uuid: %w", err)
	}

	m.logger.Printf("rotate config OK: telegram_id=%d uuid=%s", telegramID, newUUID)
	return config, nil
}

// rollbackToOldUUID restores the previous client after a failed rotation,
// so the config already stored in the database (untouched, since
// SetVlessUUID hasn't been called yet at any rollback point) keeps working.
func (m *Manager) rollbackToOldUUID(ctx context.Context, telegramID int64, oldUUID string) {
	if oldUUID == "" {
		return // first-time provisioning: there was no previous client to restore
	}
	if err := m.AddUser(ctx, oldUUID, telegramID); err != nil {
		m.logger.Printf("rotate config: ROLLBACK FAILED for telegram_id=%d, old uuid could not be restored: %v",
			telegramID, err)
		return
	}
	m.logger.Printf("rotate config: rolled back to old uuid for telegram_id=%d after failed rotation", telegramID)
}

// SyncUsers re-registers every user with a stored VlessUUID against
// XRay's gRPC API. This is necessary because XRay keeps its VLESS client
// list only in memory — AddUser/RotateConfig never touch its on-disk
// config.json, so any XRay restart (crash, manual, automatic) reloads
// that static file, which has only the seed/test clients, and silently
// drops every real user. Without this, a user's link keeps looking
// correct (right host, right UUID) and simply stops working, with
// nothing wrong visible anywhere except XRay's own logs ("invalid
// request user id").
//
// Safe to call repeatedly, e.g. on a timer rather than only at startup —
// XRay can restart at any point while oxy keeps running, not just the
// other way around. Re-adding an already-registered UUID is expected to
// happen on most calls (most users didn't just get dropped) and is not
// treated as a failure: XRay's validator rejects a duplicate email with
// an "already exists" error (confirmed against xray-core's own source,
// proxy/vless/validator.go — Add is not silently idempotent), which this
// specifically detects and counts separately from real failures.
//
// Errors for individual users are logged and skipped, not returned — one
// bad row, or XRay being briefly unreachable, must not stop the rest of
// the batch, and a caller running this on a timer has no single error to
// usefully act on anyway. The returned error only reflects being unable
// to even list provisioned users from the database.
func (m *Manager) SyncUsers(database *db.DB) error {
	users, err := database.VlessProvisionedUsers()
	if err != nil {
		return fmt.Errorf("load provisioned users: %w", err)
	}

	var added, alreadyRegistered, failed int
	for _, u := range users {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := m.AddUser(ctx, u.VlessUUID, u.TelegramID)
		cancel()

		switch {
		case err == nil:
			added++
		case strings.Contains(strings.ToLower(err.Error()), "already exists"):
			alreadyRegistered++
		default:
			failed++
			m.logger.Printf("sync users: add telegram_id=%d uuid=%s: %v", u.TelegramID, u.VlessUUID, err)
		}
	}

	m.logger.Printf("sync users: %d re-registered, %d already registered, %d failed (of %d total)",
		added, alreadyRegistered, failed, len(users))
	return nil
}
