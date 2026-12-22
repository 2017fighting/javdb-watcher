package appapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestListsReadsEveryPageUntilEmpty(t *testing.T) {
	pages := map[string]string{
		"1": `{"lists":[{"id":"k4EVE4","name":"遥控跳弹","privacy":"open","is_default":false,"movies_count":1},
		                 {"id":"R9r77","name":"default","privacy":"own","is_default":true,"movies_count":6}]}`,
		"2": `{"lists":[]}`,
	}
	var requested []string
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/lists/simple" {
			t.Errorf("path = %q", r.URL.Path)
		}
		page := r.URL.Query().Get("page")
		requested = append(requested, page)
		_, _ = w.Write([]byte(envBody(pages[page])))
	})

	lists, err := c.Lists(context.Background())
	if err != nil {
		t.Fatalf("Lists: %v", err)
	}
	if len(lists) != 2 {
		t.Fatalf("lists = %d, want 2", len(lists))
	}
	if lists[0].ID != "k4EVE4" || lists[0].Name != "遥控跳弹" || lists[0].MoviesCount != 1 {
		t.Errorf("first list = %+v", lists[0])
	}
	if !lists[1].IsDefault {
		t.Errorf("is_default not carried: %+v", lists[1])
	}
	if fmt.Sprint(requested) != "[1 2]" {
		t.Errorf("requested pages = %v, want [1 2]", requested)
	}
}

func TestListItemsUsesEntityLetterL(t *testing.T) {
	var gotFilter string
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotFilter = r.URL.Query().Get("filter_by")
		_, _ = w.Write([]byte(envBody(`{"movies":[
			{"id":"YwrO3B","number":"ATID-637"},
			{"id":"m2","number":"SSIS-001"}
		]}`)))
	})

	items, err := c.ListItems(context.Background(), "k4EVE4")
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if gotFilter != "0:l:k4EVE4" {
		t.Errorf("filter_by = %q, want 0:l:k4EVE4", gotFilter)
	}
	if len(items) != 2 || items[0] != (ListItem{MovieID: "YwrO3B", Number: "ATID-637"}) {
		t.Errorf("items = %+v", items)
	}
}

func TestListItemsRejectsEmptyIDLocally(t *testing.T) {
	called := false
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
		_, _ = w.Write([]byte(envBody(`{"movies":[]}`)))
	})
	if _, err := c.ListItems(context.Background(), "  "); err == nil {
		t.Fatal("empty list id must fail locally")
	}
	if called {
		t.Error("empty list id must not send a request")
	}
}

func TestAllListItemsStopsAtEmptyPageAndDedupes(t *testing.T) {
	pages := map[string]string{
		"1": `{"movies":[{"id":"YwrO3B","number":"ABP-123"},{"id":"k4EVE4","number":"ABP-124"}]}`,
		"2": `{"movies":[{"id":"k4EVE4","number":"ABP-124"},{"id":"e8r1OM","number":"ABP-125"}]}`,
		"3": `{"movies":[]}`,
	}
	var requested []string
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		requested = append(requested, page)
		body, ok := pages[page]
		if !ok {
			t.Fatalf("unexpected page %q", page)
		}
		_, _ = w.Write([]byte(envBody(body)))
	})

	items, err := c.AllListItems(context.Background(), "wanted")
	if err != nil {
		t.Fatalf("AllListItems: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %+v, want 3", items)
	}
	if fmt.Sprint(requested) != "[1 2 3]" {
		t.Errorf("requested pages = %v, want [1 2 3]", requested)
	}
	if items[2] != (ListItem{MovieID: "e8r1OM", Number: "ABP-125"}) {
		t.Errorf("items[2] = %+v", items[2])
	}
}

func TestAllListItemsKeepsFirstNumberForDuplicate(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write([]byte(envBody(`{"movies":[{"id":"YwrO3B","number":"ABP-123"}]}`)))
		case "2":
			_, _ = w.Write([]byte(envBody(`{"movies":[{"id":"YwrO3B","number":"ABP-999"}]}`)))
		default:
			_, _ = w.Write([]byte(envBody(`{"movies":[]}`)))
		}
	})

	items, err := c.AllListItems(context.Background(), "wanted")
	if err != nil {
		t.Fatalf("AllListItems: %v", err)
	}
	if len(items) != 1 || items[0].Number != "ABP-123" {
		t.Fatalf("items = %+v, want one ABP-123", items)
	}
}
