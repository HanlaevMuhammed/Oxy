package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"oxy/db"
)

// agentMetrics mirrors the JSON body cmd/metrics-agent's /metrics endpoint
// returns.
type agentMetrics struct {
	CPUPercent  float64 `json:"cpu_percent"`
	RAMPercent  float64 `json:"ram_percent"`
	DiskPercent float64 `json:"disk_percent"`
}

const (
	monitorInterval = 60 * time.Second
	metricRetention = 30 * 24 * time.Hour
	pruneInterval   = 24 * time.Hour
	alertCooldown   = 15 * time.Minute

	cpuAlertThreshold  = 90.0
	ramAlertThreshold  = 90.0
	diskAlertThreshold = 90.0
)

// StartMonitoring runs the background monitoring loop until ctx is
// cancelled: every 60s, polls ENTRY's and EXIT's metrics agents, records a
// server_metrics row for each, and alerts the operator over Telegram on
// unreachability or high resource usage. Start it as
// `go adminHandler.StartMonitoring(ctx)` from main.go — a no-op (after one
// immediate check) if EntryMetricsURL/ExitMetricsURL aren't configured.
func (h *Handler) StartMonitoring(ctx context.Context) {
	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()

	h.checkServers(ctx)
	lastPrune := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.checkServers(ctx)
			if time.Since(lastPrune) > pruneInterval {
				if err := h.db.PruneMetrics(time.Now().Add(-metricRetention)); err != nil {
					log.Printf("admin: prune old metrics: %v", err)
				}
				lastPrune = time.Now()
			}
		}
	}
}

func (h *Handler) checkServers(ctx context.Context) {
	for _, server := range h.cfg.Servers {
		if !server.Enabled {
			continue
		}
		h.checkOneServer(ctx, server)
	}
}

func (h *Handler) checkOneServer(ctx context.Context, server ServerMonitoring) {
	if server.MetricsURL == "" {
		return
	}

	metric := db.ServerMetric{Server: server.Name}

	m, err := h.pollAgent(ctx, server.MetricsURL)
	if err != nil {
		log.Printf("admin: poll %s metrics agent: %v", server.Name, err)
		metric.Reachable = false
		h.raiseAlertWithCooldown("down:"+server.Name, "critical",
			fmt.Sprintf("🔴 КРИТИЧНО: Сервер %s недоступен. Что делать: проверьте SSH, если не работает — VNC в панели AEZA.", server.Name),
			alertCooldown)
	} else {
		metric.Reachable = true
		metric.CPUPercent = m.CPUPercent
		metric.RAMPercent = m.RAMPercent
		metric.DiskPercent = m.DiskPercent

		if m.CPUPercent >= cpuAlertThreshold {
			h.raiseAlertWithCooldown("cpu:"+server.Name, "warning",
				fmt.Sprintf("🟡 ВНИМАНИЕ: Сервер %s CPU %.0f%%. Что делать: ssh %s 'top'", server.Name, m.CPUPercent, server.Host),
				alertCooldown)
		}
		if m.RAMPercent >= ramAlertThreshold {
			h.raiseAlertWithCooldown("ram:"+server.Name, "warning",
				fmt.Sprintf("🟡 ВНИМАНИЕ: Сервер %s RAM %.0f%%. Что делать: ssh %s 'free -h'", server.Name, m.RAMPercent, server.Host),
				alertCooldown)
		}
		if m.DiskPercent >= diskAlertThreshold {
			h.raiseAlertWithCooldown("disk:"+server.Name, "warning",
				fmt.Sprintf("🟡 ВНИМАНИЕ: Сервер %s диск %.0f%%. Что делать: ssh %s 'df -h'", server.Name, m.DiskPercent, server.Host),
				alertCooldown)
		}
	}

	if err := h.db.RecordMetric(metric); err != nil {
		log.Printf("admin: record metric for %s: %v", server.Name, err)
	}
}

// pollAgent fetches and decodes one metrics-agent response, authenticated
// with the shared bearer token (see cmd/metrics-agent and Config.MetricsToken).
func (h *Handler) pollAgent(ctx context.Context, url string) (*agentMetrics, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.MetricsToken)

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent returned status %d", resp.StatusCode)
	}

	var m agentMetrics
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decode agent response: %w", err)
	}
	return &m, nil
}

// serverMetricsView is one server's card on the metrics page: its latest
// sample (if any) plus a short recent-history table.
type serverMetricsView struct {
	Name      string
	Enabled   bool
	Latest    db.ServerMetric
	HasLatest bool
	History   []db.ServerMetric
}

type metricsPageView struct {
	CSRFToken string
	Servers   []serverMetricsView
}

// metricsPage handles GET /admin/metrics — current CPU/RAM/disk for every
// configured server plus a short recent-history table each, both sourced
// from what StartMonitoring has already recorded (this page never polls
// the agents itself, only reads what's in server_metrics).
func (h *Handler) metricsPage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r)

	latest, err := h.db.LatestMetrics()
	if err != nil {
		log.Printf("admin: latest metrics: %v", err)
	}

	servers := make([]serverMetricsView, 0, len(h.cfg.Servers))
	for _, s := range h.cfg.Servers {
		history, err := h.db.MetricHistory(s.Name, 60)
		if err != nil {
			log.Printf("admin: metric history for %s: %v", s.Name, err)
		}
		m, has := latest[s.Name]
		servers = append(servers, serverMetricsView{
			Name:      s.Name,
			Enabled:   s.Enabled,
			Latest:    m,
			HasLatest: has,
			History:   history,
		})
	}

	renderHTML(w, h.templates, "metrics.html", metricsPageView{
		CSRFToken: sess.csrfToken,
		Servers:   servers,
	})
}
