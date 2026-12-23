package qbittorrent_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/qbittorrent"
)

// qBittorrent 5.2.0 answers POST /api/v2/torrents/add with a JSON summary
// instead of the legacy "Ok." text. Measured 2026-12-23 on the home cluster:
// adding a private torrent under category=av returned
//
//	200 {"added_torrent_ids":["065eae51…"],"failure_count":0,
//	      "pending_count":0,"success_count":1}
//
// The word "fail" inside "failure_count" must not turn that success into a
// permanent failure (it did in v0.1.2).
func TestAddResponseInterpretation(t *testing.T) {
	const okBody = `{"added_torrent_ids":["065eae51632cea6f6ff9affd6e9c08b2610ab423"],"failure_count":0,"pending_count":0,"success_count":1}`
	const failBody = `{"added_torrent_ids":[],"failure_count":1,"pending_count":0,"success_count":0}`
	const pendingBody = `{"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}`
	const emptyBody = `{"added_torrent_ids":[],"failure_count":0,"pending_count":0,"success_count":0}`

	cases := []struct {
		name       string
		status     int
		body       string
		wantErr    bool
		wantPerm   bool
		wantExists bool
	}{
		{name: "5.2 json success", status: 200, body: okBody},
		{name: "5.2 json failure", status: 200, body: failBody, wantErr: true, wantPerm: true},
		{name: "5.2 json pending", status: 200, body: pendingBody},
		{name: "5.2 json all zero is a duplicate", status: 200, body: emptyBody, wantExists: true},
		{name: "legacy Ok.", status: 200, body: "Ok."},
		{name: "legacy Fails.", status: 200, body: "Fails.", wantErr: true, wantPerm: true},
		{name: "success envelope with already", status: 200, body: `{"success":false,"error":"torrent already exists"}`, wantExists: true},
		{name: "unsupported media type", status: 415, body: "", wantErr: true, wantPerm: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/auth/login":
					_, _ = w.Write([]byte("Ok."))
				case "/api/v2/torrents/add":
					if r.Method != http.MethodPost {
						t.Errorf("add method = %s, want POST", r.Method)
					}
					if got := r.FormValue("category"); got != "av" {
						t.Errorf("category = %q, want av", got)
					}
					if got := r.FormValue("savepath"); got != "" {
						t.Errorf("savepath = %q, want unset", got)
					}
					w.WriteHeader(tc.status)
					if tc.body != "" {
						_, _ = w.Write([]byte(tc.body))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			c := qbittorrent.NewClient(srv.URL, "zhao", "pass", srv.Client())
			if err := c.Login(context.Background()); err != nil {
				t.Fatalf("Login: %v", err)
			}
			exists, err := c.AddMagnet(context.Background(), "magnet:?xt=urn:btih:065eae51632cea6f6ff9affd6e9c08b2610ab423", "av")
			if (err != nil) != tc.wantErr {
				t.Fatalf("AddMagnet error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && tc.wantPerm != qbittorrent.IsPermanent(err) {
				t.Errorf("IsPermanent(%v) = %v, want %v", err, qbittorrent.IsPermanent(err), tc.wantPerm)
			}
			if exists != tc.wantExists {
				t.Errorf("alreadyExists = %v, want %v", exists, tc.wantExists)
			}
		})
	}
}
