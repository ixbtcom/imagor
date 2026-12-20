package purge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cshum/imagor"
	"go.uber.org/zap"
)

// MaxBodyBytes limits POST /purge JSON payloads to 64 KiB.
const MaxBodyBytes = 64 << 10

// Option configures a purge Server.
type Option func(s *Server)

// WithAddr sets the listen address for the internal purge HTTP server.
func WithAddr(addr string) Option {
	return func(s *Server) {
		s.Addr = addr
	}
}

// WithToken sets the required Bearer token for authenticating purge requests.
func WithToken(token string) Option {
	return func(s *Server) {
		s.Token = token
	}
}

// WithMaxItems sets the maximum number of listed/processed result items per request.
func WithMaxItems(maxItems int) Option {
	return func(s *Server) {
		if maxItems > 0 {
			s.MaxItems = maxItems
		}
	}
}

// WithLogger sets the logger for the purge server.
func WithLogger(logger *zap.Logger) Option {
	return func(s *Server) {
		if logger != nil {
			s.Logger = logger
		}
	}
}

// Server is an optional internal HTTP server exposing POST /purge.
type Server struct {
	http.Server

	App      *imagor.Imagor
	Token    string
	MaxItems int
	Logger   *zap.Logger

	mu        sync.Mutex
	boundAddr string
}

// New creates a new purge HTTP Server for app.
func New(app *imagor.Imagor, options ...Option) *Server {
	s := &Server{
		App:      app,
		MaxItems: DefaultMaxItems,
		Logger:   zap.NewNop(),
	}
	s.ReadHeaderTimeout = 10 * time.Second
	s.IdleTimeout = 60 * time.Second

	for _, option := range options {
		option(s)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/purge", s.handlePurge)
	s.Handler = mux
	return s
}

// BoundAddr returns the actual listen address after Startup has bound a listener.
func (s *Server) BoundAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.boundAddr != "" {
		return s.boundAddr
	}
	return s.Addr
}

// Startup validates configuration, binds the TCP listener, and starts serving.
func (s *Server) Startup(_ context.Context) error {
	if strings.TrimSpace(s.Token) == "" {
		return errors.New("purge: token is required when purge server is enabled")
	}
	if strings.TrimSpace(s.Addr) == "" {
		return errors.New("purge: bind address is required")
	}
	ln, err := net.Listen("tcp", s.Addr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.boundAddr = ln.Addr().String()
	s.mu.Unlock()

	go func() {
		if err := s.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.Logger.Fatal("purge listen", zap.Error(err))
		}
	}()
	s.Logger.Info("purge listen", zap.String("addr", ln.Addr().String()))
	return nil
}

// Shutdown gracefully stops the purge HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.Server.Shutdown(ctx)
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	if !s.authorize(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeJSONError(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	dec := json.NewDecoder(r.Body)

	var req Request
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	resp, err := Execute(r.Context(), s.App, req, s.MaxItems)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) authorize(r *http.Request) bool {
	if s.Token == "" {
		return false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	token := auth[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.Token)) == 1
}

type errorResponse struct {
	Message string `json:"message"`
	Status  int    `json:"status"`
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorResponse{
		Message: msg,
		Status:  status,
	})
}
