package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"time"
)

// Client calls the master. It's used by workers and by the CLI; the
// TLS config decides which it is.
type Client struct {
	Base *url.URL
	HTTP *http.Client
}

// NewClient makes a client for the master at base.
func NewClient(base *url.URL, tlsConfig *tls.Config) *Client {
	return &Client{
		Base: base,
		HTTP: &http.Client{Transport: &http.Transport{
			TLSClientConfig:     tlsConfig,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
		}},
	}
}

// Do sends in (if not nil) to path with method and decodes the reply
// into out (if not nil). It reports a 204 as (false, nil), and any
// error reply as an *Error.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base.JoinPath(path).String(), body)
	if err != nil {
		return false, err
	}
	req.Header.Set(ProtocolHeader, Protocol)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return false, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return false, err
	}
	if resp.StatusCode >= 300 {
		e := &Error{Status: resp.StatusCode}
		if json.Unmarshal(data, e) != nil || e.Message == "" {
			e.Code, e.Message = "http", fmt.Sprintf("%s: %.200s", resp.Status, data)
		}
		return false, e
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return false, fmt.Errorf("%s %s: decoding reply: %w", method, path, err)
		}
	}
	return true, nil
}

// Backoff is jittered exponential backoff from Min to Max.
type Backoff struct {
	Min, Max time.Duration
	n        int
}

// Next is how long to wait before the next try.
func (b *Backoff) Next() time.Duration {
	d := b.Min << min(b.n, 16)
	if d > b.Max || d <= 0 {
		d = b.Max
	} else {
		b.n++
	}
	// Full jitter in [d/2, d), so many workers restarted at once don't
	// all call back in step.
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

// Reset starts over from Min, after a success.
func (b *Backoff) Reset() { b.n = 0 }

// Sleep waits d or until ctx is done.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
