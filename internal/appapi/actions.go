package appapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// MovieAction is the allowed value of the list-item action form field.
//
// The server defaults unknown or missing name values to remove, so only these
// constants may produce a value and anything else is rejected locally.
type MovieAction string

const (
	MovieActionAdd    MovieAction = "add"
	MovieActionRemove MovieAction = "remove"
)

// ErrUnknownMovieAction reports an action value outside the allowlist.
var ErrUnknownMovieAction = errors.New("javdb api: 清单项动作只能是 add 或 remove")

func (a MovieAction) valid() bool {
	return a == MovieActionAdd || a == MovieActionRemove
}

// SetListMembership posts name=<action> and movie_id as a form to
// /api/v1/lists/{id}/movie_actions.
func (c *Client) SetListMembership(ctx context.Context, listID, movieID string, action MovieAction) error {
	if !action.valid() {
		return fmt.Errorf("%w: %q", ErrUnknownMovieAction, string(action))
	}

	listID = strings.TrimSpace(listID)
	if listID == "" {
		return &ValidationError{Message: "清单项动作缺清单 id"}
	}
	movieID = strings.TrimSpace(movieID)
	if movieID == "" {
		return &ValidationError{Message: "清单项动作缺 movie_id"}
	}

	form := url.Values{
		"name":     {string(action)},
		"movie_id": {movieID},
	}
	if err := c.postFormJSON(ctx,
		"/api/v1/lists/"+url.PathEscape(listID)+"/movie_actions", form, nil, true); err != nil {
		return fmt.Errorf("清单 %s %s movie %s: %w", listID, action, movieID, err)
	}
	return nil
}

// RemoveFromList removes one movie from a list.
func (c *Client) RemoveFromList(ctx context.Context, listID, movieID string) error {
	return c.SetListMembership(ctx, listID, movieID, MovieActionRemove)
}
