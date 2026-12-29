package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	maxAnswer   = 16 << 20 // far more than the largest answer of the API
	maxRequests = 4        // at the same time; more of them wait
)

// Client asks a running Backplane through its API.
type Client struct {
	base, token string
	http        *http.Client
	slots       chan struct{}
}

// NewClient takes the address of Backplane, such as https://backplane.example, and an API token.
func NewClient(address, token string) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the address of Backplane must look like https://backplane.example")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("an API token is missing: make one on the Account page")
	}
	return &Client{
		base:  strings.TrimRight(u.String(), "/") + "/api/v1",
		token: token,
		slots: make(chan struct{}, maxRequests),
		http: &http.Client{
			Timeout: 30 * time.Second,
			// The token must not travel to wherever a redirect points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// ask sends a request and returns the JSON of the answer.
func (c *Client) ask(ctx context.Context, method, path string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach Backplane: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return nil, fmt.Errorf("read the answer of Backplane: %w", err)
	}
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, fmt.Errorf("%s redirects to another address: set the address of Backplane to that one", c.base)
	case len(body) > maxAnswer:
		return nil, errors.New("the answer of Backplane is too long")
	case !json.Valid(body):
		return nil, fmt.Errorf("%s answers with HTTP %d and no JSON: is it a Backplane with an API?", c.base, resp.StatusCode)
	case resp.StatusCode >= 400:
		var fail struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &fail) != nil || fail.Error == "" {
			return nil, fmt.Errorf("backplane answers with HTTP %d", resp.StatusCode)
		}
		return nil, errors.New(fail.Error)
	}
	return bytes.TrimSpace(body), nil
}
