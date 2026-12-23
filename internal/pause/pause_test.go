package pause_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/2017fighting/javdb-watcher/internal/obs"
	"github.com/2017fighting/javdb-watcher/internal/pause"
)

func TestTriggerIsIdempotentLogsOnceAndKeepsFirstReason(t *testing.T) {
	metrics := obs.New()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	c := pause.New(metrics, logger)

	first := errors.New("token expired")
	if !c.Trigger("poll", pause.ReasonTokenInvalid, first) {
		t.Fatal("first Trigger = false, want true")
	}
	if c.Trigger("subscription", pause.ReasonListGone, errors.New("list gone")) {
		t.Fatal("second Trigger = true, want false")
	}
	if !c.Paused() || c.Reason() != pause.ReasonTokenInvalid {
		t.Fatalf("Paused=%v Reason=%q, want true token_invalid", c.Paused(), c.Reason())
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("Done not closed after Trigger")
	}
	if got := testutil.ToFloat64(metrics.Paused.WithLabelValues(pause.ReasonTokenInvalid)); got != 1 {
		t.Errorf("jw_paused{token_invalid} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.Paused.WithLabelValues(pause.ReasonListGone)); got != 0 {
		t.Errorf("jw_paused{list_gone} = %v, want 0", got)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly 1: %s", len(lines), buf.String())
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("log line JSON: %v", err)
	}
	if !strings.EqualFold(strings.TrimSpace(entry["level"].(string)), "error") || entry["reason"] != pause.ReasonTokenInvalid {
		t.Errorf("pause log = %v, want error with token_invalid reason", entry)
	}
}
