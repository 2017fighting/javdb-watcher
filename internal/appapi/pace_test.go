package appapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
)

func newPacedClient(t *testing.T, interval time.Duration) (*appapi.Client, *[]time.Time) {
	t.Helper()
	var mu sync.Mutex
	var arrivals []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		arrivals = append(arrivals, time.Now())
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/devices":
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"device_id":"fake-device","device_secret":"fake-secret"}}`))
		case "/api/v1/lists/simple":
			_, _ = w.Write([]byte(`{"success":1,"action":null,"message":null,"data":{"lists":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := &appapi.Client{
		Host:        srv.URL,
		Token:       "token",
		Identity:    appapi.DefaultIdentity(),
		Devices:     appapi.NewDeviceManager(),
		HTTP:        srv.Client(),
		MinInterval: interval,
	}
	return c, &arrivals
}

// A paced client never sends two requests closer than MinInterval, and the
// device registration (POST /api/v2/devices) shares the same queue.
func TestPaceSpacesEveryRequest(t *testing.T) {
	const interval = 60 * time.Millisecond
	c, arrivals := newPacedClient(t, interval)

	start := time.Now()
	for i := 0; i < 4; i++ {
		if _, err := c.Lists(context.Background()); err != nil {
			t.Fatalf("Lists %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)

	times := *arrivals
	if len(times) != 5 {
		t.Fatalf("server saw %d requests, want 5 (device registration + 4 lists)", len(times))
	}
	for i := 1; i < len(times); i++ {
		gap := times[i].Sub(times[i-1])
		if gap < interval-10*time.Millisecond {
			t.Errorf("gap %d = %v, want >= %v", i, gap, interval)
		}
	}
	if want := 4 * interval; elapsed < want-20*time.Millisecond {
		t.Errorf("elapsed = %v, want >= ~%v", elapsed, want)
	}
}

// Zero MinInterval (test fixtures, testhooks builds) sends back to back.
func TestPaceDisabledAtZeroInterval(t *testing.T) {
	c, arrivals := newPacedClient(t, 0)

	start := time.Now()
	for i := 0; i < 6; i++ {
		if _, err := c.Lists(context.Background()); err != nil {
			t.Fatalf("Lists %d: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("unpaced 7 requests took %v, want well under 1s", elapsed)
	}
	if len(*arrivals) != 7 {
		t.Errorf("server saw %d requests, want 7", len(*arrivals))
	}
}

// A context cancelled while queued for its slot fails promptly instead of
// sleeping through the wait.
func TestPaceHonorsContextCancellation(t *testing.T) {
	c, _ := newPacedClient(t, 5*time.Second)
	if _, err := c.Lists(context.Background()); err != nil {
		t.Fatalf("first Lists: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Lists(ctx); err == nil {
		t.Fatal("second Lists with a 80ms context = nil error, want cancellation")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("cancelled wait took %v, want prompt return", elapsed)
	}
}
