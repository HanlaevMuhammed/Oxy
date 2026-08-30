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
//
// Multi-location: ENTRY relays to several EXIT servers (see
// vless/entry-config.json) rather than just one. A single VLESS UUID can
// only ever carry ONE routing outcome on ENTRY's inbound — XRay picks the
// outbound based on the UUID's registered email, fixed at registration
// time, and that can't vary per-connection for a fixed UUID — so a user
// gets a DIFFERENT UUID per exit location, not one UUID reused across all
// of them (see clientEmail, db.VlessLocationUser). Each location's routing
// rule in entry-config.json matches its users by a regexp on the email
// suffix (e.g. "regexp:loc-london@"), so provisioning a new user never
// requires touching the static routing config — only the per-location
// AddUser call.
package vless

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/xtls/xray-core/app/proxyman/command"
	statscmd "github.com/xtls/xray-core/app/stats/command"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	xrayvless "github.com/xtls/xray-core/proxy/vless"

	"oxy/db"
)

// ExitLocation is one EXIT server users can pick as their VLESS route.
// Slug is the lowercase identifier used in the routing email tag (see
// clientEmail) and as the key into db.GetVlessLocationUUIDs's map — it
// must match the "loc-<slug>@" pattern ENTRY's routing rule for this
// location matches on exactly. Name/Flag/Status are only for display, in
// the vless:// link's fragment (see Fragment).
type ExitLocation struct {
	Slug string
	Name string // e.g. "London"
	Flag string // flag emoji, e.g. "🇬🇧" — empty is fine, just omitted
	// Status is an optional parenthesized suffix, e.g. "Soon" for a
	// location that's configured but not actually usable yet. Empty means
	// no suffix. This is a config-only toggle (see config.yaml's exits.*
	// .status) specifically so flipping a location's availability doesn't
	// need a redeploy — just remove the line once it's fixed.
	Status string
}

// Fragment renders this location's full vless:// link label: flag + name,
// plus a "(Status)" suffix when set, e.g. "🇬🇧 London (Soon)".
func (e ExitLocation) Fragment() string {
	label := e.Name
	if e.Flag != "" {
		label = e.Flag + " " + label
	}
	if e.Status != "" {
		label = fmt.Sprintf("%s (%s)", label, e.Status)
	}
	return label
}

// Config holds the server-side VLESS+Reality settings needed to provision
// clients and render their links. Everything here is server-wide (set once
// from config.yaml) — only the per-user, per-location UUIDs vary, and
// those live in the database (see db.VlessLocationUser), not here.
type Config struct {
	XrayAPIAddr string // XRay's local gRPC API address, e.g. "127.0.0.1:10085"
	InboundTag  string // tag of the VLESS inbound in XRay's config.json
	PublicHost  string // host clients connect to, e.g. "oxyproxy.online" — a
	// plain DNS A record pointed straight at ENTRY; XRay's WS inbound binds
	// the public port (443) directly. The website no longer shares this
	// port — it's nginx on 8443 only now (see vless/README.md).
	Port   int    // public-facing port, e.g. 443 — not necessarily the port XRay's inbound itself listens on
	WSPath string // WebSocket upgrade path, e.g. "/ws" — must match streamSettings.wsSettings.path in XRay's own config.json exactly

	// Exits lists the exit locations users can be provisioned on. Order
	// here is the order links come back in (GenerateExitConfigs,
	// RotateConfig) — keep it stable rather than deriving it from map
	// iteration, so a user's subscription doesn't reshuffle between fetches.
	Exits []ExitLocation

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
	cfg         Config
	conn        *grpc.ClientConn
	client      command.HandlerServiceClient
	statsClient statscmd.StatsServiceClient
	logger      *log.Logger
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
		cfg:         cfg,
		conn:        conn,
		client:      command.NewHandlerServiceClient(conn),
		statsClient: statscmd.NewStatsServiceClient(conn),
		logger:      newActionLogger("vless.log"),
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

// clientEmail is the identifier XRay's user-management API tracks a client
// by, AND what ENTRY's routing rules match on to pick the right EXIT
// outbound (see entry-config.json's "regexp:loc-<slug>@" rules) — despite
// the field being called "email", it's not a real address. Unique per
// (telegramID, location): the same user has a DIFFERENT UUID+email per
// location (see package doc), so revoking one location never touches
// another, and provisioning a new user never requires touching the static
// routing rules — the regexp already matches any future user's email.
func clientEmail(telegramID int64, location string) string {
	return fmt.Sprintf("user-%d-loc-%s@oxyproxy.internal", telegramID, location)
}

// linkFor renders one vless:// link for clientUUID, labeled with fragment
// as the display name shown in the client app.
func (m *Manager) linkFor(clientUUID, fragment string) string {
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
		Fragment: fragment,
	}
	return u.String()
}

