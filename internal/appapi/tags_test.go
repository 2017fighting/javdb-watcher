package appapi

import (
	"context"
	"net/http"
	"testing"
)

const tagsBody = `{"tags":[
	{"id":"8","name":"精選綜合","videos_count":1234},
	{"id":"10","name":"4小時以上作品","videos_count":117},
	{"id":"11","name":"16小時以上作品","videos_count":48},
	{"id":"","name":"没有 id 的不认"},
	{"id":"12","name":"  "}
]}`

func TestTagsReadsTheVocabularyEndpoint(t *testing.T) {
	var got *http.Request
	c, _ := handlerClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		_, _ = w.Write([]byte(envBody(tagsBody)))
	})
	c.Token = "tk"

	if _, err := c.TagVocabulary(context.Background(), 0); err != nil {
		t.Fatalf("TagVocabulary: %v", err)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/api/v2/tags" {
		t.Errorf("request = %s %s", got.Method, got.URL.Path)
	}
	if got.URL.Query().Get("type") != "0" {
		t.Errorf("type = %q, want 0", got.URL.Query().Get("type"))
	}
	if token := got.Header.Get("authorization"); token != "Bearer tk" {
		t.Errorf("authorization = %q, want Bearer tk", token)
	}
}

func TestTagsParsesTheVocabulary(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(tagsBody)))
	})
	tags, err := c.TagVocabulary(context.Background(), 0)
	if err != nil {
		t.Fatalf("TagVocabulary: %v", err)
	}
	if len(tags) != 3 {
		t.Fatalf("tags = %+v, want 3", tags)
	}
	want := []Tag{
		{ID: "8", Name: "精選綜合"},
		{ID: "10", Name: "4小時以上作品"},
		{ID: "11", Name: "16小時以上作品"},
	}
	for i, tag := range want {
		if tags[i] != tag {
			t.Errorf("tags[%d] = %+v, want %+v", i, tags[i], tag)
		}
	}
}

func TestTagsAlsoTakesABareArray(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(`[{"id":"8","name":"精選綜合"}]`)))
	})
	tags, err := c.TagVocabulary(context.Background(), 0)
	if err != nil {
		t.Fatalf("TagVocabulary: %v", err)
	}
	if len(tags) != 1 || tags[0] != (Tag{ID: "8", Name: "精選綜合"}) {
		t.Errorf("tags = %+v", tags)
	}
}

func TestTagVocabularyFlattensCategoryGroups(t *testing.T) {
	const grouped = `{"tags":[
		{"category":"基本","category_id":"main","tags":[
			{"id":"p","name":"可播放"},{"id":"c","name":"含字幕"}]},
		{"category":"類別","category_id":"category","tags":[
			{"id":"8","name":"精選綜合"},{"id":"10","name":"4小時以上作品"},
			{"id":"161","name":"16小時以上作品"},{"id":"28","name":"單體作品"}]}
	]}`
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(grouped)))
	})
	tags, err := c.TagVocabulary(context.Background(), 0)
	if err != nil {
		t.Fatalf("TagVocabulary: %v", err)
	}
	byName := map[string]string{}
	for _, tag := range tags {
		byName[tag.Name] = tag.ID
	}
	for name, want := range map[string]string{
		"精選綜合": "8", "4小時以上作品": "10", "16小時以上作品": "161", "單體作品": "28",
	} {
		if got := byName[name]; got != want {
			t.Errorf("%q id = %q, want %q", name, got, want)
		}
	}
}

func TestTagsRejectsAPayloadItCannotRead(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(`"不是词表"`)))
	})
	if _, err := c.TagVocabulary(context.Background(), 0); err == nil {
		t.Fatal("unreadable payload must fail")
	} else if Classify(err) != CodeProtocol {
		t.Errorf("Classify = %q, want %q", Classify(err), CodeProtocol)
	}
}

func TestTagsTakesAnEmptyVocabularyAsAnAnswer(t *testing.T) {
	c, _ := handlerClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(envBody(`{"tags":[]}`)))
	})
	tags, err := c.TagVocabulary(context.Background(), 0)
	if err != nil {
		t.Fatalf("TagVocabulary: %v", err)
	}
	if len(tags) != 0 {
		t.Errorf("tags = %+v, want empty", tags)
	}
}
