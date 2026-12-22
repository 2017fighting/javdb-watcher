// Package qbittorrent is the qBittorrent WebUI API client surface used by
// javdb-watcher: login, existence check, and magnet add. It never rewrites
// tags, savepaths, autorun, or other torrents' settings.
package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	if status < 200 || status >= 300 || trimmed != "Ok." {
		if status >= 500 || status == http.StatusTooManyRequests {
			return &Error{Op: "login", Status: status, Message: trimmed, Permanent: false}
		}
		return &Error{Op: "login", Status: status, Message: trimmed, Permanent: true}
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
	trimmed := strings.TrimSpace(body)
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "already") || strings.Contains(lower, "exist") {
		return true, nil
	}
	if status < 200 || status >= 300 {
		return false, statusError("add", status, trimmed)
	}
	if trimmed == "Ok." || strings.EqualFold(trimmed, "ok") {
		return false, nil
	}
	if trimmed == "Fails." || strings.Contains(lower, "fail") {
		return false, &Error{Op: "add", Status: status, Message: trimmed, Permanent: true}
	}
	return false, &Error{Op: "add", Status: status, Message: trimmed, Permanent: true}
}

func statusError(op string, status int, body string) error {
	permanent := true
	if status >= 500 || status == http.StatusTooManyRequests {
		permanent = false
	}
	return &Error{Op: op, Status: status, Message: strings.TrimSpace(body), Permanent: permanent}
}

func (c *Client) request(ctx context.Context, method, path string, query, form url.Values, withCookies bool) (int, string, []*http.Cookie, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, "", nil, &Error{Op: path, Message: "build request: " + err.Error(), Permanent: false}
	}
	if method == http.MethodPost {
		req.Header.Set("content-type", "application/x-www-form-urlencoded")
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
