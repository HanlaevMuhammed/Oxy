package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"

	"oxy/admin"
	"oxy/bot"
	"oxy/db"
	"oxy/vless"
	"oxy/web"
	"oxy/wg"
)

// Config mirrors config.yaml.
type Config struct {
	BotToken string `yaml:"bot_token"`
	// Domain is the cabinet/API's own public host — everything this
	// backend serves itself (cabinet links, /api/sub and other VPN-client
	// endpoints, /privacy, /instruction, /referral). Points directly at the
	// origin, bypassing Cloudflare, so it stays fast on mobile networks for
	// things fetched often (Happ re-polling /api/sub, opening the cabinet).
	// See WebsiteDomain for the one link that must NOT use this value.
	Domain string `yaml:"domain"`
	// WebsiteDomain is the separate marketing site's host (site/, served
	// directly by nginx — the Go backend has no route for it), left behind
	// Cloudflare. Only used for the one link that must point there instead
	// of Domain: the bot's /terms.html link (site/terms.html, a static
	// file — unlike /privacy, which is this backend's own route despite
	// the similar name, and correctly uses Domain).
	WebsiteDomain     string `yaml:"website_domain"`
	ServerEndpoint    string `yaml:"server_endpoint"`
	ServerPublicKey   string `yaml:"server_public_key"`
	SBPPhone          string `yaml:"sbp_phone"`
	SBPBank           string `yaml:"sbp_bank"`
	SBPName           string `yaml:"sbp_name"`
	Support           string `yaml:"support"`
	CryptoBotToken    string `yaml:"cryptobot_token"`
	PlategaMerchantID string `yaml:"platega_merchant_id"`
	PlategaSecret     string `yaml:"platega_secret"`
	AdminTelegramID   int64  `yaml:"admin_telegram_id"`
	ListenPort        string `yaml:"listen_port"`
	TrialChannel      string `yaml:"trial_channel"`

	// VLESS (XRay), alongside WireGuard — see the vless package. vless_uuid
	// isn't read here: it's only a seed/test client for XRay's own static
	// config.json (see vless/README.md), not something the Go backend's
	// runtime needs.
	XrayEnabled     bool   `yaml:"xray_enabled"`
	XrayAPIAddr     string `yaml:"xray_api_addr"`
	VlessPublicHost string `yaml:"vless_public_host"`
	VlessPort       int    `yaml:"vless_port"`
	VlessWSPath     string `yaml:"vless_ws_path"`
	// Reality — a second, TLS-look-alike inbound alongside plain WS (see
	// vless/README.md). VlessRealityPort == 0 means Reality isn't deployed
	// on this server: main.go leaves vless.Config.RealityInboundTag empty,
	// which makes every Reality-specific code path a no-op — WS keeps
	// working completely unaffected either way. The private key itself
	// never appears here, same as WireGuard's server private key never
	// appears in this app's config — only in XRay's own config.json.
	VlessRealityPort int    `yaml:"vless_reality_port"`
	VlessFingerprint string `yaml:"vless_fingerprint"`
	VlessPublicKey   string `yaml:"vless_public_key"`
	VlessShortID     string `yaml:"vless_short_id"`
	VlessSNI         string `yaml:"vless_sni"`

	// gRPC — a third inbound, alongside WS (and optionally Reality): plain
	// VLESS over HTTP/2, no TLS, no Reality keys, harder for DPI to single
	// out than raw WS. VlessGrpcPort == 0 means gRPC isn't deployed on this
	// server, same additive contract as Reality above.
	VlessGrpcPort        int    `yaml:"vless_grpc_port"`
	VlessGrpcServiceName string `yaml:"vless_grpc_service_name"`

	// Exits lists the EXIT locations users can pick, keyed by lowercase
	// slug (e.g. "netherlands", "london") — that key becomes
	// vless.ExitLocation.Slug, used in the per-user routing email tag (see
	// vless.clientEmail) and matched by entry-config.json's per-location
	// "regexp:loc-<slug>@" routing rule. uuid/client_uuid below are NOT
	// read by the Go backend (same as vless_uuid above) — they're only the
	// static seed/test clients baked into entry-config.json for manually
	// verifying each location's route works.
	Exits map[string]struct {
		UUID       string `yaml:"uuid"`
		ClientUUID string `yaml:"client_uuid"`
		// Flag/Status are purely cosmetic — see vless.ExitLocation.Fragment.
		// Status is the mechanism for marking a location not-yet-usable
		// (e.g. "Soon") without a code change: set/unset it here and
		// restart, no redeploy of Go code needed.
		Flag   string `yaml:"flag"`
		Status string `yaml:"status"`
	} `yaml:"exits"`

	// Admin panel (see admin/) — /admin, email+password then an emailed
	// 6-digit code. AdminPasswordHash is a bcrypt hash, never the plaintext
	// password — generate one with: ./oxy -hash-password
	AdminEmail        string `yaml:"admin_email"`
	AdminPasswordHash string `yaml:"admin_password_hash"`
	SMTPHost          string `yaml:"smtp_host"`
	SMTPPort          string `yaml:"smtp_port"`
	SMTPUser          string `yaml:"smtp_user"`
	SMTPPass          string `yaml:"smtp_pass"`
	SMTPFrom          string `yaml:"smtp_from"`

	// Server monitoring (see admin/monitor.go, cmd/metrics-agent) — every
	// entry in MonitoredServers is polled every 60s at
	// http://<host>:<MetricsPort>/metrics unless Enabled is false (e.g. a
	// broken location, kept in the list rather than deleted so re-enabling
	// it later is a one-line change). MetricsToken must match the -token
	// (or $METRICS_TOKEN) the metrics-agent binary on each server was
	// started with — the same token is shared by every server.
	MetricsPort      string `yaml:"metrics_port"`
	MetricsToken     string `yaml:"metrics_token"`
	MonitoredServers []struct {
		Name    string `yaml:"name"`
		Host    string `yaml:"host"`
		Enabled bool   `yaml:"enabled"`
	} `yaml:"monitored_servers"`
}

