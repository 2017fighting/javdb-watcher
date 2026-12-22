// Package pin picks one usable magnet candidate from a source's candidates.
package pin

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
// hexadecimal btih. A candidate that fails that shape check is never selected.
func Select(candidates []Candidate) (Candidate, bool) {
	for _, candidate := range candidates {
		if validHash(candidate.Hash) {
			return candidate, true
		}
	}
	return Candidate{}, false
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
