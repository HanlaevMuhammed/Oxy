package wg

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/crypto/curve25519"

	"oxy/db"
)

// Config holds the server-side WireGuard settings needed to provision and
// describe client peers.
type Config struct {
	Interface       string // e.g. "wg0"
	ServerEndpoint  string // host:port of the WireGuard listener
	ServerPublicKey string
	Subnet          string   // client pool, e.g. "10.67.0.0/24"
	DNS             []string // DNS servers pushed to clients
}

// Manager provisions and revokes WireGuard peers on the local wg0
// interface and renders client configs.
type Manager struct {
	cfg    Config
	logger *log.Logger
}

// NewManager builds a Manager from the given config, filling in defaults
// for the interface name and DNS servers if omitted.
func NewManager(cfg Config) *Manager {
	if cfg.Interface == "" {
		cfg.Interface = "wg0"
	}
	if len(cfg.DNS) == 0 {
		cfg.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	return &Manager{cfg: cfg, logger: newActionLogger("wireguard.log")}
}

// newActionLogger opens wireguard.log for append and returns a logger that
// writes to it. If the file can't be opened, actions are still logged to
// stderr so a permissions issue never silently drops audit trail.
func newActionLogger(path string) *log.Logger {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("wg: cannot open %s, falling back to stderr: %v", path, err)
		return log.New(os.Stderr, "[wireguard] ", log.LstdFlags)
	}
	return log.New(f, "", log.LstdFlags)
}

// CheckInterface verifies that the WireGuard interface exists and is
// manageable via the wg CLI. If it's missing, it tries to bring it up from
// the on-disk wg-quick config (/etc/wireguard/<iface>.conf), which is
// expected to already exist from the server's initial provisioning — this
// program never generates or holds the server's private key.
func (m *Manager) CheckInterface() error {
	if err := m.showInterface(); err == nil {
		m.logger.Printf("interface %s is up", m.cfg.Interface)
		return nil
	}

	m.logger.Printf("interface %s not found, attempting wg-quick up", m.cfg.Interface)
	cmd := exec.Command("wg-quick", "up", m.cfg.Interface)
	if out, err := cmd.CombinedOutput(); err != nil {
		m.logger.Printf("wg-quick up %s failed: %v (%s)", m.cfg.Interface, err, strings.TrimSpace(string(out)))
		return fmt.Errorf("wireguard interface %q is not available and could not be started: %w (%s)", m.cfg.Interface, err, strings.TrimSpace(string(out)))
	}

	if err := m.showInterface(); err != nil {
		return fmt.Errorf("interface %q still not available after wg-quick up: %w", m.cfg.Interface, err)
	}

	m.logger.Printf("interface %s started via wg-quick", m.cfg.Interface)
	return nil
}

