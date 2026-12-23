package subscribe_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/2017fighting/javdb-watcher/internal/config"
	"github.com/2017fighting/javdb-watcher/internal/poll"
	"github.com/2017fighting/javdb-watcher/internal/store"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func detailMovie(id, number, title, release string, tags map[string]string) map[string]any {
	tagRows := make([]map[string]string, 0, len(tags))
	for tagID, name := range tags {
		tagRows = append(tagRows, map[string]string{"id": tagID, "name": name})
	}
	return map[string]any{
		"id":           id,
		"number":       number,
		"title":        title,
		"release_date": release,
		"tags":         tagRows,
	}
}

func TestSubscriptionRoundScreensCompilationAndLongForm(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.vocab = []map[string]any{
		{"category": "類別", "category_id": "category", "tags": []map[string]any{
			{"id": "8", "name": "精选综合"},
			{"id": "10", "name": "4小时以上作品"},
			{"id": "161", "name": "16小时以上作品"},
			{"id": "28", "name": "單體作品"},
		}},
	}
	fx.javdb.setActorPages("actorA", []map[string]string{
		{"id": "compMovie", "number": "CMP-001", "release_date": "2026-12-22"},
		{"id": "longMovie", "number": "LNG-001", "release_date": "2026-12-22"},
		{"id": "extraLongMovie", "number": "XLP-001", "release_date": "2026-12-22"},
		{"id": "keepMovie", "number": "KEEP-001", "release_date": "2026-12-22"},
	})
	fx.javdb.setDetail("compMovie", detailMovie("compMovie", "CMP-001", "Compilation Title", "2026-12-21", map[string]string{
		"8": "精选综合",
	}))
	fx.javdb.setDetail("longMovie", detailMovie("longMovie", "LNG-001", "Long Title", "2026-12-20", map[string]string{
		"10": "4小时以上作品",
	}))
	fx.javdb.setDetail("extraLongMovie", detailMovie("extraLongMovie", "XLP-001", "Extra Long Title", "2026-12-19", map[string]string{
		"161": "16小时以上作品",
	}))
	fx.javdb.setDetail("keepMovie", detailMovie("keepMovie", "KEEP-001", "Keep Title", "2026-12-22", map[string]string{
		"28": "單體作品",
	}))
	fx.javdb.setMagnets("keepMovie", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("compMovie", validMagnet(hashB, true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("longMovie", validMagnet(strings.Repeat("c", 40), true, true, 100, "2026-12-22"))
	fx.javdb.setMagnets("extraLongMovie", validMagnet(strings.Repeat("d", 40), true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}

	sub, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	skips, err := fx.store.ListSkips(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(skips) != 3 {
		t.Fatalf("skips = %+v, want 3", skips)
	}
	byMovie := map[string]store.SubscriptionSkip{}
	for _, sk := range skips {
		byMovie[sk.MovieID] = sk
	}
	comp := byMovie["compMovie"]
	if comp.Reason != store.SkipReasonCompilation || comp.Number != "CMP-001" || comp.Title != "Compilation Title" {
		t.Errorf("compilation skip = %+v", comp)
	}
	if comp.ReleaseDate == nil || comp.ReleaseDate.Format("2006-01-02") != "2026-12-21" {
		t.Errorf("compilation skip release_date = %v, want 2026-12-21", comp.ReleaseDate)
	}
	if comp.SkippedAt.IsZero() {
		t.Error("compilation skip skipped_at is zero")
	}
	long := byMovie["longMovie"]
	if long.Reason != store.SkipReasonLongForm || long.Number != "LNG-001" || long.Title != "Long Title" {
		t.Errorf("long-form skip = %+v", long)
	}
	if long.ReleaseDate == nil || long.ReleaseDate.Format("2006-01-02") != "2026-12-20" {
		t.Errorf("long-form skip release_date = %v, want 2026-12-20", long.ReleaseDate)
	}
	extraLong := byMovie["extraLongMovie"]
	if extraLong.Reason != store.SkipReasonLongForm || extraLong.Number != "XLP-001" {
		t.Errorf("16h long-form skip = %+v", extraLong)
	}

	for _, id := range []string{"compMovie", "longMovie", "extraLongMovie"} {
		if _, err := fx.store.GetTask(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s task err = %v, want ErrNotFound", id, err)
		}
		if _, err := fx.store.VersionByMovieID(ctx, id); err != store.ErrNotFound {
			t.Errorf("%s version err = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := fx.store.GetTask(ctx, "keepMovie"); err != nil {
		t.Fatalf("keepMovie task: %v", err)
	}
	if v, err := fx.store.VersionByMovieID(ctx, "keepMovie"); err != nil {
		t.Fatalf("keepMovie version: %v", err)
	} else if v.State != store.StateHandedOff || v.Infohash != hashA {
		t.Errorf("keepMovie version = %+v", v)
	}

	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonCompilation)); got != 1 {
		t.Errorf("skipped_total{compilation} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonLongForm)); got != 2 {
		t.Errorf("skipped_total{long_form} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(fx.metrics.ScreenVocabularyOK); got != 1 {
		t.Errorf("screen_vocabulary_ok = %v, want 1", got)
	}
	if got := fx.vocabCalls(); got != 1 {
		t.Errorf("vocabulary requests = %d, want 1", got)
	}
	for _, req := range fx.javdbRequests() {
		q, _ := url.ParseQuery(req.query)
		switch {
		case req.path == "/api/v2/tags":
			if q.Get("type") != "0" {
				t.Errorf("tag vocabulary type = %q, want 0", q.Get("type"))
			}
		case req.path == "/api/v1/movies/tags" && strings.HasPrefix(q.Get("filter_by"), "0:a:"):
			if q.Get("sort_by") != "release" || q.Get("order_by") != "desc" {
				t.Errorf("actress works query = %q, want sort_by=release&order_by=desc", req.query)
			}
		case strings.HasPrefix(req.path, "/api/v4/movies/"):
			if q.Get("from_rankings") != "false" {
				t.Errorf("detail query = %q, want from_rankings=false", req.query)
			}
		}
	}

	summaryFound := false
	for _, line := range fx.logLines(t) {
		if line["level"] == "info" && line["loop"] == "subscription" && line["dry_run"] == false {
			summaryFound = true
			if line["seen"] != float64(4) || line["handed_off"] != float64(1) || line["skipped"] != float64(3) {
				t.Errorf("summary fields = %v", line)
			}
		}
		if line["level"] == "error" || line["level"] == "warn" {
			t.Errorf("unexpected warn/error log: %v", line)
		}
	}
	if !summaryFound {
		t.Errorf("missing subscription round summary; logs=%v", fx.logLines(t))
	}
}

func TestSubscriptionRoundDoesNotSkipSoloWorkByActorCount(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA", []map[string]string{
		{"id": "soloMovie", "number": "SOLO-001", "release_date": "2026-12-22"},
	})
	detail := detailMovie("soloMovie", "SOLO-001", "Solo Title", "2026-12-22", map[string]string{
		"28": "單體作品",
	})
	detail["actors"] = []map[string]string{{"id": "oneActor", "name": "Only One"}}
	fx.javdb.setDetail("soloMovie", detail)
	fx.javdb.setMagnets("soloMovie", validMagnet(hashA, true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round: %v", err)
	}

	sub, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	if skips, err := fx.store.ListSkips(ctx, sub.ID); err != nil {
		t.Fatal(err)
	} else if len(skips) != 0 {
		t.Fatalf("solo work was skipped: %+v", skips)
	}
	if _, err := fx.store.GetTask(ctx, "soloMovie"); err != nil {
		t.Fatalf("solo work task: %v", err)
	}
	if v, err := fx.store.VersionByMovieID(ctx, "soloMovie"); err != nil {
		t.Fatalf("solo work version: %v", err)
	} else if v.State != store.StateHandedOff || v.Infohash != hashA {
		t.Errorf("solo work version = %+v", v)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonCompilation)); got != 0 {
		t.Errorf("skipped_total{compilation} = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonLongForm)); got != 0 {
		t.Errorf("skipped_total{long_form} = %v, want 0", got)
	}
}

func TestSubscriptionRoundAcceptsAllWhenVocabularyFailsThenRecovers(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA", []map[string]string{
		{"id": "acceptedMovie", "number": "ACC-001", "release_date": "2026-12-22"},
		{"id": "compMovie", "number": "CMP-001", "release_date": "2026-12-22"},
	})
	fx.javdb.setDetail("acceptedMovie", detailMovie("acceptedMovie", "ACC-001", "Accepted", "2026-12-22", map[string]string{
		"28": "單體作品",
	}))
	fx.javdb.setDetail("compMovie", detailMovie("compMovie", "CMP-001", "Compilation", "2026-12-22", map[string]string{
		"8": "精选综合",
	}))
	fx.javdb.setMagnets("acceptedMovie", validMagnet(hashA, true, true, 100, "2026-12-22"))
	fx.javdb.setVocabFailure(true)

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 1: %v", err)
	}
	if _, err := fx.store.GetTask(ctx, "acceptedMovie"); err != nil {
		t.Fatalf("acceptedMovie task: %v", err)
	}
	if v, err := fx.store.VersionByMovieID(ctx, "acceptedMovie"); err != nil {
		t.Fatalf("acceptedMovie version: %v", err)
	} else if v.State != store.StateHandedOff {
		t.Errorf("acceptedMovie version = %+v", v)
	}
	sub, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	if skips, err := fx.store.ListSkips(ctx, sub.ID); err != nil {
		t.Fatal(err)
	} else if len(skips) != 0 {
		t.Fatalf("vocabulary failure must not screen: %+v", skips)
	}
	if got := testutil.ToFloat64(fx.metrics.ScreenVocabularyOK); got != 0 {
		t.Errorf("screen_vocabulary_ok = %v, want 0", got)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonCompilation)); got != 0 {
		t.Errorf("skipped_total{compilation} = %v, want 0", got)
	}
	warns := 0
	for _, line := range fx.logLines(t) {
		if line["level"] == "warn" {
			warns++
		}
		if line["level"] == "error" {
			t.Errorf("unexpected error log: %v", line)
		}
	}
	if warns != 1 {
		t.Errorf("warn logs = %d, want exactly 1; logs=%v", warns, fx.logLines(t))
	}

	fx.javdb.setVocabFailure(false)
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round 2: %v", err)
	}
	skips, err := fx.store.ListSkips(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(skips) != 1 || skips[0].MovieID != "compMovie" || skips[0].Reason != store.SkipReasonCompilation {
		t.Fatalf("skips after vocabulary recovery = %+v", skips)
	}
	if got := testutil.ToFloat64(fx.metrics.ScreenVocabularyOK); got != 1 {
		t.Errorf("screen_vocabulary_ok after recovery = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonCompilation)); got != 1 {
		t.Errorf("skipped_total{compilation} after recovery = %v, want 1", got)
	}
	if got := fx.vocabCalls(); got != 2 {
		t.Errorf("vocabulary requests = %d, want 2 (failure not cached)", got)
	}
	if warns := countLevel(fx.logLines(t), "warn"); warns != 1 {
		t.Errorf("warn logs after recovery = %d, want 1", warns)
	}
}

func TestSubscriptionRoundCachesVocabularyUntilRestart(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA", []map[string]string{
		{"id": "waitingMovie", "number": "WAIT-001", "release_date": "2026-12-22"},
	})

	for i := 1; i <= 2; i++ {
		if err := fx.loop.Round(ctx); err != nil {
			t.Fatalf("Round %d: %v", i, err)
		}
	}
	if got := fx.vocabCalls(); got != 1 {
		t.Errorf("vocabulary requests after two rounds = %d, want 1 (cached)", got)
	}
	if got := fx.detailCalls()["waitingMovie"]; got != 2 {
		t.Errorf("detail calls after two rounds = %d, want 2", got)
	}
	if got := testutil.ToFloat64(fx.metrics.ScreenVocabularyOK); got != 1 {
		t.Errorf("screen_vocabulary_ok = %v, want 1", got)
	}

	fx.restartLoop()
	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("Round after restart: %v", err)
	}
	if got := fx.vocabCalls(); got != 2 {
		t.Errorf("vocabulary requests after restart = %d, want 2 (refetched)", got)
	}
	if got := fx.detailCalls()["waitingMovie"]; got != 3 {
		t.Errorf("detail calls after restart = %d, want 3", got)
	}
}

