// Package qbittorrent is the qBittorrent WebUI API client surface used by
// javdb-watcher: login, existence check, and magnet add. It never rewrites
// tags, savepaths, autorun, or the options of other torrents.
package qbittorrent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	loginPath      = "/api/v2/auth/login"
	propertiesPath = "/api/v2/torrents/properties"
	addPath        = "/api/v2/torrents/add"
)

// Error is a classified qBittorrent failure.
type Error struct {
	Op        string
	Status    int
	Message   string
	Permanent bool
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("qBittorrent %s (HTTP %d): %s", e.Op, e.Status, e.Message)
	}
	return fmt.Sprintf("qBittorrent %s: %s", e.Op, e.Message)
}

// IsPermanent reports whether retrying the same call cannot succeed.
func IsPermanent(err error) bool {
	var qe *Error
	return errors.As(err, &qe) && qe.Permanent
}

// IsLoginFailure reports whether err is a failed qBittorrent login. Login
// failures are transient round-level failures: the round is skipped and the
// next round probes again.
func IsLoginFailure(err error) bool {
	var qe *Error
	return errors.As(err, &qe) && qe.Op == "login"
}

// Client talks to one qBittorrent WebUI instance.
type Client struct {
	baseURL  string
	username string
	password string
	http     *http.Client
	mu       sync.Mutex
	cookies  []*http.Cookie
}

// NewClient builds a client for baseURL (scheme://host[:port]). The password
// comes from the environment; it is never logged or serialized.
func NewClient(baseURL, username, password string, httpClient *http.Client) *Client {
	c := &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
	}
	if httpClient != nil {
		copied := *httpClient
		if copied.Timeout == 0 {
			copied.Timeout = 15 * time.Second
		}
		c.http = &copied
	} else {
		c.http = &http.Client{Timeout: 15 * time.Second}
	}
	return c
}

// Login authenticates the session and keeps the cookie names and values
// returned by qBittorrent verbatim (SID, QBT_SID_<port>).
func (c *Client) Login(ctx context.Context) error {
	form := url.Values{
		"username": {c.username},
		"password": {c.password},
	}
	status, body, cookies, err := c.request(ctx, http.MethodPost, loginPath, nil, form, false)
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(body)
	// qBittorrent 5.2.0 answers a successful login with 204 No Content and a
	// Set-Cookie; older versions answer 200 with body "Ok.". A failed login
	// is 200 with body "Fails.".
	succeeded := status >= 200 && status < 300 &&
		(trimmed == "Ok." || (trimmed == "" && len(cookies) > 0))
	if !succeeded {
		// A failed login is a transient dependency failure: the process stays
		// up and the next round probes again. Startup still exits on it.
		return &Error{Op: "login", Status: status, Message: trimmed, Permanent: false}
	}
	c.mu.Lock()
	c.cookies = cookies
	c.mu.Unlock()
	return nil
}

// HasTorrent reports whether qBittorrent already holds this infohash.
func (c *Client) HasTorrent(ctx context.Context, infohash string) (bool, error) {
	q := url.Values{"hash": {strings.ToLower(infohash)}}
	status, body, _, err := c.request(ctx, http.MethodGet, propertiesPath, q, nil, true)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil
	}
	if status >= 200 && status < 300 {
		return true, nil
	}
	return false, statusError("properties", status, body)
}

// AddMagnet adds one magnet URI with only category=jav-style metadata. It
// never sends savepath, tags, or autoTMM. The boolean reports that qBittorrent
// considered the infohash already present, which is treated as success.
func (c *Client) AddMagnet(ctx context.Context, magnetURL, category string) (bool, error) {
	form := url.Values{
		"urls":     {magnetURL},
		"category": {category},
	}
	status, body, _, err := c.request(ctx, http.MethodPost, addPath, nil, form, true)
	if err != nil {
		return false, err
	}
	return interpretAddResponse(status, body)
}

// AddTorrent adds one private torrent file as multipart/form-data with only
// the category field. The file part carries the raw .torrent bytes and
// application/x-bittorrent content type. The boolean reports that qBittorrent
// considered the infohash already present, which is treated as success.
func (c *Client) AddTorrent(ctx context.Context, infohash string, torrent []byte, category string) (bool, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("category", category); err != nil {
		return false, &Error{Op: "add", Message: "encode category: " + err.Error(), Permanent: false}
	}
	safeName := strings.NewReplacer(`"`, "", `\`, "").Replace(strings.ToLower(strings.TrimSpace(infohash)) + ".torrent")
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="torrents"; filename="`+safeName+`"`)
	header.Set("Content-Type", "application/x-bittorrent")
	part, err := writer.CreatePart(header)
	if err != nil {
		return false, &Error{Op: "add", Message: "encode torrent part: " + err.Error(), Permanent: false}
	}
	if _, err := part.Write(torrent); err != nil {
		return false, &Error{Op: "add", Message: "encode torrent bytes: " + err.Error(), Permanent: false}
	}
	if err := writer.Close(); err != nil {
		return false, &Error{Op: "add", Message: "finish multipart: " + err.Error(), Permanent: false}
	}
	status, body, _, err := c.requestRaw(ctx, http.MethodPost, addPath, nil, buf.Bytes(), writer.FormDataContentType(), true)
	if err != nil {
		return false, err
	}
	return interpretAddResponse(status, body)
}

