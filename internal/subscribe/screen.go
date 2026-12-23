package subscribe

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/2017fighting/javdb-watcher/internal/appapi"
	"github.com/2017fighting/javdb-watcher/internal/loopops"
	"github.com/2017fighting/javdb-watcher/internal/store"
)

const (
	tagTypeCategories = 0

	// 词表名字取自 lang 钉死的 zh-CN（`GET /api/v2/tags?type=0`，
	// 2026-12-23 实测简化字无空格）：id 8 "精选综合"，id 10 "4小时以上作品"，
	// id 161 "16小时以上作品"。写成繁体/带空格的名字一条也对不上（v0.1.2 的筛子就是这样
	// 空转了一整天，skipped 恒为 0）。
	screenTagCompilation = "精选综合"
	screenTagLongForm4H  = "4小时以上作品"
	screenTagLongForm16H = "16小时以上作品"
)

// screenRules maps vocabulary tag ids to the skip reason they trigger.
type screenRules struct {
	reasons map[string]string
}

// resolveScreen loads and caches the tag vocabulary once per process. A failed
// read is not cached: the round accepts every work unscreened, logs one warn,
// and the next round tries again. A credential failure is terminal and returns
// the wrapped error so the round pauses both loops.
func (l *Loop) resolveScreen(ctx context.Context) (*screenRules, error) {
	if l.screen != nil {
		return l.screen, nil
	}
	tags, err := l.javdb.TagVocabulary(ctx, tagTypeCategories)
	if err != nil {
		loopops.RecordUpstreamError(l.metrics, "javdb", appapi.IsPermanent(err))
		if appapi.IsAuthError(err) {
			return nil, fmt.Errorf("subscription screen vocabulary: %w", err)
		}
		l.metrics.SetScreenVocabularyOK(false)
		l.logger.Warn("subscription screen vocabulary unavailable; accepting works this round",
			"loop", loopName,
			"error_code", appapi.Classify(err),
			"error", err.Error(),
		)
		return nil, nil
	}
	l.metrics.RecordUpstream("javdb", "ok")
	rules := buildScreenRules(tags)
	l.screen = &rules
	l.metrics.SetScreenVocabularyOK(true)
	return l.screen, nil
}

func buildScreenRules(tags []appapi.Tag) screenRules {
	reasons := map[string]string{}
	for _, tag := range tags {
		switch tag.Name {
		case screenTagCompilation:
			reasons[tag.ID] = store.SkipReasonCompilation
		case screenTagLongForm4H, screenTagLongForm16H:
			reasons[tag.ID] = store.SkipReasonLongForm
		}
	}
	return screenRules{reasons: reasons}
}

func (r screenRules) match(tags []appapi.Tag) string {
	var compilation, longForm bool
	for _, tag := range tags {
		switch r.reasons[tag.ID] {
		case store.SkipReasonCompilation:
			compilation = true
		case store.SkipReasonLongForm:
			longForm = true
		}
	}
	if compilation {
		return store.SkipReasonCompilation
	}
	if longForm {
		return store.SkipReasonLongForm
	}
	return ""
}

func detailReleaseDate(raw string, fallback time.Time) *time.Time {
	if parsed, err := time.Parse("2006-01-02", strings.TrimSpace(raw)); err == nil {
		return &parsed
	}
	if fallback.IsZero() {
		return nil
	}
	date := time.Date(fallback.Year(), fallback.Month(), fallback.Day(), 0, 0, 0, 0, time.UTC)
	return &date
}