func TestSubscriptionSkipRecordIsUniqueAndNotCountedTwice(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA", []map[string]string{
		{"id": "compMovie", "number": "CMP-001", "release_date": "2026-12-22"},
	})
	fx.javdb.setDetail("compMovie", detailMovie("compMovie", "CMP-001", "Compilation", "2026-12-22", map[string]string{
		"8": "精选综合",
	}))

	for i := 1; i <= 2; i++ {
		if err := fx.loop.Round(ctx); err != nil {
			t.Fatalf("Round %d: %v", i, err)
		}
	}

	sub, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	skips, err := fx.store.ListSkips(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(skips) != 1 {
		t.Fatalf("skips after two rounds = %+v, want 1", skips)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonCompilation)); got != 1 {
		t.Errorf("skipped_total{compilation} = %v, want 1 after two rounds", got)
	}
	if _, err := fx.store.GetTask(ctx, "compMovie"); err != store.ErrNotFound {
		t.Errorf("compMovie task err = %v, want ErrNotFound", err)
	}
}

func TestSubscriptionScreenNeverAppliesToListItems(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t, 10, config.Subscription{ActressActorID: "actorA", Note: "A"})
	fx.javdb.setActorPages("actorA", []map[string]string{
		{"id": "bothMovie", "number": "BOTH-001", "release_date": "2026-12-22"},
	})
	fx.javdb.setListPages([]map[string]string{
		{"id": "bothMovie", "number": "BOTH-001"},
	})
	fx.javdb.setDetail("bothMovie", detailMovie("bothMovie", "BOTH-001", "Both Title", "2026-12-22", map[string]string{
		"8": "精选综合",
	}))
	fx.javdb.setMagnets("bothMovie", validMagnet(hashA, true, true, 100, "2026-12-22"))

	if err := fx.loop.Round(ctx); err != nil {
		t.Fatalf("subscription round: %v", err)
	}
	sub, err := fx.store.GetSubscriptionByActorID(ctx, "actorA")
	if err != nil {
		t.Fatal(err)
	}
	skips, err := fx.store.ListSkips(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(skips) != 1 || skips[0].MovieID != "bothMovie" || skips[0].Reason != store.SkipReasonCompilation {
		t.Fatalf("subscription skips = %+v, want bothMovie compilation", skips)
	}
	if _, err := fx.store.GetTask(ctx, "bothMovie"); err != store.ErrNotFound {
		t.Fatalf("subscription side must not create task: err=%v", err)
	}

	pollLoop := poll.New(poll.Options{
		ListID:      "k4EVE4",
		Category:    "jav",
		MaxPerRound: 10,
		JavDB:       fx.api,
		MTeam:       nil,
		QBT:         fx.qc,
		Store:       fx.store,
		Metrics:     fx.metrics,
		Logger:      fx.logger,
		Now:         fx.opts.Now,
	})
	if err := pollLoop.Round(ctx); err != nil {
		t.Fatalf("poll round 1: %v", err)
	}
	if err := pollLoop.Round(ctx); err != nil {
		t.Fatalf("poll round 2: %v", err)
	}

	task, err := fx.store.GetTask(ctx, "bothMovie")
	if err != nil {
		t.Fatalf("list task: %v", err)
	}
	if task.SubscriptionID != nil {
		t.Errorf("list task subscription_id = %v, want nil", task.SubscriptionID)
	}
	version, err := fx.store.VersionByMovieID(ctx, "bothMovie")
	if err != nil {
		t.Fatalf("list version: %v", err)
	}
	if version.State != store.StateHandedOff || version.Infohash != hashA || version.ListRemovalPending {
		t.Errorf("list version = %+v, want handed_off and removal completed", version)
	}
	if got := testutil.ToFloat64(fx.metrics.HandoffsTotal.WithLabelValues("poll")); got != 1 {
		t.Errorf("poll handoffs_total = %v, want 1", got)
	}
	if got := testutil.ToFloat64(fx.metrics.SkippedTotal.WithLabelValues(store.SkipReasonCompilation)); got != 1 {
		t.Errorf("skipped_total{compilation} = %v, want 1", got)
	}
	if got := fx.detailCalls()["bothMovie"]; got != 1 {
		t.Errorf("detail calls for bothMovie = %d, want 1 (list side never screens)", got)
	}
	if got := fx.vocabCalls(); got != 1 {
		t.Errorf("vocabulary requests = %d, want 1", got)
	}
	sawRemove := false
	for _, req := range fx.javdbRequests() {
		if req.method == "POST" && req.path == "/api/v1/lists/k4EVE4/movie_actions" {
			sawRemove = true
			if req.form.Get("name") != "remove" || req.form.Get("movie_id") != "bothMovie" {
				t.Errorf("remove form = %v", req.form)
			}
		}
	}
	if !sawRemove {
		t.Error("list item was not removed from JavDB after poll handoff")
	}
	skips, err = fx.store.ListSkips(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(skips) != 1 {
		t.Errorf("skip rows after poll = %+v, want still 1", skips)
	}
}

func countLevel(lines []map[string]any, level string) int {
	n := 0
	for _, line := range lines {
		if line["level"] == level {
			n++
		}
	}
	return n
}