// addSummary is the JSON body qBittorrent 5.x answers POST /api/v2/torrents/add
// with, in place of the legacy "Ok." text. The three counts are required so a
// different JSON shape (the {"success":…} envelope below) never matches here.
type addSummary struct {
	AddedTorrentIDs []string `json:"added_torrent_ids"`
	FailureCount    *int     `json:"failure_count"`
	PendingCount    *int     `json:"pending_count"`
	SuccessCount    *int     `json:"success_count"`
}

func parseAddSummary(trimmed string) (addSummary, bool) {
	if !strings.HasPrefix(trimmed, "{") {
		return addSummary{}, false
	}
	var s addSummary
	if json.Unmarshal([]byte(trimmed), &s) != nil {
		return addSummary{}, false
	}
	if s.SuccessCount == nil || s.FailureCount == nil || s.PendingCount == nil {
		return addSummary{}, false
	}
	return s, true
}

func interpretAddResponse(status int, body string) (bool, error) {
	trimmed := strings.TrimSpace(body)
	lower := strings.ToLower(trimmed)

	// qBittorrent 5.x answers a successful add with a JSON summary
	// {"added_torrent_ids":[…],"failure_count":0,"pending_count":0,
	// "success_count":1} where older versions answered "Ok.". Parse it before
	// any substring check: a successful body contains "failure_count", which
	// the legacy "fail" test below would read as a rejection.
	if summary, ok := parseAddSummary(trimmed); ok {
		if status < 200 || status >= 300 {
			return false, statusError("add", status, trimmed)
		}
		if len(summary.AddedTorrentIDs) > 0 || *summary.SuccessCount > 0 {
			return false, nil
		}
		if *summary.FailureCount > 0 {
			if strings.Contains(lower, "already") || strings.Contains(lower, "exist") {
				return true, nil
			}
			return false, &Error{Op: "add", Status: status, Message: trimmed, Permanent: true}
		}
		if *summary.PendingCount > 0 {
			// Accepted and queued by qBittorrent; nothing to retry.
			return false, nil
		}
		// All counts zero: the request was accepted but nothing was added, which
		// is how 5.x reports an infohash it already holds.
		return true, nil
	}

	if strings.Contains(lower, "already") || strings.Contains(lower, "exist") {
		return true, nil
	}
	if status < 200 || status >= 300 {
		return false, statusError("add", status, trimmed)
	}
	if trimmed == "Ok." || strings.EqualFold(trimmed, "ok") || trimmed == "" {
		return false, nil
	}
	if trimmed == "Fails." || strings.Contains(lower, "fail") {
		return false, &Error{Op: "add", Status: status, Message: trimmed, Permanent: true}
	}
	var payload struct {
		Success *bool  `json:"success"`
		Error   string `json:"error"`
	}
	if json.Unmarshal([]byte(trimmed), &payload) == nil && payload.Success != nil {
		if *payload.Success {
			return false, nil
		}
		message := "qBittorrent add rejected"
		if payload.Error != "" {
			message += ": " + payload.Error
		}
		msgLower := strings.ToLower(payload.Error)
		if strings.Contains(msgLower, "already") || strings.Contains(msgLower, "exist") {
			return true, nil
		}
		return false, &Error{Op: "add", Status: status, Message: message, Permanent: true}
	}
	return false, &Error{Op: "add", Status: status, Message: trimmed, Permanent: true}
}

func statusError(op string, status int, body string) error {
	permanent := true
	if status >= 500 || status == http.StatusTooManyRequests ||
		status == http.StatusUnauthorized || status == http.StatusForbidden {
		permanent = false
	}
	return &Error{Op: op, Status: status, Message: strings.TrimSpace(body), Permanent: permanent}
}

func (c *Client) request(ctx context.Context, method, path string, query, form url.Values, withCookies bool) (int, string, []*http.Cookie, error) {
	var body []byte
	contentType := ""
	if method == http.MethodPost {
		body = []byte(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}
	return c.requestRaw(ctx, method, path, query, body, contentType, withCookies)
}

func (c *Client) requestRaw(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, withCookies bool) (int, string, []*http.Cookie, error) {
	status, raw, cookies, err := c.doRequestRaw(ctx, method, path, query, body, contentType, withCookies)
	if err != nil || !withCookies {
		return status, raw, cookies, err
	}
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return status, raw, cookies, nil
	}
	// The session cookie expired or qBittorrent restarted. Log in again once;
	// a failed login is returned as transient so the next round can retry.
	if loginErr := c.Login(ctx); loginErr != nil {
		return 0, "", nil, loginErr
	}
	return c.doRequestRaw(ctx, method, path, query, body, contentType, true)
}

func (c *Client) doRequestRaw(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, withCookies bool) (int, string, []*http.Cookie, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return 0, "", nil, &Error{Op: path, Message: "build request: " + err.Error(), Permanent: false}
	}
	if contentType != "" {
		req.Header.Set("content-type", contentType)
	}
	if withCookies {
		if cookieHeader := c.cookieHeader(); cookieHeader != "" {
			req.Header.Set("cookie", cookieHeader)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", nil, &Error{Op: path, Message: err.Error(), Permanent: false}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, "", nil, &Error{Op: path, Status: resp.StatusCode, Message: err.Error(), Permanent: false}
	}
	return resp.StatusCode, string(raw), resp.Cookies(), nil
}

func (c *Client) cookieHeader() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	parts := make([]string, 0, len(c.cookies))
	for _, cookie := range c.cookies {
		parts = append(parts, cookie.Name+"="+cookie.Value)
	}
	return strings.Join(parts, "; ")
}
