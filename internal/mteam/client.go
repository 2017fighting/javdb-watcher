package mteam

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	originHeader       = "https://kp.m-team.cc/"
	userAgent          = "javdb-watcher"
	maxBody            = 16 << 20
	defaultHTTPTimeout = 30 * time.Second
	maxRedirects       = 10
)

// httpDoer is the minimal *http.Client surface used by the client.
type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type client struct {
	baseURL  string
	apiKey   string
	http     httpDoer
	observer func(string)
}

func (c *client) observe(err error) {
	if c.observer == nil {
		return
	}
	result := "ok"
	if err != nil {
		if IsPermanent(err) {
			result = "permanent"
		} else {
			result = "transient"
		}
	}
	c.observer(result)
}

func (c *client) search(ctx context.Context, keyword string, pageSize int) ([]Hit, error) {
	payload, err := json.Marshal(map[string]any{
		"mode":       "adult",
		"keyword":    keyword,
		"pageNumber": 1,
		"pageSize":   pageSize,
		"visible":    1,
	})
	if err != nil {
		return nil, fmt.Errorf("构造搜索请求: %w", err)
	}
	var data searchData
	if err := c.do(ctx, "/api/torrent/search", "application/json", bytes.NewReader(payload), &data); err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(data.Rows))
	for _, row := range data.Rows {
		size, _ := strconv.ParseInt(row.Size, 10, 64)
		seeders, _ := strconv.Atoi(row.Status.Seeders)
		hits = append(hits, Hit{
			ID:        row.ID,
			Name:      row.Name,
			SizeBytes: size,
			Seeders:   seeders,
			Discount:  row.Status.Discount,
			Labels:    row.LabelsNew,
		})
	}
	return hits, nil
}

func (c *client) do(ctx context.Context, path, contentType string, body io.Reader, out any) error {
	err := c.post(ctx, path, contentType, body, out)
	c.observe(err)
	return err
}

func (c *client) post(ctx context.Context, path, contentType string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+path, body)
	if err != nil {
		return protocolError(path, "构造请求失败: "+err.Error(), err)
	}
	c.setHeaders(req, contentType)

	resp, err := c.apiClient().Do(req)
	if err != nil {
		return transportError(path, ctx.Err(), err)
	}
	defer func() { _ = resp.Body.Close() }()

	if err := classifyStatus(resp, path); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return transportError(path, ctx.Err(), err)
	}
	if err := classifyEnvelope(raw, path); err != nil {
		return err
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return protocolError(path, "响应不是合法 JSON: "+preview(raw), err)
	}
	if out == nil || len(envelope.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return protocolError(path, "响应的 data 形状不认识: "+err.Error(), err)
	}
	return nil
}

func (c *client) setHeaders(req *http.Request, contentType string) {
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Origin", originHeader)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
}

func classifyStatus(resp *http.Response, op string) error {
	status := resp.StatusCode
	if status >= 300 && status < 400 {
		return protocolError(op, fmt.Sprintf(
			"API 端点回了 HTTP %d（Location=%q）—— 这是 Cloudflare 按 User-Agent 拦人，不是鉴权失败",
			status, resp.Header.Get("Location")), nil)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return authError(op, fmt.Sprintf("%s 回 HTTP %d：api key 被拒", op, status), nil)
	}
	if status >= 500 || status == http.StatusTooManyRequests {
		return networkError(op, fmt.Sprintf("%s 回 HTTP %d", op, status), nil)
	}
	if status < 200 || status >= 300 {
		return protocolError(op, fmt.Sprintf("%s 回 HTTP %d", op, status), nil)
	}
	return nil
}

func classifyEnvelope(raw []byte, op string) error {
	var envelope struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return protocolError(op, "响应不是合法 JSON: "+preview(raw), err)
	}
	if envelope.Code == "0" {
		return nil
	}
	switch {
	case envelope.Code == "401", strings.Contains(envelope.Message, "key無效"):
		return authError(op, "M-Team 拒绝了 api key（"+envelope.Message+"）", nil)
	case strings.Contains(envelope.Message, "超出有效期"), strings.Contains(envelope.Message, "不可用"):
		return protocolError(op, "M-Team 下载链接已过期（"+envelope.Message+"）", nil)
	default:
		return protocolError(op, fmt.Sprintf("M-Team 返回失败（code=%s）：%s", envelope.Code, envelope.Message), nil)
	}
}

func (c *client) base() string {
	return strings.TrimRight(c.baseURL, "/")
}

func (c *client) apiHost() string {
	parsed, err := url.Parse(c.base())
	if err != nil {
		return ""
	}
	return parsed.Host
}

func stripCredentialFor(req *http.Request, apiHost string) {
	if apiHost == "" || req.URL.Host == apiHost {
		return
	}
	req.Header.Del("x-api-key")
	req.Header.Del("Origin")
}

func (c *client) apiClient() *http.Client {
	cp := c.baseClient()
	cp.CheckRedirect = noRedirect
	return cp
}

func (c *client) baseClient() *http.Client {
	if hc, ok := c.http.(*http.Client); ok && hc != nil {
		cp := *hc
		if cp.Timeout == 0 {
			cp.Timeout = defaultHTTPTimeout
		}
		return &cp
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func preview(raw []byte) string {
	return truncate(strings.TrimSpace(string(raw)), 120)
}

type searchData struct {
	Rows []searchRow `json:"data"`
}

type searchRow struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Size      string   `json:"size"`
	LabelsNew []string `json:"labelsNew"`
	Status    struct {
		Seeders  string `json:"seeders"`
		Discount string `json:"discount"`
	} `json:"status"`
}
