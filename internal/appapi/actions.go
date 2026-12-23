package appapi

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// MovieActionRemove is the only allowed value of the list-item action form
// field. The server defaults unknown or missing name values to remove, so the
// value must stay a code constant and never come from user input.
const MovieActionRemove = "remove"

// RemoveFromList removes one movie from a list via
// POST /api/v1/lists/{id}/movie_actions with form name=remove and movie_id.
func (c *Client) RemoveFromList(ctx context.Context, listID, movieID string) error {
	listID = strings.TrimSpace(listID)
	if listID == "" {
		return &ValidationError{Message: "清单项动作缺清单 id"}
	}
	movieID = strings.TrimSpace(movieID)
	if movieID == "" {
		return &ValidationError{Message: "清单项动作缺 movie_id"}
	}

	form := url.Values{
		"name":     {MovieActionRemove},
		"movie_id": {movieID},
	}
	if err := c.postFormJSON(ctx,
		"/api/v1/lists/"+url.PathEscape(listID)+"/movie_actions", form, nil, true); err != nil {
		return fmt.Errorf("清单 %s 移除 movie %s: %w", listID, movieID, err)
	}
	return nil
}
