package qbittorrent_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
)

// qBittorrent 5.2.0 answers a successful login with 204 No Content plus the
// QBT_SID_<port> Set-Cookie, where older versions returned 200 "Ok.".
func TestLoginAcceptsNoContentWithSessionCookie(t *testing.T) {
	var gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "QBT_SID_8082", Value: "session-52"})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/torrents/properties":
			gotCookie = r.Header.Get("cookie")
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := qbittorrent.NewClient(srv.URL, "zhao", "pass", srv.Client())
	if err := c.Login(context.Background()); err != nil {
		t.Fatalf("Login on 204 + cookie: %v", err)
	}
	exists, err := c.HasTorrent(context.Background(), "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("HasTorrent after 204 login: %v", err)
	}
	if exists {
		t.Fatal("HasTorrent = true, want false for missing torrent")
	}
	if gotCookie != "QBT_SID_8082=session-52" {
		t.Errorf("request cookie = %q, want QBT_SID_8082=session-52", gotCookie)
	}
}

func TestLoginEmptyNoContentWithoutCookieFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	c := qbittorrent.NewClient(srv.URL, "zhao", "bad", srv.Client())
	err := c.Login(context.Background())
	if err == nil {
		t.Fatal("Login on 204 without a session cookie = nil, want error")
	}
	if qbittorrent.IsPermanent(err) {
		t.Errorf("login failure marked permanent: %v", err)
	}
}