func (m *Manager) showInterface() error {
	cmd := exec.Command("wg", "show", m.cfg.Interface)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("wg show %s: %w (%s)", m.cfg.Interface, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// GenerateKeyPair creates a new WireGuard-compatible Curve25519 key pair,
// returning the base64-encoded private and public keys.
func GenerateKeyPair() (privateKey, publicKey string, err error) {
	var priv [32]byte
	if _, err = rand.Read(priv[:]); err != nil {
		return "", "", fmt.Errorf("read random: %w", err)
	}

	// Clamp the scalar per RFC 7748 / the WireGuard key format.
	priv[0] &= 248
	priv[31] &= 127
	priv[31] |= 64

	pub, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return "", "", fmt.Errorf("derive public key: %w", err)
	}

	return base64.StdEncoding.EncodeToString(priv[:]), base64.StdEncoding.EncodeToString(pub), nil
}

// NextIP returns the first free address in the configured subnet (starting
// at .2, skipping the network and broadcast addresses) not present in used.
func (m *Manager) NextIP(used map[string]bool) (string, error) {
	_, ipNet, err := net.ParseCIDR(m.cfg.Subnet)
	if err != nil {
		return "", fmt.Errorf("parse subnet %q: %w", m.cfg.Subnet, err)
	}

	base := ipNet.IP.To4()
	if base == nil {
		return "", fmt.Errorf("subnet %q is not IPv4", m.cfg.Subnet)
	}

	for i := 2; i < 255; i++ {
		ip := net.IPv4(base[0], base[1], base[2], byte(i))
		if !ipNet.Contains(ip) {
			continue
		}
		candidate := ip.String()
		if !used[candidate] {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("no free ip addresses left in %s", m.cfg.Subnet)
}

// BuildClientConfig renders a wg-quick compatible client configuration.
func (m *Manager) BuildClientConfig(privateKey, clientIP string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Interface]\n")
	fmt.Fprintf(&b, "PrivateKey = %s\n", privateKey)
	fmt.Fprintf(&b, "Address = %s/32\n", clientIP)
	fmt.Fprintf(&b, "DNS = %s\n\n", strings.Join(m.cfg.DNS, ", "))
	fmt.Fprintf(&b, "[Peer]\n")
	fmt.Fprintf(&b, "PublicKey = %s\n", m.cfg.ServerPublicKey)
	fmt.Fprintf(&b, "Endpoint = %s\n", m.cfg.ServerEndpoint)
	fmt.Fprintf(&b, "AllowedIPs = 0.0.0.0/0, ::/0\n")
	fmt.Fprintf(&b, "PersistentKeepalive = 25\n")
	return b.String()
}

// AddPeer registers a client's public key with the WireGuard interface,
// restricted to its single assigned IP.
func (m *Manager) AddPeer(publicKey, clientIP string) error {
	cmd := exec.Command("wg", "set", m.cfg.Interface, "peer", publicKey, "allowed-ips", clientIP+"/32")
	out, err := cmd.CombinedOutput()
	if err != nil {
		m.logger.Printf("add peer FAILED: interface=%s peer=%s ip=%s error=%v output=%s",
			m.cfg.Interface, publicKey, clientIP, err, strings.TrimSpace(string(out)))
		return fmt.Errorf("wg set peer add: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	m.logger.Printf("add peer OK: interface=%s peer=%s ip=%s", m.cfg.Interface, publicKey, clientIP)
	return nil
}

// RemovePeer removes a client's public key from the WireGuard interface.
func (m *Manager) RemovePeer(publicKey string) error {
	if publicKey == "" {
		return nil
	}
	cmd := exec.Command("wg", "set", m.cfg.Interface, "peer", publicKey, "remove")
	out, err := cmd.CombinedOutput()
	if err != nil {
		m.logger.Printf("remove peer FAILED: interface=%s peer=%s error=%v output=%s",
			m.cfg.Interface, publicKey, err, strings.TrimSpace(string(out)))
		return fmt.Errorf("wg set peer remove: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	m.logger.Printf("remove peer OK: interface=%s peer=%s", m.cfg.Interface, publicKey)
	return nil
}

// RotateConfig removes any existing peer belonging to the user immediately,
// provisions a brand new key pair and IP, registers it with wg0, persists
// it to the database and returns the rendered client config.
//
// If anything after the old peer is removed fails (key generation, IP
// allocation, registering the new peer, or saving to the database), the old
// peer is transparently re-added so the user's previous config keeps
// working — the database is only updated once the new peer is confirmed
// live on the interface, so a failed rotation never leaves the user with a
// config that doesn't match reality.
func (m *Manager) RotateConfig(database *db.DB, telegramID int64) (string, error) {
	user, err := database.GetByTelegramID(telegramID)
	if err != nil {
		return "", fmt.Errorf("load user: %w", err)
	}
	if user == nil {
		return "", fmt.Errorf("user %d not found", telegramID)
	}

	oldPublicKey := user.ClientPublicKey
	oldClientIP := user.ClientIP

	if oldPublicKey != "" {
		if err := m.RemovePeer(oldPublicKey); err != nil {
			return "", fmt.Errorf("remove old peer: %w", err)
		}
	}

	used, err := database.UsedIPs()
	if err != nil {
		m.rollbackToOldPeer(telegramID, oldPublicKey, oldClientIP)
		return "", fmt.Errorf("load used ips: %w", err)
	}
	delete(used, oldClientIP) // the address just freed is reusable

	privateKey, publicKey, err := GenerateKeyPair()
	if err != nil {
		m.rollbackToOldPeer(telegramID, oldPublicKey, oldClientIP)
		return "", fmt.Errorf("generate keys: %w", err)
	}

	clientIP, err := m.NextIP(used)
	if err != nil {
		m.rollbackToOldPeer(telegramID, oldPublicKey, oldClientIP)
		return "", fmt.Errorf("allocate ip: %w", err)
	}

	if err := m.AddPeer(publicKey, clientIP); err != nil {
		m.rollbackToOldPeer(telegramID, oldPublicKey, oldClientIP)
		return "", fmt.Errorf("add peer: %w", err)
	}

	config := m.BuildClientConfig(privateKey, clientIP)

	if err := database.UpdateConfig(telegramID, config, clientIP, privateKey, publicKey); err != nil {
		if rmErr := m.RemovePeer(publicKey); rmErr != nil {
			m.logger.Printf("rotate config: cleanup of new peer FAILED for telegram_id=%d: %v", telegramID, rmErr)
		}
		m.rollbackToOldPeer(telegramID, oldPublicKey, oldClientIP)
		m.logger.Printf("rotate config: db save FAILED for telegram_id=%d: %v", telegramID, err)
		return "", fmt.Errorf("save config: %w", err)
	}

	m.logger.Printf("rotate config OK: telegram_id=%d ip=%s peer=%s", telegramID, clientIP, publicKey)
	return config, nil
}

// rollbackToOldPeer restores the previous peer on the interface after a
// failed rotation, so the config already stored in the database (untouched,
// since UpdateConfig hasn't been called yet at any rollback point) keeps
// working for the user.
func (m *Manager) rollbackToOldPeer(telegramID int64, publicKey, clientIP string) {
	if publicKey == "" || clientIP == "" {
		return // first-time provisioning: there was no previous peer to restore
	}
	if err := m.AddPeer(publicKey, clientIP); err != nil {
		m.logger.Printf("rotate config: ROLLBACK FAILED for telegram_id=%d, old peer %s could not be restored: %v",
			telegramID, publicKey, err)
		return
	}
	m.logger.Printf("rotate config: rolled back to old peer for telegram_id=%d after failed rotation", telegramID)
}
