package appapi

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// maxListPages bounds pagination driven by "empty page means end of list".
const maxListPages = 20

// maxListItemPages bounds polling a list whose upstream never returns an empty
// page.
const maxListItemPages = 200

// List is one JavDB list summary.
type List struct {
	ID          string
	Name        string
	Privacy     string
	IsDefault   bool
	MoviesCount int
}

// ListItem is one entry in a list: movie_id and number.
type ListItem struct {
	MovieID string
	Number  string
}

type listEnvelope struct {
	Lists []listSimple `json:"lists"`
}

type listSimple struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Privacy     string `json:"privacy"`
	IsDefault   bool   `json:"is_default"`
	MoviesCount int    `json:"movies_count"`
}

type movieListEnvelope struct {
	Movies []movieSlim `json:"movies"`
}

type movieSlim struct {
	ID          string `json:"id"`
	Number      string `json:"number"`
	ReleaseDate string `json:"release_date"`
}

// Lists reads the user's lists via GET /api/v1/lists/simple.
func (c *Client) Lists(ctx context.Context) ([]List, error) {
	rows, err := c.listPages(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]List, 0, len(rows))
	for _, l := range rows {
		out = append(out, List{
			ID:          strings.TrimSpace(l.ID),
			Name:        strings.TrimSpace(l.Name),
			Privacy:     strings.TrimSpace(l.Privacy),
			IsDefault:   l.IsDefault,
			MoviesCount: l.MoviesCount,
		})
	}
	return out, nil
}

func (c *Client) listPages(ctx context.Context) ([]listSimple, error) {
	var out []listSimple
	seen := make(map[string]bool)
	for page := 1; page <= maxListPages; page++ {
		var env listEnvelope
		if err := c.GetJSON(ctx, "/api/v1/lists/simple",
			url.Values{"page": {fmt.Sprint(page)}}, &env); err != nil {
			return nil, fmt.Errorf("取清单列表第 %d 页: %w", page, err)
		}
		if len(env.Lists) == 0 {
			return out, nil
		}
		for _, l := range env.Lists {
			id := strings.TrimSpace(l.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, l)
		}
	}
	return out, nil
}

// ListItems reads the first page of a list (GET /api/v1/movies/tags with
// filter_by=0:l:{list_id}).
func (c *Client) ListItems(ctx context.Context, listID string) ([]ListItem, error) {
	return c.ListItemsPage(ctx, listID, 1)
}

// ListItemsPage reads page page (1-based) of a list.
func (c *Client) ListItemsPage(ctx context.Context, listID string, page int) ([]ListItem, error) {
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return nil, &ValidationError{Message: "清单 id 为空"}
	}
	if page < 1 {
		page = 1
	}

	var env movieListEnvelope
	if err := c.GetJSON(ctx, "/api/v1/movies/tags",
		url.Values{
			"filter_by": {"0:l:" + listID},
			"page":      {fmt.Sprint(page)},
		}, &env); err != nil {
		return nil, fmt.Errorf("取清单 %s 第 %d 页的项: %w", listID, page, err)
	}

	out := make([]ListItem, 0, len(env.Movies))
	for _, m := range env.Movies {
		out = append(out, ListItem{
			MovieID: strings.TrimSpace(m.ID),
			Number:  strings.TrimSpace(m.Number),
		})
	}
	return out, nil
}

// AllListItems reads every page of a list until an empty page, de-duplicating
// by movie_id and keeping the first seen number.
func (c *Client) AllListItems(ctx context.Context, listID string) ([]ListItem, error) {
	seen := make(map[string]bool)
	var out []ListItem
	for page := 1; page <= maxListItemPages; page++ {
		items, err := c.ListItemsPage(ctx, listID, page)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return out, nil
		}
		for _, item := range items {
			if item.MovieID == "" || seen[item.MovieID] {
				continue
			}
			seen[item.MovieID] = true
			out = append(out, item)
		}
	}
	return out, nil
}
