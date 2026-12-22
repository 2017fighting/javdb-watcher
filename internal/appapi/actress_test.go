package appapi

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestActressWorksReadsPageWithReleaseSort(t *testing.T) {
	var gotQuery string
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/movies/tags" {
			t.Errorf("path = %q", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(envBody(`{"movies":[
			{"id":"m1","number":"ABC-001","release_date":"2024-03-02"},
			{"id":"m2","number":"ABC-002","release_date":""}
		]}`)))
	})

	works, err := c.ActressWorks(context.Background(), "A5yq", 2)
	if err != nil {
		t.Fatalf("ActressWorks: %v", err)
	}
	q, _ := url.ParseQuery(gotQuery)
	if q.Get("filter_by") != "0:a:A5yq" || q.Get("sort_by") != "release" ||
		q.Get("order_by") != "desc" || q.Get("page") != "2" {
		t.Errorf("query = %q", gotQuery)
	}
	if len(works) != 2 {
		t.Fatalf("works = %+v", works)
	}
	if works[0].MovieID != "m1" || works[0].Number != "ABC-001" ||
		!works[0].ReleaseDate.Equal(time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("works[0] = %+v", works[0])
	}
	if !works[1].ReleaseDate.IsZero() {
		t.Errorf("works[1].ReleaseDate = %v, want zero for empty date", works[1].ReleaseDate)
	}
}

func TestActressWorksRejectsEmptyIDLocally(t *testing.T) {
	called := false
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
	})
	if _, err := c.ActressWorks(context.Background(), "  ", 1); err == nil {
		t.Fatal("empty actress id must fail")
	}
	if called {
		t.Error("empty actress id must not send a request")
	}
}
