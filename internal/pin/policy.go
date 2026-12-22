// Package pin picks one usable magnet candidate from a source's candidates.
package pin

import "time"

// Candidate is one magnet candidate as returned by the JavDB magnets API.
type Candidate struct {
	Name       string `json:"name"`
	Hash       string `json:"hash"`
	Size       int64  `json:"size"`
	CNSub      bool   `json:"cnsub"`
	HD         bool   `json:"hd"`
	FilesCount int    `json:"files_count"`
	CreatedAt  string `json:"created_at"`
	PikPakURL  string `json:"pikpak_url"`
}

// Select returns the best candidate whose hash is a 40-character lowercase
// hexadecimal btih. Candidates prefer cnsub, then hd, then size, then newest
// created_at; a full tie keeps the earliest candidate in input order.
func Select(candidates []Candidate) (Candidate, bool) {
	var best Candidate
	var bestCreatedAt time.Time
	found := false
	for _, candidate := range candidates {
		if !validHash(candidate.Hash) {
			continue
		}
		createdAt := parseCreatedAt(candidate.CreatedAt)
		if !found || better(candidate, createdAt, best, bestCreatedAt) {
			best = candidate
			bestCreatedAt = createdAt
			found = true
		}
	}
	return best, found
}

func better(a Candidate, aCreatedAt time.Time, b Candidate, bCreatedAt time.Time) bool {
	if a.CNSub != b.CNSub {
		return a.CNSub
	}
	if a.HD != b.HD {
		return a.HD
	}
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return aCreatedAt.After(bCreatedAt)
}

func parseCreatedAt(value string) time.Time {
	for _, layout := range []string{"2006-01-02", "01/02/2006"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func validHash(hash string) bool {
	if len(hash) != 40 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
