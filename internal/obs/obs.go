// Package obs exposes the Prometheus metrics surface of javdb-watcher.
package obs

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the 13 jw_* metric families plus their registry.
type Metrics struct {
	Registry *prometheus.Registry

	MTeamConfigured           prometheus.Gauge
	LoopLastSuccess           *prometheus.GaugeVec
	LoopIterations            *prometheus.CounterVec
	Paused                    *prometheus.GaugeVec
	DryRun                    prometheus.Gauge
	UpstreamRequests          *prometheus.CounterVec
	AddPendingCount           prometheus.Gauge
	AddPendingOldestAge       prometheus.Gauge
	HandoffsTotal             *prometheus.CounterVec
	SkippedTotal              *prometheus.CounterVec
	ScreenVocabularyOK        prometheus.Gauge
	ListItemsWaitingForMagnet prometheus.Gauge
	ListRemovalsPending       prometheus.Gauge
}

var (
	loopNames      = []string{"poll", "subscription"}
	loopResults    = []string{"ok", "error"}
	pausedReasons  = []string{"token_invalid", "list_gone"}
	upstreamNames  = []string{"javdb", "mteam", "qbittorrent"}
	upstreamResult = []string{"ok", "transient", "permanent"}
	skipReasons    = []string{"compilation", "long_form"}
)

// New registers every metric family and initializes all label combinations so
// /metrics carries the full schema from the first scrape.
func New() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		Registry: reg,
		MTeamConfigured: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "mteam_configured",
			Help:      "Whether M-Team is configured and enabled (0 or 1).",
		}),
		LoopLastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "loop_last_success_timestamp_seconds",
			Help:      "Unix timestamp of the last successful round per loop.",
		}, []string{"loop"}),
		LoopIterations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "jw",
			Name:      "loop_iterations_total",
			Help:      "Loop iterations by loop and result.",
		}, []string{"loop", "result"}),
		Paused: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "paused",
			Help:      "Terminal pause state by reason (0 or 1).",
		}, []string{"reason"}),
		DryRun: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "dry_run",
			Help:      "Whether the process runs in dry-run mode (0 or 1).",
		}),
		UpstreamRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "jw",
			Name:      "upstream_requests_total",
			Help:      "Upstream requests by upstream and result.",
		}, []string{"upstream", "result"}),
		AddPendingCount: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "add_pending_count",
			Help:      "Number of versions waiting to be added to qBittorrent.",
		}),
		AddPendingOldestAge: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "add_pending_oldest_age_seconds",
			Help:      "Age in seconds of the oldest version waiting to be added.",
		}),
		HandoffsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "jw",
			Name:      "handoffs_total",
			Help:      "Versions handed off to qBittorrent by loop.",
		}, []string{"loop"}),
		SkippedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "jw",
			Name:      "skipped_total",
			Help:      "Subscription items filtered out by reason.",
		}, []string{"reason"}),
		ScreenVocabularyOK: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "screen_vocabulary_ok",
			Help:      "Whether the tag vocabulary used by the subscription screen is available (0 or 1).",
		}),
		ListItemsWaitingForMagnet: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "list_items_waiting_for_magnet",
			Help:      "List items with no magnet available in the latest round.",
		}),
		ListRemovalsPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "jw",
			Name:      "list_removals_pending",
			Help:      "Handed-off list versions still waiting to be removed from the JavDB list.",
		}),
	}

	reg.MustRegister(
		m.MTeamConfigured, m.LoopLastSuccess, m.LoopIterations, m.Paused,
		m.DryRun, m.UpstreamRequests, m.AddPendingCount, m.AddPendingOldestAge,
		m.HandoffsTotal, m.SkippedTotal, m.ScreenVocabularyOK,
		m.ListItemsWaitingForMagnet, m.ListRemovalsPending,
	)

	for _, loop := range loopNames {
		m.LoopLastSuccess.WithLabelValues(loop).Set(0)
		for _, result := range loopResults {
			m.LoopIterations.WithLabelValues(loop, result).Add(0)
		}
		m.HandoffsTotal.WithLabelValues(loop).Add(0)
	}
	for _, reason := range pausedReasons {
		m.Paused.WithLabelValues(reason).Set(0)
	}
	for _, upstream := range upstreamNames {
		for _, result := range upstreamResult {
			m.UpstreamRequests.WithLabelValues(upstream, result).Add(0)
		}
	}
	for _, reason := range skipReasons {
		m.SkippedTotal.WithLabelValues(reason).Add(0)
	}
	m.MTeamConfigured.Set(0)
	m.DryRun.Set(0)
	m.AddPendingCount.Set(0)
	m.AddPendingOldestAge.Set(0)
	m.ScreenVocabularyOK.Set(0)
	m.ListItemsWaitingForMagnet.Set(0)
	m.ListRemovalsPending.Set(0)

	return m
}

