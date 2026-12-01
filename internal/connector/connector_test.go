package connector

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// logBuffer collects log lines written from several goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuffer) wantLine(t *testing.T, parts ...string) {
	t.Helper()
	for _, line := range strings.Split(l.String(), "\n") {
		ok := line != ""
		for _, p := range parts {
			ok = ok && strings.Contains(line, p)
		}
		if ok {
			return
		}
	}
	t.Errorf("no log line with %q in:\n%s", parts, l.String())
}

// queued is one call to the fake queue.
type queued struct{ destination, text string }

// fakeQueue knows the destinations alertas and ivan and hands out ids in
// order. err, if set, is what it returns for a known destination.
type fakeQueue struct {
	mu    sync.Mutex
	calls []queued
	err   error
}

func (f *fakeQueue) queue(_ context.Context, destination, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if destination != "alertas" && destination != "ivan" {
		return "", ErrUnknownDestination
	}
	if f.err != nil {
		return "", f.err
	}
	f.calls = append(f.calls, queued{destination, text})
	return "3EB0OWN" + string(rune('0'+len(f.calls))), nil
}

func (f *fakeQueue) all() []queued {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]queued(nil), f.calls...)
}

func newTestServer(q Queue) (*Server, *logBuffer) {
	log := &logBuffer{}
	return New("127.0.0.1:0", q, slog.New(slog.NewTextHandler(log, nil))), log
}

