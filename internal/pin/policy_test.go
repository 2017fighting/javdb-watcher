package pin_test

import (
	"strings"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/pin"
)

func TestSelectFiltersByInfohashShape(t *testing.T) {
	btih := strings.Repeat("a1", 20)

	tests := []struct {
		name       string
		candidates []pin.Candidate
		wantHash   string
		wantOK     bool
	}{
		{
			name:       "ed2k shaped hash is rejected",
			candidates: []pin.Candidate{{Hash: "ed2k://|file|KV-328.mp4|123456|ABCDEF0123456789ABCDEF0123456789|/"}},
			wantOK:     false,
		},
		{
			name:       "uppercase hash is rejected",
			candidates: []pin.Candidate{{Hash: strings.Repeat("A", 40)}},
			wantOK:     false,
		},
		{
			name:       "mixed case hash is rejected",
			candidates: []pin.Candidate{{Hash: strings.Repeat("a", 39) + "F"}},
			wantOK:     false,
		},
		{
			name:       "short hash is rejected",
			candidates: []pin.Candidate{{Hash: strings.Repeat("a", 39)}},
			wantOK:     false,
		},
		{
			name:       "valid row with pikpak url is kept",
			candidates: []pin.Candidate{{Hash: btih, PikPakURL: "https://keepshare.org/abc/magnet%3A%3Fxt%3Durn%3Abtih%3A" + btih}},
			wantHash:   btih,
			wantOK:     true,
		},
		{
			name:       "valid row with zero size and zero files count is kept",
			candidates: []pin.Candidate{{Hash: btih, Size: 0, FilesCount: 0}},
			wantHash:   btih,
			wantOK:     true,
		},
		{
			name: "invalid rows do not hide a valid row",
			candidates: []pin.Candidate{
				{Hash: "ED2K"},
				{Hash: strings.Repeat("b", 40), PikPakURL: "https://keepshare.org/abc"},
			},
			wantHash: strings.Repeat("b", 40),
			wantOK:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := pin.Select(tc.candidates)
			if ok != tc.wantOK {
				t.Fatalf("Select() ok = %v, want %v", ok, tc.wantOK)
			}
			if got.Hash != tc.wantHash {
				t.Fatalf("Select() hash = %q, want %q", got.Hash, tc.wantHash)
			}
		})
	}
}
