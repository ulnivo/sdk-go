package fakeserver

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
)

// Fault is injected into matching requests: an error answer, or a chunk body cut after CutAfter bytes.
type Fault struct {
	Status     int
	Code       string
	RetryAfter int
	CutAfter   int
	// AfterHandling runs the request first and then answers with the error, as a lost answer would look.
	AfterHandling bool
}

type rule struct {
	match func(*http.Request) bool
	fault Fault
	left  int
}

// Inject applies fault to the next times requests for which match is true.
func (s *Server) Inject(match func(*http.Request) bool, fault Fault, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules = append(s.rules, &rule{match: match, fault: fault, left: times})
}

func (s *Server) matchRule(r *http.Request) *Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rl := range s.rules {
		if rl.left > 0 && rl.match(r) {
			rl.left--
			f := rl.fault
			return &f
		}
	}
	return nil
}

// cutWriter aborts the connection after left body bytes, so the client sees a broken download.
type cutWriter struct {
	http.ResponseWriter
	left int
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if len(p) <= c.left {
		c.left -= len(p)
		return c.ResponseWriter.Write(p)
	}
	_, _ = c.ResponseWriter.Write(p[:c.left])
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	panic(http.ErrAbortHandler)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, detail string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	writeJSON(w, status, map[string]any{"title": http.StatusText(status), "status": status, "code": code, "detail": detail})
}

func readFull(r *http.Request, buf []byte) (int, error) { return io.ReadFull(r.Body, buf) }

func mustRandom(t testing.TB, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
