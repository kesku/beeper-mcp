package bridge

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

const (
	serverName    = "beeper-mcp"
	serverVersion = "0.2.0"
	mcpPath       = "/mcp"
)

type HTTPConfig struct {
	Base         string
	OwnerKeyHash string
	// Optional admin tokens (hashes). Stats is read-only counts for the
	// dashboard; control may also switch sending on or off. Empty disables.
	StatsTokenHash   string
	ControlTokenHash string
	RedirectHosts    []string
}

type api struct {
	HTTPConfig
	store *Store
	tools *Tools
	ready func() bool

	rlMu sync.Mutex
	rl   map[string][]time.Time
}

func (a *api) allow(key string, n int, window time.Duration) bool {
	a.rlMu.Lock()
	defer a.rlMu.Unlock()
	if a.rl == nil {
		a.rl = map[string][]time.Time{}
	}
	now := time.Now()
	kept := a.rl[key][:0]
	for _, t := range a.rl[key] {
		if now.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= n {
		a.rl[key] = kept
		return false
	}
	a.rl[key] = append(kept, now)
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func Handler(cfg HTTPConfig, tools *Tools, ready func() bool) http.Handler {
	a := &api{HTTPConfig: cfg, store: tools.Store, tools: tools, ready: ready}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"service": serverName, "version": serverVersion, "synced": a.ready()})
	})
	prm := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"resource": a.Base + mcpPath, "authorization_servers": []string{a.Base}, "scopes_supported": []string{oauthScope}})
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", prm)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource"+mcpPath, prm)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"issuer": a.Base, "authorization_endpoint": a.Base + authorizePath, "token_endpoint": a.Base + tokenPath,
			"registration_endpoint": a.Base + registerPath, "response_types_supported": []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"},
			"scopes_supported": []string{oauthScope}, "authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("POST "+registerPath, a.register)
	mux.HandleFunc("GET "+authorizePath, a.authorizeForm)
	mux.HandleFunc("POST "+authorizePath, a.authorizeSubmit)
	mux.HandleFunc("POST "+tokenPath, a.token)
	mux.HandleFunc("GET "+mcpPath, func(w http.ResponseWriter, r *http.Request) {
		if !a.authed(r) {
			a.unauthorized(w)
			return
		}
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
	})
	mux.HandleFunc("POST "+mcpPath, a.mcp)
	mux.HandleFunc("GET /admin/stats", a.adminStats)
	mux.HandleFunc("POST /admin/sending", a.adminSending)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]string{"error": "not found"})
	})
	return http.MaxBytesHandler(mux, 64<<10)
}
