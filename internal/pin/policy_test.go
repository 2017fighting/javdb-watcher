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

func TestSelectOrdersCandidates(t *testing.T) {
	hashA := strings.Repeat("a", 40)
	hashB := strings.Repeat("b", 40)
	candidate := func(hash string, cnsub, hd bool, size int64, createdAt string) pin.Candidate {
		return pin.Candidate{Hash: hash, CNSub: cnsub, HD: hd, Size: size, CreatedAt: createdAt}
	}

	tests := []struct {
		name       string
		candidates []pin.Candidate
		wantHash   string
	}{
		{
			name: "cnsub wins over hd and size and date",
			candidates: []pin.Candidate{
				candidate(hashA, false, true, 99999, "2026-12-22"),
				candidate(hashB, true, false, 1, "2020-01-01"),
			},
			wantHash: hashB,
		},
		{
			name: "hd wins when cnsub ties",
			candidates: []pin.Candidate{
				candidate(hashA, true, false, 99999, "2026-12-22"),
				candidate(hashB, true, true, 1, "2020-01-01"),
			},
			wantHash: hashB,
		},
		{
			name: "size wins when cnsub and hd tie",
			candidates: []pin.Candidate{
				candidate(hashA, true, true, 100, "2026-12-22"),
				candidate(hashB, true, true, 200, "2020-01-01"),
			},
			wantHash: hashB,
		},
		{
			name: "newer YYYY-MM-DD wins when earlier keys tie",
			candidates: []pin.Candidate{
				candidate(hashA, true, true, 100, "2026-09-27"),
				candidate(hashB, true, true, 100, "2026-09-28"),
			},
			wantHash: hashB,
		},
		{
			name: "newer MM/DD/YYYY wins when earlier keys tie",
			candidates: []pin.Candidate{
				candidate(hashA, true, true, 100, "09/27/2026"),
				candidate(hashB, true, true, 100, "09/28/2026"),
			},
			wantHash: hashB,
		},
		{
			name: "YYYY-MM-DD compares against MM/DD/YYYY",
			candidates: []pin.Candidate{
				candidate(hashA, true, true, 100, "09/27/2026"),
				candidate(hashB, true, true, 100, "2026-09-28"),
			},
			wantHash: hashB,
		},
		{
			name: "full tie keeps the earliest candidate",
			candidates: []pin.Candidate{
				candidate(hashA, true, true, 100, "2026-09-27"),
				candidate(hashB, true, true, 100, "2026-09-27"),
			},
			wantHash: hashA,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := pin.Select(tc.candidates)
			if !ok {
				t.Fatalf("Select() ok = false, want true")
			}
			if got.Hash != tc.wantHash {
				t.Fatalf("Select() hash = %q, want %q", got.Hash, tc.wantHash)
			}
		})
	}
}
