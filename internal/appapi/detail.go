package appapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// MovieDetail is the subset of GET /api/v4/movies/{id} used by screening and
// logs: identity, title, release date and tags.
type MovieDetail struct {
	ID          string
	Number      string
	Title       string
	ReleaseDate string
	Tags        []Tag
}

type detailEnvelope struct {
	Movie detailWire `json:"movie"`
}

type detailWire struct {
	ID          string `json:"id"`
	Number      string `json:"number"`
	Title       string `json:"title"`
	ReleaseDate string `json:"release_date"`
	Tags        []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"tags"`
}

// Detail reads one movie detail with GET /api/v4/movies/{id}.
func (c *Client) Detail(ctx context.Context, movieID string) (MovieDetail, error) {
	id := strings.TrimSpace(movieID)
	if id == "" {
		return MovieDetail{}, &ValidationError{Message: "读详情需要 movie_id"}
	}

	path := "/api/v4/movies/" + url.PathEscape(id)
	params := url.Values{"from_rankings": {"false"}}

	raw, err := c.do(ctx, http.MethodGet, path, params, nil, false)
	if err != nil {
		return MovieDetail{}, err
	}
	if len(raw) == 0 {
		return MovieDetail{}, &ProtocolError{Path: path, Message: "详情没有 data"}
	}

	var envelope detailEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return MovieDetail{}, fmt.Errorf("解析 %s 负载: %w", path, err)
	}
	movie := MovieDetail{
		ID:          strings.TrimSpace(envelope.Movie.ID),
		Number:      strings.TrimSpace(envelope.Movie.Number),
		Title:       strings.TrimSpace(envelope.Movie.Title),
		ReleaseDate: strings.TrimSpace(envelope.Movie.ReleaseDate),
	}
	for _, tag := range envelope.Movie.Tags {
		name := strings.TrimSpace(tag.Name)
		if name == "" {
			continue
		}
		movie.Tags = append(movie.Tags, Tag{
			ID:   strings.TrimSpace(tag.ID),
			Name: name,
		})
	}
	return movie, nil
}
