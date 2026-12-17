// Package deezer looks songs and albums up in Deezer's public catalogue, which
// needs no account or key.
package deezer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultURL is the public API.
const DefaultURL = "https://api.deezer.com"

// Deezer allows 50 requests every 5 seconds.
var spacing = 120 * time.Millisecond

// Client talks to the API. Answers are kept for a while, because the songs of an
// album ask the same questions.
type Client struct {
	baseURL string
	http    *http.Client

	mu   sync.Mutex
	next time.Time
	seen map[string][]byte
}

// New builds a client. baseURL is DefaultURL outside of tests.
func New(baseURL string, timeout time.Duration) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: timeout},
		seen: map[string][]byte{}}
}

// Artist is a name in the catalogue.
type Artist struct {
	Name string `json:"name"`
}

// Track is a song as a search or an album lists it.
type Track struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Duration int    `json:"duration"`
	Artist   Artist `json:"artist"`
	Album    struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
	} `json:"album"`
}

// Album is a release with its songs in order.
type Album struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Artist      Artist `json:"artist"`
	Type        string `json:"record_type"` // album, ep, single or compile
	ReleaseDate string `json:"release_date"`
	Total       int    `json:"nb_tracks"`
	Tracks      struct {
		Data []Track `json:"data"`
	} `json:"tracks"`
}

// Search returns the songs that match a query, best first.
func (c *Client) Search(ctx context.Context, query string) ([]Track, error) {
	var out struct {
		Data []Track `json:"data"`
	}
	err := c.get(ctx, "/search?limit=25&q="+url.QueryEscape(query), &out)
	return out.Data, err
}

// SearchAlbums returns the albums that match a query, best first and without
// their songs.
func (c *Client) SearchAlbums(ctx context.Context, query string) ([]Album, error) {
	var out struct {
		Data []Album `json:"data"`
	}
	err := c.get(ctx, "/search/album?limit=15&q="+url.QueryEscape(query), &out)
	return out.Data, err
}

// Album returns one album with its songs.
func (c *Client) Album(ctx context.Context, id int64) (Album, error) {
	var out Album
	err := c.get(ctx, fmt.Sprintf("/album/%d", id), &out)
	return out, err
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	c.mu.Lock()
	data, ok := c.seen[path]
	wait := time.Until(c.next)
	if !ok {
		c.next = time.Now().Add(max(wait, 0) + spacing)
	}
	c.mu.Unlock()
	if ok {
		return json.Unmarshal(data, out)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("deezer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("deezer: unexpected status %s", resp.Status)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(&raw); err != nil {
		return fmt.Errorf("deezer: decoding the answer: %w", err)
	}
	// Errors, the request limit among them, arrive with status 200.
	var failed struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &failed) == nil && failed.Error.Code != 0 {
		return fmt.Errorf("deezer: error %d: %s", failed.Error.Code, failed.Error.Message)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("deezer: decoding the answer: %w", err)
	}
	c.mu.Lock()
	if len(c.seen) >= 100 { // small and short-lived: the machine has little memory
		clear(c.seen)
	}
	c.seen[path] = raw
	c.mu.Unlock()
	return nil
}
