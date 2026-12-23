package qbittorrent_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
)

func TestLoginFailureIsTransient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = w.Write([]byte("Fails."))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	c := qbittorrent.NewClient(srv.URL, "admin", "bad", srv.Client())
	err := c.Login(context.Background())
	if err == nil {
		t.Fatal("Login with Fails. = nil, want error")
	}
	if qbittorrent.IsPermanent(err) {
		t.Errorf("login failure marked permanent: %v", err)
	}
	if !qbittorrent.IsLoginFailure(err) {
		t.Errorf("IsLoginFailure = false for login error: %v", err)
	}
}

func TestSessionExpiryReLoginsAndRecovers(t *testing.T) {
	var logins atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			n := logins.Add(1)
			if n == 1 {
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "old-session"})
			} else {
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "new-session"})
			}
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/properties":
			if r.Header.Get("cookie") == "SID=old-session" {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			if r.Header.Get("cookie") != "SID=new-session" {
				http.Error(w, "missing new session", http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := qbittorrent.NewClient(srv.URL, "admin", "pass", srv.Client())
	if err := c.Login(context.Background()); err != nil {
		t.Fatalf("initial login: %v", err)
	}
	exists, err := c.HasTorrent(context.Background(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("HasTorrent after expired session: %v", err)
	}
	if exists {
		t.Fatal("HasTorrent = true, want false for missing torrent")
	}
	if got := logins.Load(); got != 2 {
		t.Errorf("login count = %d, want 2 (initial + re-login)", got)
	}
}
