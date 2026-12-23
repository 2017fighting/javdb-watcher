package appapi

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// ActressWork is one row from an actress works list: movie id, number and
// release date.
type ActressWork struct {
	MovieID     string
	Number      string
	ReleaseDate time.Time
}

type actressWorkEnvelope struct {
	Movies []movieSlim `json:"movies"`
}

// ActressWorks reads one page (1-based) of an actress's works with
// GET /api/v1/movies/tags?filter_by=0:a:{id}&sort_by=release&order_by=desc&page=N.
func (c *Client) ActressWorks(ctx context.Context, id string, page int) ([]ActressWork, error) {
	actressID := strings.TrimSpace(id)
	if actressID == "" {
		return nil, &ValidationError{Message: "女优 id 为空"}
	}
	if page < 1 {
		page = 1
	}

	var env actressWorkEnvelope
	if err := c.GetJSON(ctx, "/api/v1/movies/tags",
		url.Values{
			"filter_by": {"0:a:" + actressID},
			"sort_by":   {"release"},
			"order_by":  {"desc"},
			"page":      {fmt.Sprint(page)},
		}, &env); err != nil {
		return nil, fmt.Errorf("取女优 %s 第 %d 页的作品: %w", actressID, page, err)
	}

	out := make([]ActressWork, 0, len(env.Movies))
	for _, movie := range env.Movies {
		out = append(out, ActressWork{
			MovieID:     strings.TrimSpace(movie.ID),
			Number:      strings.TrimSpace(movie.Number),
			ReleaseDate: parseDate(movie.ReleaseDate),
		})
	}
	return out, nil
}

func parseDate(raw string) time.Time {
	parsed, err := time.Parse("2006-01-02", strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}
	}
	return parsed
}
