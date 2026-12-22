package appapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"testing"
)

func TestSetListMembershipUsesFormActionConstant(t *testing.T) {
	var gotMethod, gotPath string
	var gotForm url.Values
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(body))
		_, _ = w.Write([]byte(envBody(`null`)))
	})

	if err := c.RemoveFromList(context.Background(), "wanted", "YwrO3B"); err != nil {
		t.Fatalf("RemoveFromList: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/lists/wanted/movie_actions" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotForm.Get("name") != string(MovieActionRemove) || gotForm.Get("name") != "remove" {
		t.Errorf("form name = %q, want remove", gotForm.Get("name"))
	}
	if gotForm.Get("movie_id") != "YwrO3B" {
		t.Errorf("movie_id = %q, want YwrO3B", gotForm.Get("movie_id"))
	}
}

func TestSetListMembershipRejectsUnknownActionLocally(t *testing.T) {
	called := false
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
	})
	err := c.SetListMembership(context.Background(), "wanted", "YwrO3B", MovieAction("delete"))
	if !errors.Is(err, ErrUnknownMovieAction) {
		t.Fatalf("err = %v, want ErrUnknownMovieAction", err)
	}
	if called {
		t.Fatal("unknown action must not send a request")
	}
}

func TestSetListMembershipRejectsEmptyIDs(t *testing.T) {
	called := false
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
	})
	if err := c.SetListMembership(context.Background(), "", "m", MovieActionRemove); err == nil {
		t.Fatal("empty list id must fail")
	}
	if err := c.SetListMembership(context.Background(), "wanted", " ", MovieActionRemove); err == nil {
		t.Fatal("empty movie id must fail")
	}
	if called {
		t.Fatal("validation failures must not send a request")
	}
}
