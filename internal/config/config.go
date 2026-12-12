package config

import (
	"errors"
	"os"
	"strings"
)

// Runtime contains the local paths and networks shared by all commands that open Beeper.
type Runtime struct {
	StateDir string
	CredsDir string
	Networks []string
}

// Server is the configuration required only by the HTTP service.
type Server struct {
	Runtime
	Base          string
	Bind          string
	RedirectHosts []string
	OwnerKeyHash  string
	StatsHash     string
	ControlHash   string
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func list(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func networks() []string {
	value := strings.ToLower(env("NETWORKS", "whatsapp,linkedin"))
	if strings.TrimSpace(value) == "*" {
		return nil // The bridge treats nil as all classified networks.
	}
	return append([]string{}, list(value)...)
}

func LoadRuntime() Runtime {
	return Runtime{
		StateDir: env("STATE_DIRECTORY", "/var/lib/beeper-mcp"),
		CredsDir: env("CREDENTIALS_DIRECTORY", "/etc/beeper-mcp"),
		Networks: networks(),
	}
}

func LoadServer() (*Server, error) {
	c := &Server{
		Runtime:       LoadRuntime(),
		Base:          strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/"),
		Bind:          env("BIND", "127.0.0.1:8788"),
		RedirectHosts: list(env("OAUTH_REDIRECT_HOSTS", "chatgpt.com,chat.openai.com")),
		OwnerKeyHash:  os.Getenv("OWNER_KEY_SHA256"),
		StatsHash:     os.Getenv("STATS_TOKEN_SHA256"),
		ControlHash:   os.Getenv("CONTROL_TOKEN_SHA256"),
	}
	if !strings.HasPrefix(c.Base, "https://") {
		return nil, errors.New("PUBLIC_BASE_URL must be an https URL")
	}
	if len(c.OwnerKeyHash) != 43 {
		return nil, errors.New("OWNER_KEY_SHA256 must be set (beeper-mcp hash-owner-key)")
	}
	for _, h := range []string{c.StatsHash, c.ControlHash} {
		if h != "" && len(h) != 43 {
			return nil, errors.New("STATS_TOKEN_SHA256 and CONTROL_TOKEN_SHA256 must be hash-owner-key output")
		}
	}
	return c, nil
}
