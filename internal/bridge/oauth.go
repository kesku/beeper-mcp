package bridge

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	registerPath   = "/register"
	authorizePath  = "/authorize"
	tokenPath      = "/token"
	oauthScope     = "beeper"
	accessTokenTTL = time.Hour
)

func randToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (a *api) unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+a.Base+`/.well-known/oauth-protected-resource", scope="`+oauthScope+`"`)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

func (a *api) authed(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	return strings.HasPrefix(h, "Bearer ") && a.store.ValidAccess(strings.TrimPrefix(h, "Bearer "))
}

func (a *api) redirectAllowed(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || p.User != nil || p.Fragment != "" {
		return false
	}
	for _, h := range a.RedirectHosts {
		if p.Hostname() == h {
			return true
		}
	}
	return false
}

func (a *api) register(w http.ResponseWriter, r *http.Request) {
	if !a.allow("register", 10, time.Hour) {
		writeJSON(w, 429, map[string]string{"error": "rate_limited"})
		return
	}
	var req struct {
		RedirectURIs []string `json:"redirect_uris"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 5 {
		writeJSON(w, 400, map[string]string{"error": "invalid_redirect_uri"})
		return
	}
	for _, u := range req.RedirectURIs {
		if !a.redirectAllowed(u) {
			writeJSON(w, 400, map[string]string{"error": "invalid_redirect_uri"})
			return
		}
	}
	id := randToken()[:32]
	if a.store.AddClient(id, req.RedirectURIs) != nil {
		writeJSON(w, 500, map[string]string{"error": "server_error"})
		return
	}
	writeJSON(w, 201, map[string]any{"client_id": id, "redirect_uris": req.RedirectURIs, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
}

var challengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (a *api) checkAuthParams(p url.Values) error {
	redirects := a.store.ClientRedirects(p.Get("client_id"))
	ok := false
	for _, u := range redirects {
		if u == p.Get("redirect_uri") {
			ok = true
		}
	}
	switch {
	case !ok:
		return errors.New("unknown client or redirect")
	case p.Get("response_type") != "code" || p.Get("code_challenge_method") != "S256" || !challengeRe.MatchString(p.Get("code_challenge")):
		return errors.New("authorization code with S256 PKCE is required")
	case p.Get("resource") != "" && p.Get("resource") != a.Base+mcpPath:
		return errors.New("wrong resource")
	case p.Get("scope") != "" && p.Get("scope") != oauthScope:
		return errors.New("wrong scope")
	}
	return nil
}

const pageStyle = `<style>body{font:15px system-ui,sans-serif;background:#111;color:#ddd;max-width:420px;margin:48px auto;padding:0 16px}h1{font-size:18px}input,button{font:inherit;padding:8px;width:100%;box-sizing:border-box;margin:8px 0;background:#1b1b1b;color:#ddd;border:1px solid #333;border-radius:4px}button{background:#14706a;border:0;color:#fff}p{color:#999}</style>`

func (a *api) authorizeForm(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query()
	if err := a.checkAuthParams(p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var fields strings.Builder
	for _, k := range []string{"client_id", "redirect_uri", "response_type", "code_challenge", "code_challenge_method", "state", "resource", "scope"} {
		fields.WriteString(`<input type="hidden" name="` + k + `" value="` + html.EscapeString(p.Get(k)) + `">`)
	}
	ru, _ := url.Parse(p.Get("redirect_uri"))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://"+ru.Hostname()+"; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html><meta name="viewport" content="width=device-width"><title>Connect Beeper</title>`+pageStyle+
		`<h1>Connect Beeper chats</h1><p>Grants `+html.EscapeString(ru.Hostname())+` read access to your chats on enabled Beeper networks and the ability to send drafts you approve.</p>`+
		`<form method="post" action="`+authorizePath+`">`+fields.String()+`<input type="password" name="owner_key" placeholder="Owner key" required autocomplete="off" autofocus><button>Connect</button></form>`)
}

func (a *api) authorizeSubmit(w http.ResponseWriter, r *http.Request) {
	if !a.allow("authorize", 10, 15*time.Minute) {
		http.Error(w, "too many attempts, try again later", 429)
		return
	}
	if r.ParseForm() != nil {
		http.Error(w, "bad request", 400)
		return
	}
	p := r.PostForm
	if err := a.checkAuthParams(p); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	got := HashSecret(p.Get("owner_key"))
	if subtle.ConstantTimeCompare([]byte(got), []byte(a.OwnerKeyHash)) != 1 {
		a.store.Audit("oauth_denied", map[string]any{"client": p.Get("client_id")})
		http.Error(w, "owner key is wrong", 403)
		return
	}
	code := randToken()
	if a.store.AddCode(code, p.Get("client_id"), p.Get("redirect_uri"), p.Get("code_challenge"), 2*time.Minute) != nil {
		http.Error(w, "server error", 500)
		return
	}
	a.store.Audit("oauth_authorized", map[string]any{"client": p.Get("client_id")})
	q := url.Values{"code": {code}, "iss": {a.Base}}
	if s := p.Get("state"); s != "" {
		q.Set("state", s)
	}
	sep := "?"
	if strings.Contains(p.Get("redirect_uri"), "?") {
		sep = "&"
	}
	http.Redirect(w, r, p.Get("redirect_uri")+sep+q.Encode(), http.StatusSeeOther)
}

func (a *api) token(w http.ResponseWriter, r *http.Request) {
	if !a.allow("token", 60, time.Minute) || r.ParseForm() != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid_request"})
		return
	}
	p := r.PostForm
	bad := func() { writeJSON(w, 400, map[string]string{"error": "invalid_grant"}) }
	if res := p.Get("resource"); res != "" && res != a.Base+mcpPath {
		bad()
		return
	}
	client := p.Get("client_id")
	switch p.Get("grant_type") {
	case "authorization_code":
		c, redirect, challenge, ok := a.store.TakeCode(p.Get("code"))
		calc := HashSecret(p.Get("code_verifier"))
		if !ok || c != client || redirect != p.Get("redirect_uri") || subtle.ConstantTimeCompare([]byte(calc), []byte(challenge)) != 1 {
			bad()
			return
		}
	case "refresh_token":
		if !a.store.TakeRefresh(p.Get("refresh_token"), client) {
			bad()
			return
		}
	default:
		writeJSON(w, 400, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	access, refresh := randToken(), randToken()
	if a.store.AddToken(access, client, "access", accessTokenTTL) != nil || a.store.AddToken(refresh, client, "refresh", 30*24*time.Hour) != nil {
		writeJSON(w, 500, map[string]string{"error": "server_error"})
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": int(accessTokenTTL / time.Second), "scope": oauthScope})
}
