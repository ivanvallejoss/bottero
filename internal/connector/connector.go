// Package connector is the HTTP connector: the way another program on the
// machine asks bottero to send a message on its own initiative, such as an
// alert of the monitoring panel. It is off unless the configuration has its
// section, and it listens only on a loopback address: the configuration
// rejects any other.
//
// A request is POST /send/<destination>, with the text as the body, in plain
// text. The connector answers as soon as the request is on disk:
//
//   - 202 Accepted, with the id of the send in the body: it was saved and
//     will be tried. Whether it went out shows in the log, with that id.
//   - 400 Bad Request: an unknown destination, or a text that is empty,
//     not UTF-8 or longer than MaxText. Nothing is saved.
//   - 404 Not Found or 405 Method Not Allowed: another path, or another
//     method than POST. Nothing is saved.
//   - 503 Service Unavailable: the state database failed. Nothing is saved,
//     so asking again does not repeat the send.
//
// When the process is down, the connection is refused. Every request is
// logged, with what it got.
//
// The connector knows nothing of WhatsApp or of the configuration's format:
// it gets a function that resolves the destination and queues the send.
package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxText is the longest text a request may bring, in bytes, counting the
// spaces around it. An alert is a few lines.
const MaxText = 4 << 10

// Limits of the HTTP server. Reading a request is bounded so that a client
// that opens a connection and sends nothing does not hold it.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 10 * time.Second
	idleTimeout       = time.Minute
	maxHeaderBytes    = 8 << 10
)

// ErrUnknownDestination is what Queue returns for a destination that is
// not in the configuration. The request is invalid.
var ErrUnknownDestination = errors.New("unknown destination")

// Queue saves a send of text to the destination named destination and
// returns its id. It returns ErrUnknownDestination for a name the
// configuration does not have; any other error means it could not save it.
type Queue func(ctx context.Context, destination, text string) (id string, err error)

// Server is the connector.
type Server struct {
	addr  string
	queue Queue
	log   *slog.Logger
	srv   *http.Server
	ln    net.Listener
	done  chan struct{}
}

// New returns a connector that will listen on addr and queue each valid
// request with queue.
func New(addr string, queue Queue, logger *slog.Logger) *Server {
	s := &Server{
		addr:  addr,
		queue: queue,
		log:   logger.With("component", "connector"),
		done:  make(chan struct{}),
	}
	s.srv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	return s
}

// Handler is the connector's handler: POST /send/<destination>, and 404 for
// every other path.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/send/{destination}", s.send)
	mux.HandleFunc("/", s.notFound)
	return mux
}

// Start listens on the connector's address and serves in the background. It
// fails if it cannot listen, for example because another program has the
// port: a connector that is configured is either listening or the bot does
// not start.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("connector: listen on %s: %w", s.addr, err)
	}
	s.ln = ln
	go func() {
		defer close(s.done)
		if err := s.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("serve", "err", err)
		}
	}()
	s.log.Info("listening", "listen", ln.Addr().String())
	return nil
}

// Addr is the address the connector listens on, once started.
func (s *Server) Addr() net.Addr {
	return s.ln.Addr()
}

// Shutdown stops accepting requests and waits for those in progress, so a
// request being saved is answered, until ctx ends.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	if s.ln != nil {
		<-s.done
	}
	if err != nil {
		return fmt.Errorf("connector: shutdown: %w", err)
	}
	s.log.Info("stopped")
	return nil
}

// send handles one request for a send.
func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	destination := r.PathValue("destination")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.reject(w, http.StatusMethodNotAllowed, "method", destination, "method", r.Method)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxText+1))
	if err != nil {
		s.reject(w, http.StatusBadRequest, "unreadable", destination, "err", err)
		return
	}
	if len(body) > MaxText {
		s.reject(w, http.StatusBadRequest, "too_long", destination, "max_bytes", MaxText)
		return
	}
	if !utf8.Valid(body) {
		s.reject(w, http.StatusBadRequest, "not_utf8", destination)
		return
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		s.reject(w, http.StatusBadRequest, "empty", destination)
		return
	}

	id, err := s.queue(r.Context(), destination, text)
	if errors.Is(err, ErrUnknownDestination) {
		s.reject(w, http.StatusBadRequest, "unknown_destination", destination)
		return
	}
	if err != nil {
		s.log.Error("request", "outcome", "state_error", "destination", destination, "err", err)
		http.Error(w, "the state database failed; nothing was saved", http.StatusServiceUnavailable)
		return
	}
	s.log.Info("request", "outcome", "queued", "id", id, "destination", destination, "bytes", len(text),
		"took", time.Since(start).Round(time.Microsecond))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintln(w, id)
}

// notFound answers every path other than /send/<destination>.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.reject(w, http.StatusNotFound, "unknown_path", "", "path", r.URL.Path)
}

// reject answers an invalid request with code and logs why. Nothing was
// saved.
func (s *Server) reject(w http.ResponseWriter, code int, reason, destination string, attrs ...any) {
	line := []any{"outcome", "invalid", "reason", reason}
	if destination != "" {
		line = append(line, "destination", destination)
	}
	s.log.Warn("request", append(line, attrs...)...)
	http.Error(w, strings.ReplaceAll(reason, "_", " "), code)
}
