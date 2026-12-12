package bridge

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

func (a *api) adminRole(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	got := []byte(HashSecret(strings.TrimPrefix(h, "Bearer ")))
	if a.ControlTokenHash != "" && subtle.ConstantTimeCompare(got, []byte(a.ControlTokenHash)) == 1 {
		return "control"
	}
	if a.StatsTokenHash != "" && subtle.ConstantTimeCompare(got, []byte(a.StatsTokenHash)) == 1 {
		return "stats"
	}
	return ""
}

func (a *api) adminGate(w http.ResponseWriter, r *http.Request, need string) bool {
	if a.StatsTokenHash == "" && a.ControlTokenHash == "" {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return false
	}
	role := a.adminRole(r)
	if role == "control" || (role == need && role != "") {
		return true
	}
	if !a.allow("admin-fail", 10, time.Minute) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "slow down"})
		return false
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	return false
}

func (a *api) adminState() map[string]any {
	st := a.store.Stats(time.Now())
	sending := "on"
	if a.tools.sendingDisabled() {
		sending = "off"
	}
	return map[string]any{"service": serverName, "synced": a.ready(), "sending": sending, "stats": st}
}

func (a *api) adminStats(w http.ResponseWriter, r *http.Request) {
	if a.adminGate(w, r, "stats") {
		writeJSON(w, 200, a.adminState())
	}
}

func (a *api) adminSending(w http.ResponseWriter, r *http.Request) {
	if !a.adminGate(w, r, "control") {
		return
	}
	var body struct {
		Enabled *bool  `json:"enabled"`
		Source  string `json:"source"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.Enabled == nil {
		writeJSON(w, 400, map[string]string{"error": `body must be {"enabled": true|false}`})
		return
	}
	source := sourceLabel(body.Source)
	if err := a.tools.setSending(*body.Enabled, source); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not change sending state"})
		return
	}
	a.store.Audit("sending_switch", map[string]any{"enabled": *body.Enabled, "source": source})
	writeJSON(w, 200, a.adminState())
}

var sourceLabelPattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

func sourceLabel(s string) string {
	if sourceLabelPattern.MatchString(s) {
		return s
	}
	return "admin"
}
