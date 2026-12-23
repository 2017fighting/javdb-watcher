// Package pin picks one usable magnet candidate from a source's candidates.
package pin

import "time"

// Candidate is one magnet candidate as returned by the JavDB magnets API.
type Candidate struct {
	Name      string
	Hash      string
	Size      int64
	CNSub     bool
	HD        bool
	CreatedAt time.Time
}

// Select returns the best candidate whose hash is a 40-character lowercase
// hexadecimal btih. Candidates prefer cnsub, then hd, then size, then newest
// created_at; a full tie keeps the earliest candidate in input order.
func Select(candidates []Candidate) (Candidate, bool) {
	var best Candidate
	found := false
	for _, candidate := range candidates {
		if !validHash(candidate.Hash) {
			continue
		}
		if !found || better(candidate, best) {
			best = candidate
			found = true
		}
	}
	return best, found
}

func better(a, b Candidate) bool {
	if a.CNSub != b.CNSub {
		return a.CNSub
	}
	if a.HD != b.HD {
		return a.HD
	}
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return a.CreatedAt.After(b.CreatedAt)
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
