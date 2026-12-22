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

// Integration is the M-Team client surface used by the poll loop.
type Integration struct {
	host     string
	apiKey   string
	http     *http.Client
	observer func(string)
}

// New builds an M-Team integration.
func New(opts Options) *Integration {
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = DefaultHost
	}
	return &Integration{
		host:     host,
		apiKey:   strings.TrimSpace(opts.APIKey),
		http:     opts.HTTP,
		observer: opts.Observer,
	}
}

// Torrent is the result of resolving one candidate: the chosen search row,
// the raw .torrent bytes, and the locally computed v1 infohash.
type Torrent struct {
	ID        string
	Name      string
	Infohash  string
	Label     string
	SizeBytes int64
	Bytes     []byte
}

// LabelChinese marks a candidate whose labelsNew contains 中字.
const LabelChinese = "中文"

const searchPageSize = 100

// Resolve searches by number, picks one candidate, downloads its private
// torrent and computes the infohash from the raw bencode info bytes.
func (i *Integration) Resolve(ctx context.Context, number string) (Torrent, error) {
	number = strings.TrimSpace(number)
	if number == "" {
		return Torrent{}, ValidationError{Message: "取种需要番号：搜索的 keyword 就是它"}
	}
	if i.apiKey == "" {
		return Torrent{}, authError("search", "M-Team 未配置 api key", nil)
	}
	c := &client{baseURL: i.host, apiKey: i.apiKey, http: i.http, observer: i.observer}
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
		ID:        chosen.ID,
		Name:      chosen.Name,
		Infohash:  infohash,
		Label:     chosen.Label(),
		SizeBytes: chosen.SizeBytes,
		Bytes:     raw,
	}, nil
}
