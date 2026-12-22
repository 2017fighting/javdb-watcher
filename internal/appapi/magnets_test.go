package appapi

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestMagnetsDecodesCandidatesAndToleratedFields(t *testing.T) {
	cases := map[string]string{
		"data.magnets": `{"magnets":[
			{"hash":"ABCDEF0123456789ABCDEF0123456789ABCDEF01","cnsub":true,"hd":true,"size":6144,"created_at":"2024-03-02"},
			{"hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":0,"files_count":0,"pikpak_url":"https://keepshare.org/x","created_at":"09/27/2026"}
		]}`,
		"data array": `[
			{"hash":"ABCDEF0123456789ABCDEF0123456789ABCDEF01","cnsub":true,"hd":true,"size":6144,"created_at":"2024-03-02"},
			{"hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":0,"files_count":0,"pikpak_url":"https://keepshare.org/x","created_at":"09/27/2026"}
		]`,
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var gotPath string
			c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				_, _ = w.Write([]byte(envBody(data)))
			})

			magnets, err := c.Magnets(context.Background(), "YwrO3B")
			if err != nil {
				t.Fatalf("Magnets: %v", err)
			}
			if gotPath != "/api/v1/movies/YwrO3B/magnets" {
				t.Errorf("path = %q", gotPath)
			}
			if len(magnets) != 2 {
				t.Fatalf("magnets = %d, want 2", len(magnets))
			}
			first := magnets[0]
			if first.Hash != "ABCDEF0123456789ABCDEF0123456789ABCDEF01" {
				t.Errorf("hash = %q, want raw value preserved for the shape filter", first.Hash)
			}
			if !first.Cnsub || !first.HD || first.SizeMiB != 6144 {
				t.Errorf("first = %+v", first)
			}
			if !first.CreatedAt.Equal(time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC)) {
				t.Errorf("created_at = %v, want 2024-03-02 UTC", first.CreatedAt)
			}
			if second := magnets[1]; second.SizeMiB != 0 || second.CreatedAt.IsZero() {
				t.Errorf("second = %+v, want kept row with zero size and parsed slash date", second)
			}
		})
	}
}

func TestMagnetsDropsCandidatesWithoutHash(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(`{"magnets":[{"hash":"  ","size":1},{"hash":"cccccccccccccccccccccccccccccccccccccccc"}]}`)))
	})
	magnets, err := c.Magnets(context.Background(), "YwrO3B")
	if err != nil {
		t.Fatalf("Magnets: %v", err)
	}
	if len(magnets) != 1 || magnets[0].Hash != "cccccccccccccccccccccccccccccccccccccccc" {
		t.Fatalf("magnets = %+v, want only the row with a hash", magnets)
	}
}

func TestMagnetsEmptyIsNotAnError(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(`{"magnets":[]}`)))
	})
	magnets, err := c.Magnets(context.Background(), "YwrO3B")
	if err != nil {
		t.Fatalf("Magnets: %v", err)
	}
	if len(magnets) != 0 {
		t.Errorf("magnets = %+v, want empty", magnets)
	}
}

func TestMagnetLinkCarriesHashAndNumber(t *testing.T) {
	got := MagnetLink("ABCDEF0123456789ABCDEF0123456789ABCDEF01", "ABP-123")
	want := "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01&dn=ABP-123"
	if got != want {
		t.Errorf("MagnetLink = %q, want %q", got, want)
	}
}
