package appapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Tag is one tag name/id pair from the vocabulary or a detail response.
type Tag struct {
	ID   string
	Name string
}

const tagVocabPath = "/api/v2/tags"

// TagVocabulary reads GET /api/v2/tags?type={tagType}. Both grouped
// ({tags:[{category,tags:[…]}]}) and flat/bare-array shapes are accepted.
func (c *Client) TagVocabulary(ctx context.Context, tagType int) ([]Tag, error) {
	var raw json.RawMessage
	if err := c.getJSON(ctx, tagVocabPath,
		url.Values{"type": {strconv.Itoa(tagType)}}, &raw, true); err != nil {
		return nil, fmt.Errorf("取标签词表: %w", err)
	}
	if len(raw) == 0 {
		return nil, &ProtocolError{Path: tagVocabPath, Message: "词表没有 data"}
	}

	tags, err := decodeTags(raw)
	if err != nil {
		return nil, &ProtocolError{Path: tagVocabPath, Message: err.Error()}
	}
	return tags, nil
}

type tagWire struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	Tags []tagWire `json:"tags"`
}

func (w tagWire) flatten() []tagWire {
	if len(w.Tags) == 0 {
		return []tagWire{w}
	}
	out := make([]tagWire, 0, len(w.Tags)+1)
	if w.ID != "" && w.Name != "" {
		out = append(out, tagWire{ID: w.ID, Name: w.Name})
	}
	return append(out, w.Tags...)
}

func decodeTags(raw json.RawMessage) ([]Tag, error) {
	var envelope struct {
		Tags []tagWire `json:"tags"`
	}
	items := []tagWire(nil)
	if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Tags != nil {
		items = envelope.Tags
	} else {
		var bare []tagWire
		if bareErr := json.Unmarshal(raw, &bare); bareErr != nil {
			return nil, fmt.Errorf("词表既不是 {tags:[…]} 也不是数组: %v", bareErr)
		}
		items = bare
	}

	out := make([]Tag, 0, len(items))
	for _, group := range items {
		for _, item := range group.flatten() {
			id := strings.TrimSpace(item.ID)
			name := strings.TrimSpace(item.Name)
			if id == "" || name == "" {
				continue
			}
			out = append(out, Tag{ID: id, Name: name})
		}
	}
	return out, nil
}
