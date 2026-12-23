// Package mteam is the optional private-tracker data source: search, torrent
// download and local infohash derivation. Its failure modes are classified so
// callers can fall back to JavDB magnets in the same round.
package mteam

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

const DefaultHost = "https://api.m-team.cc"

// Options configures an M-Team integration.
type Options struct {
	Host   string
	APIKey string
	HTTP   *http.Client
	// Observer receives one result label per HTTP request: ok, transient or
	// permanent. It is used to feed jw_upstream_requests_total{upstream="mteam"}.
	Observer func(result string)
}

// Client is the M-Team client surface used by the loops.
type Client struct {
	host     string
	apiKey   string
	http     *http.Client
	observer func(string)
}

// New builds an M-Team client.
func New(opts Options) *Client {
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = DefaultHost
	}
	return &Client{
		host:     host,
		apiKey:   strings.TrimSpace(opts.APIKey),
		http:     opts.HTTP,
		observer: opts.Observer,
	}
}

// Torrent is the result of resolving one candidate: the raw .torrent bytes
// and the locally computed v1 infohash.
type Torrent struct {
	Infohash string
	Bytes    []byte
}

const searchPageSize = 100

// Resolve searches by number, picks one candidate, downloads its private
// torrent and computes the infohash from the raw bencode info bytes.
func (i *Client) Resolve(ctx context.Context, number string) (Torrent, error) {
	number = strings.TrimSpace(number)
	if number == "" {
		return Torrent{}, ValidationError{Message: "取种需要番号：搜索的 keyword 就是它"}
	}
	if i.apiKey == "" {
		return Torrent{}, authError("search", "M-Team 未配置 api key", nil)
	}
	c := &session{baseURL: i.host, apiKey: i.apiKey, http: i.http, observer: i.observer}
	hits, err := c.search(ctx, number, searchPageSize)
	if err != nil {
		return Torrent{}, err
	}
	chosen, ok := SelectHit(hits)
	if !ok {
		return Torrent{}, NotFoundError{Number: number}
	}
	raw, err := c.download(ctx, chosen.ID)
	if err != nil {
		return Torrent{}, err
	}
	infohash, err := Infohash(raw)
	if err != nil {
		return Torrent{}, protocolError("download", fmt.Sprintf("取回的种子不能用（id=%s）: %v", chosen.ID, err), err)
	}
	return Torrent{
		Infohash: infohash,
		Bytes:    raw,
	}, nil
}
