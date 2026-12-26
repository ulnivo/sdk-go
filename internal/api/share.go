package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// PublicShare calls GET /public/shares/{token}.
func (c *Client) PublicShare(ctx context.Context, token string) (PublicShare, error) {
	var out PublicShare
	err := c.doJSON(ctx, http.MethodGet, sharePath(token), nil, nil, &out, true)
	return out, err
}

// ShareContent reads the sealed bytes of a shared file over one connection, the way a browser does, so the download
// counts as one for the server's limits. It is for one goroutine.
type ShareContent struct {
	client *Client
	token  string
	size   int64
	body   io.ReadCloser
	next   int64 // where body continues
}

// ShareContent prepares reading a shared file of size sealed bytes. Nothing is requested before the first Read.
func (c *Client) ShareContent(token string, size int64) *ShareContent {
	return &ShareContent{client: c, token: token, size: size}
}

// Read fills dst with the bytes from offset on. It continues on the open connection when it is at that place, and
// otherwise asks for the rest of the file from there. After a broken connection only the missing bytes are asked
// for. onGot may be nil; it is called with how much of dst has arrived.
func (s *ShareContent) Read(ctx context.Context, offset int64, dst []byte, onGot func(got int64)) error {
	got := 0
	return s.client.retry.Do(ctx, RetryAdvice, func(int) error {
		if from := offset + int64(got); s.body == nil || s.next != from {
			if err := s.open(ctx, from); err != nil {
				return err
			}
		}
		n, err := readFullProgress(s.body, dst[got:], func(read int) {
			if onGot != nil {
				onGot(int64(got + read))
			}
		})
		got += n
		s.next += int64(n)
		if err != nil {
			s.Close()
			return &transportError{err}
		}
		return nil
	})
}

// open asks for the file from start to its end.
func (s *ShareContent) open(ctx context.Context, start int64) error {
	s.Close()
	req, err := s.client.newRequest(ctx, http.MethodGet, sharePath(s.token)+"/content", nil, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	wantStatus := http.StatusOK
	if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
		wantStatus = http.StatusPartialContent
	}
	resp, err := s.client.send(req)
	if err != nil {
		return err
	}
	if err := checkShareAnswer(resp, wantStatus, start, s.size); err != nil {
		resp.Body.Close()
		return err
	}
	s.body, s.next = resp.Body, start
	return nil
}

func checkShareAnswer(resp *http.Response, wantStatus int, start, size int64) error {
	if resp.StatusCode != wantStatus {
		return fmt.Errorf("ulnivo: unexpected status %d for a shared file read from byte %d", resp.StatusCode, start)
	}
	if wantStatus == http.StatusPartialContent {
		if got, err := contentRangeStart(resp.Header.Get("Content-Range")); err != nil || int64(got) != start {
			return fmt.Errorf("ulnivo: unexpected Content-Range %q for a resume at %d", resp.Header.Get("Content-Range"), start)
		}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != size-start {
		return errors.New("ulnivo: the server sent a shared file of another size than it described")
	}
	return nil
}

// Close ends the open connection. Read opens a new one when it is called again.
func (s *ShareContent) Close() {
	if s.body != nil {
		_ = s.body.Close()
		s.body = nil
	}
}

func sharePath(token string) string { return "/public/shares/" + url.PathEscape(token) }