// exitLocations converts cfg.Exits (an unordered YAML map) into a stably-
// ordered slice — map iteration order is randomized in Go, and a user's
// subscription links reshuffling between fetches would be a confusing,
// pointless side effect of that. Ordered alphabetically by slug; display
// names are the slug capitalized, which covers all five current locations
// (Netherlands, London, Helsinki, Paris, Vienna) — a location whose name
// isn't a simple single-word capitalization would need an explicit "name"
// field added to config.yaml's exits entries instead of this derivation.
func exitLocations(exits map[string]struct {
	UUID       string `yaml:"uuid"`
	ClientUUID string `yaml:"client_uuid"`
	Flag       string `yaml:"flag"`
	Status     string `yaml:"status"`
}) []vless.ExitLocation {
	slugs := make([]string, 0, len(exits))
	for slug := range exits {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	out := make([]vless.ExitLocation, 0, len(slugs))
	for _, slug := range slugs {
		name := slug
		if len(name) > 0 {
			name = strings.ToUpper(name[:1]) + name[1:]
		}
		out = append(out, vless.ExitLocation{
			Slug:   slug,
			Name:   name,
			Flag:   exits[slug].Flag,
			Status: exits[slug].Status,
		})
	}
	return out
}

// metricsURL builds the metrics-agent URL for a server, or "" if either
// piece is unconfigured — admin.Handler treats an empty URL as "don't
// monitor this server" rather than an error, so a server left unconfigured
// just doesn't appear in metrics/alerts instead of crashing the loop.
func metricsURL(host, port string) string {
	if host == "" || port == "" {
		return ""
	}
	return "http://" + host + ":" + port + "/metrics"
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// hashPasswordCLI implements `./oxy -hash-password`: prompts for a
// password on stdin and prints its bcrypt hash, for pasting into
// config.yaml's admin_password_hash. Reads the password in plain text
// (no terminal echo suppression) rather than pulling in golang.org/x/term
// for a one-time local setup step — clear your terminal scrollback
// afterward if that matters in your environment.
func hashPasswordCLI() {
	fmt.Print("Enter admin password: ")
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		log.Fatalf("read password: %v", scanner.Err())
	}
	password := strings.TrimSpace(scanner.Text())
	if password == "" {
		log.Fatal("password must not be empty")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		log.Fatalf("hash password: %v", err)
	}
	fmt.Printf("\nadmin_password_hash: \"%s\"\n", hash)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-hash-password" {
		hashPasswordCLI()
		return
	}

	cfg, err := loadConfig("config.yaml")
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	database, err := db.Open("oxy.db")
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer database.Close()

	wgManager := wg.NewManager(wg.Config{
		Interface:       "wg0",
		ServerEndpoint:  cfg.ServerEndpoint,
		ServerPublicKey: cfg.ServerPublicKey,
		Subnet:          "10.67.0.0/24",
		DNS:             []string{"1.1.1.1", "8.8.8.8"},
	})

	if err := wgManager.CheckInterface(); err != nil {
		log.Printf("warning: wg0 is not ready yet: %v", err)
	} else {
		log.Println("wg0 interface detected")
	}

	// VLESS+Reality is an addition alongside WireGuard, not a replacement,
	// and is entirely optional — nil vlessManager just means /api/vless
	// answers 503 instead of being wired up.
	var vlessManager *vless.Manager
	if cfg.XrayEnabled {
		// realityInboundTag/grpcInboundTag left empty (that transport off)
		// unless its port is actually configured — see
		// vless.Config.RealityInboundTag/GrpcInboundTag's own comments for
		// why this is what keeps each transport fully additive.
		var realityInboundTag string
		if cfg.VlessRealityPort != 0 {
			realityInboundTag = "vless-reality-in"
		}
		var grpcInboundTag string
		if cfg.VlessGrpcPort != 0 {
			grpcInboundTag = "vless-grpc-in"
		}
		fingerprint := cfg.VlessFingerprint
		if fingerprint == "" {
			fingerprint = "chrome"
		}
		grpcServiceName := cfg.VlessGrpcServiceName
		if grpcServiceName == "" {
			grpcServiceName = "vless-grpc"
		}

		vlessManager, err = vless.NewManager(vless.Config{
			XrayAPIAddr:       cfg.XrayAPIAddr,
			PublicHost:        cfg.VlessPublicHost,
			Port:              cfg.VlessPort,
			WSPath:            cfg.VlessWSPath,
			RealityInboundTag: realityInboundTag,
			RealityPort:       cfg.VlessRealityPort,
			SNI:               cfg.VlessSNI,
			Fingerprint:       fingerprint,
			PublicKey:         cfg.VlessPublicKey,
			ShortID:           cfg.VlessShortID,
			GrpcInboundTag:    grpcInboundTag,
			GrpcPort:          cfg.VlessGrpcPort,
			GrpcServiceName:   grpcServiceName,
			Exits:             exitLocations(cfg.Exits),
		})
		if err != nil {
			log.Printf("warning: vless/xray not available: %v", err)
			vlessManager = nil
		} else {
			// Logged explicitly, not just inferred from config: this is the
			// single fastest way to confirm what a RUNNING process actually
			// loaded, as opposed to what config.yaml or the source on disk
			// currently say — a stale binary or an out-of-sync deployed
			// config.yaml (gitignored, never auto-synced from this repo)
			// will show up here immediately instead of needing a full
			// end-to-end subscription fetch to notice.
			log.Printf("vless/xray manager initialized (reality=%v grpc=%v)",
				realityInboundTag != "", grpcInboundTag != "")
		}
	}

	// XRay keeps its VLESS client list only in memory — a restart (crash,
	// manual, automatic) reloads its static config.json, which has only
	// the seed/test clients, and silently drops every real user
	// AddUser/RotateConfig ever added, even though their stored link keeps
	// looking correct. Run once immediately, then on a timer: XRay can
	// restart at any point while oxy keeps running, not just the other
	// way around, so a startup-only sync wouldn't cover that case.
	var stopVlessSync context.CancelFunc
	var stopDeviceLimitCheck context.CancelFunc
	if vlessManager != nil {
		syncCtx, cancel := context.WithCancel(context.Background())
		stopVlessSync = cancel
		go runVlessSync(syncCtx, vlessManager, database)

		limitCtx, limitCancel := context.WithCancel(context.Background())
		stopDeviceLimitCheck = limitCancel
		go runDeviceLimitCheck(limitCtx, vlessManager, database)
	}

	// Partner leaderboard contest resets monthly (see
	// db.ResetReferralLeaderboard, web/templates/referral.html's rules).
	// Always runs, independent of XRay/VLESS being configured.
	resetCtx, stopReferralReset := context.WithCancel(context.Background())
	go runReferralLeaderboardReset(resetCtx, database)

	telegramBot, err := bot.New(bot.Config{
		Token:             cfg.BotToken,
		Domain:            cfg.Domain,
		WebsiteDomain:     cfg.WebsiteDomain,
		SBPPhone:          cfg.SBPPhone,
		SBPBank:           cfg.SBPBank,
		SBPName:           cfg.SBPName,
		Support:           cfg.Support,
		CryptoBotToken:    cfg.CryptoBotToken,
		PlategaMerchantID: cfg.PlategaMerchantID,
		PlategaSecret:     cfg.PlategaSecret,
		AdminTelegramID:   cfg.AdminTelegramID,
		TrialChannel:      cfg.TrialChannel,
	}, database, wgManager)
	if err != nil {
		log.Fatalf("init bot: %v", err)
	}

	go telegramBot.Run()
	log.Println("telegram bot started")

	handler, err := web.NewHandler(database, wgManager, vlessManager, telegramBot, web.Config{
		Domain:            cfg.Domain,
		SBPPhone:          cfg.SBPPhone,
		SBPBank:           cfg.SBPBank,
		SBPName:           cfg.SBPName,
		CryptoBotToken:    cfg.CryptoBotToken,
		PlategaMerchantID: cfg.PlategaMerchantID,
		PlategaSecret:     cfg.PlategaSecret,
		BotUsername:       telegramBot.Username(),
	}, "web/templates")
	if err != nil {
		log.Fatalf("init web handler: %v", err)
	}

	monitoredServers := make([]admin.ServerMonitoring, 0, len(cfg.MonitoredServers))
	for _, s := range cfg.MonitoredServers {
		monitoredServers = append(monitoredServers, admin.ServerMonitoring{
			Name:       s.Name,
			Host:       s.Host,
			MetricsURL: metricsURL(s.Host, cfg.MetricsPort),
			Enabled:    s.Enabled,
		})
	}

	adminHandler, err := admin.NewHandler(database, wgManager, vlessManager, telegramBot, admin.Config{
		AdminEmail:        cfg.AdminEmail,
		AdminPasswordHash: cfg.AdminPasswordHash,
		SMTPHost:          cfg.SMTPHost,
		SMTPPort:          cfg.SMTPPort,
		SMTPUser:          cfg.SMTPUser,
		SMTPPass:          cfg.SMTPPass,
		SMTPFrom:          cfg.SMTPFrom,
		Servers:           monitoredServers,
		MetricsToken:      cfg.MetricsToken,
	}, "admin/templates")
	if err != nil {
		log.Fatalf("init admin handler: %v", err)
	}

	monitorCtx, cancelMonitor := context.WithCancel(context.Background())
	go adminHandler.StartMonitoring(monitorCtx)
	log.Println("server monitoring started")

	// SecurityMiddleware (ban list + rate limit) applies to everything —
	// the public site/API and the admin panel alike — so it has to sit on
	// a router in front of both, not inside either one individually.
	router := chi.NewRouter()
	router.Use(adminHandler.SecurityMiddleware)
	router.Mount("/admin", adminHandler.Routes())
	router.Mount("/", handler.Routes())

	srv := &http.Server{
		Addr:    ":" + cfg.ListenPort,
		Handler: router,
	}

	go func() {
		log.Printf("web server listening on :%s", cfg.ListenPort)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("web server: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	log.Println("shutting down...")

	cancelMonitor()
	telegramBot.Stop()

	stopReferralReset()

	if stopVlessSync != nil {
		stopVlessSync()
	}

	if stopDeviceLimitCheck != nil {
		stopDeviceLimitCheck()
	}

	if vlessManager != nil {
		if err := vlessManager.Close(); err != nil {
			log.Printf("close vless manager: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("shutdown error: %v", err)
	}

	log.Println("goodbye")
}

// runVlessSync re-registers every provisioned VLESS user with XRay, once
// immediately and then on a timer, until ctx is cancelled. See
// vless.Manager.SyncUsers for why this must run on a timer and not just at
// oxy's own startup: XRay can restart independently of oxy.
func runVlessSync(ctx context.Context, vlessManager *vless.Manager, database *db.DB) {
	const syncInterval = 5 * time.Minute

	sync := func() {
		if err := vlessManager.SyncUsers(database); err != nil {
			log.Printf("warning: vless sync failed: %v", err)
		}
	}

	sync()

	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sync()
		}
	}
}

// deviceLimit is the number of concurrent devices (approximated by
// distinct source IPs across all exit locations combined — see
// vless.Manager.ActiveDeviceIPs) a subscription is meant to allow.
//
// Not enforced automatically — see runDeviceLimitCheck. IP-based counting
// is only an approximation of "devices" (shared NAT undercounts, a device
// switching networks briefly overcounts), so this starts as detection
// only: log what's actually happening in practice before deciding whether
// to notify affected users or actively restrict access.
const deviceLimit = 3

// runDeviceLimitCheck periodically logs (does not act on) any user whose
// cross-location active-device count exceeds deviceLimit, once immediately
// and then every checkInterval, until ctx is cancelled — same immediate-
// plus-ticker shape as runVlessSync, for the same reason: this should
// start observing right away, not wait a full interval after startup.
func runDeviceLimitCheck(ctx context.Context, vlessManager *vless.Manager, database *db.DB) {
	const checkInterval = 15 * time.Minute

	check := func() {
		overLimit, err := vlessManager.CheckDeviceLimits(database, deviceLimit)
		if err != nil {
			log.Printf("warning: device limit check failed: %v", err)
			return
		}
		for _, u := range overLimit {
			log.Printf("device limit: telegram_id=%d has %d active devices (limit %d)", u.TelegramID, u.Count, deviceLimit)
		}
	}

	check()

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

// runReferralLeaderboardReset zeroes the partner leaderboard's monthly
// ranking (db.ResetReferralLeaderboard) once a day, but only takes effect
// on the 1st of the month — checked immediately on startup and then once
// per checkInterval, until ctx is cancelled.
//
// The startup check is deliberately gated the same way as the ticker, not
// unconditional: this only runs once per process start, but a process can
// restart many times a day (deploys, crashes), and an unconditional reset
// on every restart would wipe the contest's standings constantly instead
// of monthly. Checking "is it day 1" on both the startup call and every
// tick, rather than tracking "have I already reset this month" in
// separate persisted state, is sufficient: the reset itself
// (UPDATE ... SET referral_earned_days = 0) is idempotent, so firing more
// than once on the 1st itself (e.g. several restarts that day) changes
// nothing further, and the day-1 condition can only ever be true on one
// calendar day per month in the first place.
func runReferralLeaderboardReset(ctx context.Context, database *db.DB) {
	const checkInterval = 24 * time.Hour

	resetIfFirstOfMonth := func() {
		if time.Now().Day() != 1 {
			return
		}
		if err := database.ResetReferralLeaderboard(); err != nil {
			log.Printf("warning: reset referral leaderboard failed: %v", err)
			return
		}
		log.Println("referral leaderboard reset for new month")
	}

	resetIfFirstOfMonth()

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			resetIfFirstOfMonth()
		}
	}
}
