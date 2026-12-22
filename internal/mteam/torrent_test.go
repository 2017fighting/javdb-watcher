package mteam

import (
	"strings"
	"testing"
)

// The expected infohashes below were computed independently with Python
// hashlib.sha1 over the raw bencode info slice, not by this implementation.
const (
	torrentCanonical = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj13:creation datei1791873283e4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

	// info keys are intentionally out of canonical order: re-encoding the
	// parsed dictionary would yield f875b7... (fixture A), not this value.
	torrentUnsorted = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj4:infod4:name5:a.mp46:lengthi1024e12:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

	torrentV2Only = "d8:announce47:https://tra1.m-team.cc/announce?credential=YWJj4:infod9:file treed5:a.mp4d0:d6:lengthi1024eeee12:meta versioni2e4:name5:a.mp412:piece lengthi16384eee"

	torrentNoCredential = "d8:announce36:https://tracker.example.com/announce4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"

	torrentCredentialInList = "d8:announce36:https://tracker.example.com/announce13:announce-listll47:https://tra1.m-team.cc/announce?credential=YWJjee4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:012345678901234567897:privatei1eee"
)

func TestInfohashFromRawInfoBytes(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    string
		wantErr bool
		errHas  string
	}{
		{
			name: "canonical torrent",
			data: torrentCanonical,
			want: "f875b7bedb38e072dde96440fb79e5fc55699d68",
		},
		{
			name: "unsorted info keys hash the raw slice",
			data: torrentUnsorted,
			want: "a36ef264aacc672dfd3e249608dcafadfe4566a5",
		},
		{
			name: "credential only in announce-list",
			data: torrentCredentialInList,
			want: "f875b7bedb38e072dde96440fb79e5fc55699d68",
		},
		{
			name:    "v2-only torrent is rejected",
			data:    torrentV2Only,
			wantErr: true,
			errHas:  "v2",
		},
		{
			name:    "tracker without credential is rejected",
			data:    torrentNoCredential,
			wantErr: true,
			errHas:  "凭据",
		},
		{
			name:    "not bencode",
			data:    "not a torrent at all",
			wantErr: true,
		},
		{
			name:    "truncated torrent",
			data:    torrentCanonical[:40],
			wantErr: true,
		},
		{
			name:    "missing announce",
			data:    "d4:infod6:lengthi1024e4:name5:a.mp412:piece lengthi16384e6:pieces20:01234567890123456789ee",
			wantErr: true,
			errHas:  "凭据",
		},
		{
			name:    "missing info dictionary",
			data:    "d8:announce3:abce",
			wantErr: true,
			errHas:  "info",
		},
		{
			name:    "empty input",
			data:    "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Infohash([]byte(tt.data))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				if tt.errHas != "" && !strings.Contains(err.Error(), tt.errHas) {
					t.Errorf("error should mention %q, got %q", tt.errHas, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("Infohash = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInfohashDoesNotMutateInput(t *testing.T) {
	data := []byte(torrentCanonical)
	before := string(data)
	if _, err := Infohash(data); err != nil {
		t.Fatalf("Infohash: %v", err)
	}
	if string(data) != before {
		t.Error("Infohash mutated input bytes")
	}
}