// GenerateExitConfigs renders one vless:// link per configured exit
// location (m.cfg.Exits, in its configured order), using locationUUIDs to
// look up each location's UUID (keyed by ExitLocation.Slug — see
// db.GetVlessLocationUUIDs). A location missing from locationUUIDs is
// skipped, not an error for the whole call — that just means it hasn't
// been provisioned yet.
func (m *Manager) GenerateExitConfigs(locationUUIDs map[string]string) []string {
	links := make([]string, 0, len(m.cfg.Exits))
	for _, exit := range m.cfg.Exits {
		clientUUID, ok := locationUUIDs[exit.Slug]
		if !ok {
			continue
		}
		links = append(links, m.linkFor(clientUUID, exit.Fragment()))
	}
	return links
}

// AddUser adds a client with the given UUID to the inbound via XRay's gRPC
// API, tracked under clientEmail(telegramID, location) — see that
// function's doc comment for why location is part of the identity, not
// just the UUID.
func (m *Manager) AddUser(ctx context.Context, clientUUID string, telegramID int64, location string) error {
	account := &xrayvless.Account{
		Id:         clientUUID,
		Flow:       m.cfg.Flow,
		Encryption: "none",
	}

	user := &protocol.User{
		Email:   clientEmail(telegramID, location),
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

// RemoveUser removes the client tracked under clientEmail(telegramID,
// location) from the inbound via XRay's gRPC API — one location only; see
// RemoveAllLocations to revoke every location a user has at once.
func (m *Manager) RemoveUser(ctx context.Context, telegramID int64, location string) error {
	req := &command.AlterInboundRequest{
		Tag: m.cfg.InboundTag,
		Operation: serial.ToTypedMessage(&command.RemoveUserOperation{
			Email: clientEmail(telegramID, location),
		}),
	}

	if _, err := m.client.AlterInbound(ctx, req); err != nil {
		return fmt.Errorf("xray AlterInbound (remove user): %w", err)
	}
	return nil
}

// RemoveAllLocations revokes telegramID's access to every configured exit
// location — the multi-location equivalent of removing a user outright
// (e.g. subscription cancelled). Keeps going past a per-location failure
// rather than stopping at the first one, so one XRay hiccup can't leave
// some locations still open; every error encountered is joined into the
// single returned error.
func (m *Manager) RemoveAllLocations(ctx context.Context, telegramID int64) error {
	var errs []error
	for _, exit := range m.cfg.Exits {
		if err := m.RemoveUser(ctx, telegramID, exit.Slug); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", exit.Slug, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// RotateConfig issues a fresh VLESS UUID for telegramID on EVERY configured
// exit location, swapping each in on XRay's inbound and persisting it —
// mirroring wg.Manager.RotateConfig's shape per location: remove the old
// client (if any), add the new one, save, rolling back to the old UUID on
// any failure along the way so an in-progress rotation can never leave a
// location with no working client at all.
//
// Unlike the single-location version this replaces, there's no single link
// to return: callers build links afterward via GenerateExitConfigs, using
// db.GetVlessLocationUUIDs to read back what this just persisted. A
// failure partway through leaves whichever locations already succeeded
// provisioned and working — it does not roll back locations rotated
// earlier in the same call, since each one is independently usable the
// moment it's saved.
func (m *Manager) RotateConfig(database *db.DB, telegramID int64) error {
	user, err := database.GetByTelegramID(telegramID)
	if err != nil {
		return fmt.Errorf("load user: %w", err)
	}
	if user == nil {
		return fmt.Errorf("user %d not found", telegramID)
	}

	existing, err := database.GetVlessLocationUUIDs(telegramID)
	if err != nil {
		return fmt.Errorf("load existing locations: %w", err)
	}

	for _, exit := range m.cfg.Exits {
		if err := m.rotateLocation(database, telegramID, exit.Slug, existing[exit.Slug]); err != nil {
			return fmt.Errorf("rotate %s: %w", exit.Slug, err)
		}
	}

	m.logger.Printf("rotate config OK: telegram_id=%d locations=%d", telegramID, len(m.cfg.Exits))
	return nil
}

// ProvisionMissingLocations ensures telegramID has a UUID for every
// configured exit location, generating and persisting a fresh one for any
// location they don't already have — without touching locations they're
// already provisioned on.
//
// This is deliberately NOT "call RotateConfig if anything's missing":
// RotateConfig unconditionally reissues every configured location's UUID,
// so using it to top up a user who's only missing one location (e.g.
// someone migrated in from before multi-location existed, who already has
// a working "netherlands" row — see db's vless_locations backfill) would
// silently invalidate their already-working locations just because one
// other location happened to be new. This only ever adds what's absent.
func (m *Manager) ProvisionMissingLocations(database *db.DB, telegramID int64) error {
	user, err := database.GetByTelegramID(telegramID)
	if err != nil {
		return fmt.Errorf("load user: %w", err)
	}
	if user == nil {
		return fmt.Errorf("user %d not found", telegramID)
	}

	existing, err := database.GetVlessLocationUUIDs(telegramID)
	if err != nil {
		return fmt.Errorf("load existing locations: %w", err)
	}

	for _, exit := range m.cfg.Exits {
		if _, ok := existing[exit.Slug]; ok {
			continue // already provisioned — leave it alone
		}
		if err := m.rotateLocation(database, telegramID, exit.Slug, ""); err != nil {
			return fmt.Errorf("provision %s: %w", exit.Slug, err)
		}
	}
	return nil
}

// rotateLocation is RotateConfig's per-location step: remove the old
// client for this one location (if any), add a fresh one, and persist it,
// rolling back to oldUUID on any failure so this location is never left
// with nothing working.
func (m *Manager) rotateLocation(database *db.DB, telegramID int64, location, oldUUID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if oldUUID != "" {
		if err := m.RemoveUser(ctx, telegramID, location); err != nil {
			return fmt.Errorf("remove old user: %w", err)
		}
	}

	newUUID := uuid.NewString()

	if err := m.AddUser(ctx, newUUID, telegramID, location); err != nil {
		m.rollbackToOldUUID(ctx, telegramID, location, oldUUID)
		return fmt.Errorf("add user: %w", err)
	}

	if err := database.SetVlessLocationUUID(telegramID, location, newUUID); err != nil {
		if rmErr := m.RemoveUser(ctx, telegramID, location); rmErr != nil {
			m.logger.Printf("rotate config: cleanup of new user FAILED for telegram_id=%d location=%s: %v", telegramID, location, rmErr)
		}
		m.rollbackToOldUUID(ctx, telegramID, location, oldUUID)
		m.logger.Printf("rotate config: db save FAILED for telegram_id=%d location=%s: %v", telegramID, location, err)
		return fmt.Errorf("save uuid: %w", err)
	}

	return nil
}

// rollbackToOldUUID restores the previous client for one location after a
// failed rotation, so the UUID already stored in the database (untouched,
// since SetVlessLocationUUID hasn't been called yet at any rollback point)
// keeps working.
func (m *Manager) rollbackToOldUUID(ctx context.Context, telegramID int64, location, oldUUID string) {
	if oldUUID == "" {
		return // first-time provisioning: there was no previous client to restore
	}
	if err := m.AddUser(ctx, oldUUID, telegramID, location); err != nil {
		m.logger.Printf("rotate config: ROLLBACK FAILED for telegram_id=%d location=%s, old uuid could not be restored: %v",
			telegramID, location, err)
		return
	}
	m.logger.Printf("rotate config: rolled back to old uuid for telegram_id=%d location=%s after failed rotation", telegramID, location)
}

// SyncUsers re-registers every user's per-location VLESS client against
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
	locations, err := database.VlessProvisionedLocations()
	if err != nil {
		return fmt.Errorf("load provisioned locations: %w", err)
	}

	var added, alreadyRegistered, failed int
	for _, loc := range locations {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := m.AddUser(ctx, loc.UUID, loc.TelegramID, loc.Location)
		cancel()

		switch {
		case err == nil:
			added++
		case strings.Contains(strings.ToLower(err.Error()), "already exists"):
			alreadyRegistered++
		default:
			failed++
			m.logger.Printf("sync users: add telegram_id=%d location=%s uuid=%s: %v", loc.TelegramID, loc.Location, loc.UUID, err)
		}
	}

	m.logger.Printf("sync users: %d re-registered, %d already registered, %d failed (of %d total)",
		added, alreadyRegistered, failed, len(locations))
	return nil
}

// ActiveDeviceIPs returns the set of distinct source IPs currently
// connected under telegramID, across EVERY configured exit location. XRay
// tracks online IPs per email (see clientEmail), and this user has a
// different email per location, so "how many devices in total" means
// querying every location's online-IP list and taking the union: the same
// physical device showing up under two locations (e.g. switching servers)
// counts once, not twice.
//
// This is an approximation of "devices", not an exact count: it's really
// counting distinct source IPs, so multiple real devices behind one NAT
// (e.g. a shared home network) look like one, and one device that changes
// IP (switching between WiFi and cellular) can briefly look like two.
//
// Requires "statsUserOnline": true in ENTRY's policy config (see
// entry-config.json) — without it, XRay never populates this data, and
// every location's lookup returns NotFound, which this treats as "no
// active devices" rather than an error. That's indistinguishable here
// from the policy flag genuinely not being set, so a suspiciously-always-
// empty result is worth checking against the deployed config, not just
// trusted at face value.
func (m *Manager) ActiveDeviceIPs(ctx context.Context, telegramID int64) (map[string]bool, error) {
	ips := make(map[string]bool)
	for _, exit := range m.cfg.Exits {
		name := "user>>>" + clientEmail(telegramID, exit.Slug) + ">>>online"
		resp, err := m.statsClient.GetStatsOnlineIpList(ctx, &statscmd.GetStatsRequest{Name: name})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				continue // no tracked connections for this (user, location) yet
			}
			return nil, fmt.Errorf("get online ips for %s: %w", exit.Slug, err)
		}
		for ip := range resp.Ips {
			ips[ip] = true
		}
	}
	return ips, nil
}

// ActiveDeviceCount is ActiveDeviceIPs reduced to the number callers
// actually compare against a device limit.
func (m *Manager) ActiveDeviceCount(ctx context.Context, telegramID int64) (int, error) {
	ips, err := m.ActiveDeviceIPs(ctx, telegramID)
	if err != nil {
		return 0, err
	}
	return len(ips), nil
}

// OverLimitUser is one user whose cross-location active-device count
// exceeded the limit CheckDeviceLimits was called with.
type OverLimitUser struct {
	TelegramID int64
	Count      int
}

// CheckDeviceLimits scans every currently-provisioned user (see
// db.VlessProvisionedLocations) and reports anyone whose ActiveDeviceCount
// exceeds limit. Detection only — this never modifies any user's access;
// callers decide what, if anything, to do with the result (see
// runDeviceLimitCheck in main.go for why enforcement isn't automatic yet).
func (m *Manager) CheckDeviceLimits(database *db.DB, limit int) ([]OverLimitUser, error) {
	locations, err := database.VlessProvisionedLocations()
	if err != nil {
		return nil, fmt.Errorf("load provisioned locations: %w", err)
	}

	seen := make(map[int64]bool)
	var overLimit []OverLimitUser
	for _, loc := range locations {
		if seen[loc.TelegramID] {
			continue
		}
		seen[loc.TelegramID] = true

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		count, err := m.ActiveDeviceCount(ctx, loc.TelegramID)
		cancel()
		if err != nil {
			m.logger.Printf("check device limits: count for telegram_id=%d: %v", loc.TelegramID, err)
			continue
		}
		if count > limit {
			overLimit = append(overLimit, OverLimitUser{TelegramID: loc.TelegramID, Count: count})
		}
	}
	return overLimit, nil
}