// Handler serves /metrics and answers 404 for every other path.
func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	return mux
}

// SetMTeamConfigured records whether M-Team is available.
func (m *Metrics) SetMTeamConfigured(configured bool) {
	if configured {
		m.MTeamConfigured.Set(1)
		return
	}
	m.MTeamConfigured.Set(0)
}

// SetDryRun records the process dry-run flag.
func (m *Metrics) SetDryRun(dryRun bool) {
	if dryRun {
		m.DryRun.Set(1)
		return
	}
	m.DryRun.Set(0)
}

// SetPaused records terminal pause state for a reason.
func (m *Metrics) SetPaused(reason string, paused bool) {
	if paused {
		m.Paused.WithLabelValues(reason).Set(1)
		return
	}
	m.Paused.WithLabelValues(reason).Set(0)
}

// RecordLoopIteration counts one loop round outcome.
func (m *Metrics) RecordLoopIteration(loop string, err error) {
	if err != nil {
		m.LoopIterations.WithLabelValues(loop, "error").Inc()
		return
	}
	m.LoopIterations.WithLabelValues(loop, "ok").Inc()
	m.LoopLastSuccess.WithLabelValues(loop).Set(float64(time.Now().Unix()))
}

// RecordLoopSuccess sets the last-success timestamp for a loop.
func (m *Metrics) RecordLoopSuccess(loop string, at time.Time) {
	m.LoopLastSuccess.WithLabelValues(loop).Set(float64(at.Unix()))
}

// RecordUpstream counts one upstream request by result.
func (m *Metrics) RecordUpstream(upstream, result string) {
	m.UpstreamRequests.WithLabelValues(upstream, result).Inc()
}

// IncHandoff counts one handed-off version for a loop.
func (m *Metrics) IncHandoff(loop string) {
	m.HandoffsTotal.WithLabelValues(loop).Inc()
}

// IncSkip counts one screened-out subscription item.
func (m *Metrics) IncSkip(reason string) {
	m.SkippedTotal.WithLabelValues(reason).Inc()
}

// SetScreenVocabularyOK records whether the tag vocabulary was readable.
func (m *Metrics) SetScreenVocabularyOK(ok bool) {
	if ok {
		m.ScreenVocabularyOK.Set(1)
		return
	}
	m.ScreenVocabularyOK.Set(0)
}

// SetListWaiting records the latest round's waiting-for-magnet count.
func (m *Metrics) SetListWaiting(n int) {
	m.ListItemsWaitingForMagnet.Set(float64(n))
}

// SetBacklog records pending add counts and the oldest pending age.
func (m *Metrics) SetBacklog(pending int, oldestAge time.Duration, removalsPending int) {
	m.AddPendingCount.Set(float64(pending))
	if oldestAge < 0 {
		oldestAge = 0
	}
	m.AddPendingOldestAge.Set(oldestAge.Seconds())
	m.ListRemovalsPending.Set(float64(removalsPending))
}
