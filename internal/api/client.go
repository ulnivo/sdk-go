// Package api is the HTTP client of the Ulnivo API for API-token callers (spec/openapi.yaml, tag sdk).
package api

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

	"github.com/ulnivo/sdk-go/internal/retry"
)

const (
	apiPath      = "/api/v1"
	maxJSONBytes = 8 << 20
	maxErrorBody = 64 << 10
)

// Config configures a Client.
type Config struct {
	// BaseURL is the server address, with or without the /api/v1 suffix.
	BaseURL string
	// Bearer is the full Authorization bearer value: ulnivo_pat_<authPart>. NewPublic ignores it.
	Bearer     string
	HTTPClient *http.Client
	Retry      retry.Policy
	UserAgent  string
}

// Client calls one Ulnivo server. It is safe for concurrent use.
type Client struct {
	base      *url.URL
	bearer    string
	http      *http.Client
	retry     retry.Policy
	userAgent string
}

// New checks the config and returns a client that signs in with the bearer.
func New(cfg Config) (*Client, error) {
	if cfg.Bearer == "" {
		return nil, errors.New("ulnivo: bearer value is empty")
	}
	return newClient(cfg)
}

// NewPublic returns a client for the public endpoints. It never sends an Authorization header.
func NewPublic(cfg Config) (*Client, error) {
	cfg.Bearer = ""
	return newClient(cfg)
}

func newClient(cfg Config) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, errors.New("ulnivo: BaseURL must be an http or https address")
	}
	base.RawQuery, base.Fragment = "", ""
	base.Path = strings.TrimSuffix(strings.TrimSuffix(base.Path, "/"), apiPath) + apiPath
	c := &Client{base: base, bearer: cfg.Bearer, http: cfg.HTTPClient, retry: cfg.Retry, userAgent: cfg.UserAgent}
	if c.http == nil {
		c.http = &http.Client{}
	}
	if c.userAgent == "" {
		c.userAgent = "ulnivo-sdk-go"
	}
	return c, nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Request, error) {
	u := *c.base
	u.Path += path
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	req.Header.Set("User-Agent", c.userAgent)
	return req, nil
}

// send performs one request and turns failures into *Error or *transportError.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &transportError{withoutAddress(err, req.URL.Host)}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

// withoutAddress leaves the address out of a connection error, all but the host: the path names a file or holds the
// token of a share link, and such messages end up in logs and problem reports.
func withoutAddress(err error, host string) error {
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return fmt.Errorf("%s: %w", host, urlError.Err)
	}
	return err
}

func readError(resp *http.Response) error {
	e := &Error{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var parsed struct{ Title, Code, Detail string }
	if json.Unmarshal(body, &parsed) == nil {
		e.Title, e.Code, e.Detail = parsed.Title, parsed.Code, parsed.Detail
	}
	return e
}

// doJSON sends a JSON request and decodes the answer into out (nil to ignore it).
// With safe set, every retryable failure is retried; otherwise only answers that say the server did nothing.
func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, in, out any, safe bool) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	classify := refusedAdvice
	if safe {
		classify = RetryAdvice
	}
	return c.retry.Do(ctx, classify, func(int) error {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := c.newRequest(ctx, method, path, query, body)
		if err != nil {
			return err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.send(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if out == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJSONBytes))
			return nil
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(out); err != nil {
			return &transportError{fmt.Errorf("decoding answer: %w", err)}
		}
		return nil
	})
}

func drivePath(drive string, parts ...string) string {
	path := "/drives/" + url.PathEscape(drive)
	for _, part := range parts {
		path += "/" + url.PathEscape(part)
	}
	return path
}
