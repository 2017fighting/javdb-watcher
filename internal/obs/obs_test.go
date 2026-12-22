package obs_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/obs"
)

func TestMetricsHandlerExposesAllThirteenMetrics(t *testing.T) {
	m := obs.New()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	names := []string{
		"jw_mteam_configured",
		"jw_loop_last_success_timestamp_seconds",
		"jw_loop_iterations_total",
		"jw_paused",
		"jw_dry_run",
		"jw_upstream_requests_total",
		"jw_add_pending_count",
		"jw_add_pending_oldest_age_seconds",
		"jw_handoffs_total",
		"jw_skipped_total",
		"jw_screen_vocabulary_ok",
		"jw_list_items_waiting_for_magnet",
		"jw_list_removals_pending",
	}
	for _, name := range names {
		if !strings.Contains(body, "\n"+name) && !strings.Contains(body, "# HELP "+name) {
			t.Errorf("missing metric %q in:\n%s", name, body)
		}
	}
	for _, labels := range []string{
		`loop="poll"`, `loop="subscription"`, `result="ok"`, `result="error"`,
		`reason="token_invalid"`, `reason="list_gone"`,
		`upstream="javdb"`, `upstream="mteam"`, `upstream="qbittorrent"`,
		`result="transient"`, `result="permanent"`,
		`reason="compilation"`, `reason="long_form"`,
	} {
		if !strings.Contains(body, labels) {
			t.Errorf("missing label %s in metrics:\n%s", labels, body)
		}
	}
}

func TestMetricsHandlerHasNoHealthRoutes(t *testing.T) {
	m := obs.New()
	for _, path := range []string{"/healthz", "/readyz", "/", "/metrics/extra"} {
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", path, rec.Code)
		}
	}
}
