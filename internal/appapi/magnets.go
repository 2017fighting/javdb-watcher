package appapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Magnet is one magnet candidate from GET /api/v1/movies/{movie_id}/magnets.
// SizeMiB is upstream's size in MiB.
type Magnet struct {
	Hash      string
	Cnsub     bool
	HD        bool
	SizeMiB   int64
	CreatedAt time.Time
	Name      string
}

type magnetPayload struct {
	Magnets []magnetRow `json:"magnets"`
}

type magnetRow struct {
	ID         string `json:"id"`
	MovieID    string `json:"movie_id"`
	Hash       string `json:"hash"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	HD         bool   `json:"hd"`
	Cnsub      bool   `json:"cnsub"`
	FilesCount int    `json:"files_count"`
	PikPakURL  string `json:"pikpak_url"`
	CreatedAt  string `json:"created_at"`
}

// Magnets reads a work's magnet candidates. An empty list is a valid answer.
func (c *Client) Magnets(ctx context.Context, movieID string) ([]Magnet, error) {
	movieID = strings.TrimSpace(movieID)
	if movieID == "" {
		return nil, &ValidationError{Message: "磁力候选需要 movie_id"}
	}

	path := "/api/v1/movies/" + url.PathEscape(movieID) + "/magnets"
	var raw json.RawMessage
	if err := c.GetJSON(ctx, path, nil, &raw); err != nil {
		return nil, err
	}

	rows, err := decodeMagnetRows(raw)
	if err != nil {
		return nil, &ProtocolError{Path: path, Message: err.Error()}
	}

	magnets := make([]Magnet, 0, len(rows))
	for _, row := range rows {
		hash := strings.ToLower(strings.TrimSpace(row.Hash))
		if hash == "" {
			continue
		}
		magnets = append(magnets, Magnet{
			Hash:      hash,
			Cnsub:     row.Cnsub,
			HD:        row.HD,
			SizeMiB:   row.Size,
			CreatedAt: parseMagnetTime(row.CreatedAt),
			Name:      strings.TrimSpace(row.Name),
		})
	}
	return magnets, nil
}

func decodeMagnetRows(raw json.RawMessage) ([]magnetRow, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var payload magnetPayload
	if err := json.Unmarshal(raw, &payload); err == nil {
		return payload.Magnets, nil
	}
	var rows []magnetRow
	if err := json.Unmarshal(raw, &rows); err == nil {
		return rows, nil
	}
	return nil, fmt.Errorf("磁力负载既不是 {magnets:[…]} 也不是 […]: %s", truncate(string(raw), 200))
}

// parseMagnetTime accepts both created_at forms seen upstream. Unknown values
// become the zero time rather than failing the round.
func parseMagnetTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02", "01/02/2006"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

// MagnetLink builds the qBittorrent magnet URI from an infohash and number.
func MagnetLink(hash, number string) string {
	link := "magnet:?xt=urn:btih:" + strings.ToLower(strings.TrimSpace(hash))
	if number = strings.TrimSpace(number); number != "" {
		link += "&dn=" + url.QueryEscape(number)
	}
	return link
}
