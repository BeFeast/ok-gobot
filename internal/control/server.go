// Package control implements a loopback-only WebSocket control server used by
// the TUI and other local consumers. It exposes the session-oriented websocket
// contract plus runtime events and approval actions.
//
// The server binds exclusively to 127.0.0.1 so it is never reachable from the
// network.  An optional token can be configured for additional authentication.
package control

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/gobwas/ws"

	artifactview "ok-gobot/internal/artifacts"
	runtimepkg "ok-gobot/internal/runtime"
	"ok-gobot/internal/storage"
)

// StateProvider is the interface the control server uses to interact with the
// rest of the application.  Implement it on the bot (or a thin adapter) and
// pass it to New.
type StateProvider interface {
	// GetStatus returns a generic status map (same shape as the HTTP /api/status).
	GetStatus() map[string]interface{}

	// RespondToApproval approves or rejects a pending approval by ID.
	RespondToApproval(id string, approved bool) error
}

// Config holds configuration for the control server.
type Config struct {
	// Enabled activates the server. Disabled by default.
	Enabled bool `mapstructure:"enabled"`

	// Port is the TCP port to listen on (default 8787).
	Port int `mapstructure:"port"`

	// WebUIPort allows a separate loopback origin for the web UI. Zero disables it.
	WebUIPort int `mapstructure:"web_ui_port"`

	// Token is required to start the server. Clients must supply it via the
	// Authorization: Bearer header or a supported WebSocket token transport.
	Token string `mapstructure:"token"`
}

// DefaultConfig returns a Config with sensible defaults.
// Control is disabled by default; enable explicitly in config.yaml.
func DefaultConfig() Config {
	return Config{
		Enabled:   false,
		Port:      8787,
		WebUIPort: 8788,
	}
}

// Server is the loopback WebSocket control server.
type Server struct {
	cfg        Config
	hub        *Hub
	state      StateProvider
	store      *storage.Store
	httpSrv    *http.Server
	runtimeHub *runtimepkg.Hub
	tuiMu      sync.Mutex
	tuiState   *tuiSessionStore
	roots      []string
}

// New creates a new Server.  Call Start to begin accepting connections.
func New(cfg Config, state StateProvider) *Server {
	hub := NewHub()
	return &Server{
		cfg:   cfg,
		hub:   hub,
		state: state,
		tuiState: &tuiSessionStore{
			byID: make(map[string]*tuiSessionState),
		},
	}
}

// SetStore attaches a storage.Store for job/artifact queries.
func (s *Server) SetStore(store *storage.Store) {
	s.store = store
}

// SetArtifactRoots configures local roots that artifact file previews may read from.
func (s *Server) SetArtifactRoots(roots []string) {
	s.roots = artifactview.ConfiguredRoots(roots)
}

func (s *Server) artifactRoots() []string {
	if len(s.roots) > 0 {
		return s.roots
	}
	return artifactview.DefaultRoots()
}

// Hub returns the event hub so callers can emit events from elsewhere in the
// application (e.g. bot callbacks, streaming AI responses).
func (s *Server) Hub() *Hub {
	return s.hub
}

// Start begins listening on 127.0.0.1:<port> and blocks until ctx is
// cancelled.
func (s *Server) Start(ctx context.Context) error {
	if s.cfg.Token == "" {
		return fmt.Errorf("control: token is required")
	}
	go s.hub.Run()
	s.initTUIRuntime(ctx)

	addr := fmt.Sprintf("127.0.0.1:%d", s.cfg.Port)
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handleWS)
	s.registerMissionRoutes(mux)

	s.httpSrv = &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("control: listen %s: %w", addr, err)
	}
	log.Printf("[control] WS server listening on ws://%s/ws", addr)

	// Stop the server when ctx is cancelled.
	go func() {
		<-ctx.Done()
		_ = s.httpSrv.Shutdown(context.Background())
	}()

	if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("control: serve: %w", err)
	}
	return nil
}

// extractBearerToken returns the token from an Authorization: Bearer <token>
// header, or an empty string if not present.
func extractBearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if len(auth) > 7 && auth[:7] == "Bearer " {
		return auth[7:]
	}
	return ""
}

// handleWS upgrades an HTTP connection to WebSocket and hands it to the hub.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r) {
		return
	}
	// Origin check: reject cross-origin WebSocket connections to prevent CSWSH.
	if !s.validateOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}

	conn, _, _, err := ws.UpgradeHTTP(r, w)
	if err != nil {
		log.Printf("[control] upgrade error: %v", err)
		return
	}

	s.hub.addClient(conn, s)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) bool {
	if r.Host != fmt.Sprintf("127.0.0.1:%d", s.cfg.Port) && r.Host != fmt.Sprintf("localhost:%d", s.cfg.Port) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return false
	}
	supplied := extractBearerToken(r)
	if supplied == "" && (r.URL.Path == "/ws" || strings.HasPrefix(r.URL.Path, "/api/mission/artifacts/")) {
		supplied = r.URL.Query().Get("token")
	}
	if s.cfg.Token != "" && secureTokenCompare(supplied, s.cfg.Token) {
		return true
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
	return false
}

// validateOrigin checks the Origin header to prevent cross-site WebSocket hijacking.
// Browser clients must use an explicit loopback HTTP origin on a configured port.
func (s *Server) validateOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser clients (CLI, TUI) don't send Origin
	}
	parsed, err := url.Parse(origin)
	if err == nil && parsed.Scheme == "http" && origin == "http://"+parsed.Host && parsed.User == nil &&
		(parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "localhost") {
		port, err := strconv.ParseUint(parsed.Port(), 10, 16)
		if err == nil && port != 0 && (int(port) == s.cfg.Port || int(port) == s.cfg.WebUIPort) {
			return true
		}
	}
	log.Printf("[control] rejected WebSocket connection from origin %q", origin)
	return false
}

// secureTokenCompare performs constant-time comparison to prevent timing attacks.
func secureTokenCompare(supplied, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(supplied), []byte(expected)) == 1
}