// do sends one request to the connector's handler.
func do(s *Server, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestASendIsQueued(t *testing.T) {
	q := &fakeQueue{}
	s, log := newTestServer(q.queue)
	rec := do(s, http.MethodPost, "/send/alertas", "  🔴 CAÍDO · Bricka\n")

	if rec.Code != http.StatusAccepted || rec.Body.String() != "3EB0OWN1\n" {
		t.Errorf("response = %d %q, want 202 with the id", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	// The spaces around the text go; the rest stays as it came.
	if calls := q.all(); len(calls) != 1 || calls[0] != (queued{"alertas", "🔴 CAÍDO · Bricka"}) {
		t.Errorf("queued %v", calls)
	}
	log.wantLine(t, "msg=request", "component=connector", "outcome=queued", "id=3EB0OWN1", "destination=alertas", "bytes=21")
	if strings.Contains(log.String(), "CAÍDO") {
		t.Errorf("the log shows the text:\n%s", log)
	}
}

// Every invalid request gets a 4xx, is logged with its reason and saves
// nothing.
func TestInvalidRequestsSaveNothing(t *testing.T) {
	tests := []struct {
		name, method, path, body string
		code                     int
		reason                   string
	}{
		{"unknown destination", http.MethodPost, "/send/otro", "hola", http.StatusBadRequest, "reason=unknown_destination destination=otro"},
		{"empty text", http.MethodPost, "/send/alertas", "", http.StatusBadRequest, "reason=empty destination=alertas"},
		{"only spaces", http.MethodPost, "/send/alertas", " \n\t ", http.StatusBadRequest, "reason=empty"},
		{"not UTF-8", http.MethodPost, "/send/alertas", "ca\xedda", http.StatusBadRequest, "reason=not_utf8"},
		{"too long", http.MethodPost, "/send/alertas", strings.Repeat("a", MaxText+1), http.StatusBadRequest, "reason=too_long destination=alertas max_bytes=4096"},
		{"another method", http.MethodGet, "/send/alertas", "", http.StatusMethodNotAllowed, "reason=method destination=alertas method=GET"},
		{"no destination", http.MethodPost, "/send/", "hola", http.StatusNotFound, "reason=unknown_path path=/send/"},
		{"another path", http.MethodPost, "/alertas", "hola", http.StatusNotFound, "reason=unknown_path path=/alertas"},
		{"deeper path", http.MethodPost, "/send/alertas/x", "hola", http.StatusNotFound, "reason=unknown_path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue{}
			s, log := newTestServer(q.queue)
			rec := do(s, tt.method, tt.path, tt.body)
			if rec.Code != tt.code {
				t.Errorf("code = %d, want %d", rec.Code, tt.code)
			}
			if calls := q.all(); len(calls) != 0 {
				t.Errorf("queued %v, want nothing", calls)
			}
			log.wantLine(t, "outcome=invalid", tt.reason)
		})
	}
}

func TestAnotherMethodSaysWhichIsAllowed(t *testing.T) {
	s, _ := newTestServer((&fakeQueue{}).queue)
	if rec := do(s, http.MethodPut, "/send/alertas", "x"); rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("Allow = %q, want POST", rec.Header().Get("Allow"))
	}
}

// A text of exactly MaxText bytes is accepted.
func TestTextAtTheLimit(t *testing.T) {
	q := &fakeQueue{}
	s, _ := newTestServer(q.queue)
	if rec := do(s, http.MethodPost, "/send/ivan", strings.Repeat("a", MaxText)); rec.Code != http.StatusAccepted {
		t.Errorf("code = %d, want 202", rec.Code)
	}
}

// When the state database fails, the request gets a 503 and can be asked
// for again: nothing was saved.
func TestAStateFailureIsUnavailable(t *testing.T) {
	q := &fakeQueue{err: errors.New("database is locked")}
	s, log := newTestServer(q.queue)
	if rec := do(s, http.MethodPost, "/send/alertas", "hola"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("code = %d, want 503", rec.Code)
	}
	log.wantLine(t, "outcome=state_error", "destination=alertas", "database is locked")
}

// Through a real listener on loopback: a request is answered, and after
// Shutdown the connection is refused.
func TestServeAndShutdown(t *testing.T) {
	q := &fakeQueue{}
	s, log := newTestServer(q.queue)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	url := "http://" + s.Addr().String() + "/send/alertas"
	log.wantLine(t, "msg=listening", "component=connector", "listen="+s.Addr().String())

	resp, err := http.Post(url, "text/plain", strings.NewReader("hola"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || string(body) != "3EB0OWN1\n" {
		t.Errorf("response = %d %q", resp.StatusCode, body)
	}

	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	log.wantLine(t, "msg=stopped", "component=connector")
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	if _, err := client.Post(url, "text/plain", strings.NewReader("hola")); err == nil {
		t.Error("a request after Shutdown got an answer")
	}
}

// Shutdown waits for a request that is being saved: it is answered.
func TestShutdownWaitsForARequestInProgress(t *testing.T) {
	saving, release := make(chan struct{}), make(chan struct{})
	s, _ := newTestServer(func(ctx context.Context, destination, text string) (string, error) {
		close(saving)
		<-release
		return "3EB0OWN1", nil
	})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	answered := make(chan int, 1)
	go func() {
		resp, err := http.Post("http://"+s.Addr().String()+"/send/alertas", "text/plain", strings.NewReader("hola"))
		if err != nil {
			answered <- 0
			return
		}
		resp.Body.Close()
		answered <- resp.StatusCode
	}()
	<-saving

	stopped := make(chan error, 1)
	go func() { stopped <- s.Shutdown(context.Background()) }()
	select {
	case <-stopped:
		t.Fatal("Shutdown returned while a request was being saved")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if code := <-answered; code != http.StatusAccepted {
		t.Errorf("the request in progress got %d, want 202", code)
	}
	if err := <-stopped; err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// With the port taken, Start fails: the bot does not start with a
// connector that is not listening.
func TestStartFailsWhenThePortIsTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	s := New(taken.Addr().String(), (&fakeQueue{}).queue, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := s.Start(); err == nil {
		s.Shutdown(context.Background())
		t.Fatal("Start succeeded on a port that is taken")
	}
}

// Shutdown without Start does nothing.
func TestShutdownWithoutStart(t *testing.T) {
	s, _ := newTestServer((&fakeQueue{}).queue)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown without Start: %v", err)
	}
}
