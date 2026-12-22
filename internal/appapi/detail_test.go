package appapi

import (
	"context"
	"net/http"
	"net/url"
	"testing"
)

func TestDetailReadsMovieTagsAndTitle(t *testing.T) {
	var gotPath, gotQuery string
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(envBody(`{"movie":{
			"id":"YwrO3B","number":"ABP-123","title":"  Title  ","release_date":"2024-03-02",
			"tags":[{"id":"8","name":"精選綜合"},{"id":"","name":"  "},{"id":"28","name":"單體作品"}],
			"actors":[{"id":"A5yq","name":"ignored"}]
		}}`)))
	})

	detail, err := c.Detail(context.Background(), "YwrO3B")
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if gotPath != "/api/v4/movies/YwrO3B" {
		t.Errorf("path = %q", gotPath)
	}
	q, _ := url.ParseQuery(gotQuery)
	if q.Get("from_rankings") != "false" {
		t.Errorf("query = %q, want from_rankings=false", gotQuery)
	}
	if detail.ID != "YwrO3B" || detail.Number != "ABP-123" || detail.Title != "Title" || detail.ReleaseDate != "2024-03-02" {
		t.Errorf("detail = %+v", detail)
	}
	want := []Tag{{ID: "8", Name: "精選綜合"}, {ID: "28", Name: "單體作品"}}
	if len(detail.Tags) != len(want) || detail.Tags[0] != want[0] || detail.Tags[1] != want[1] {
		t.Errorf("tags = %+v, want %+v", detail.Tags, want)
	}
}

func TestDetailRejectsEmptyIDLocally(t *testing.T) {
	called := false
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
	})
	if _, err := c.Detail(context.Background(), " "); err == nil {
		t.Fatal("empty movie id must fail")
	}
	if called {
		t.Error("empty movie id must not send a request")
	}
}
