package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

const (
	defaultBackbone    = "effnet"
	defaultCron        = "0 3 * * *"
	playlistScheduleID = "nomarr-playlist-gen"
)

// pluginConfig is the validated plugin configuration plus the credentials from
// enrolment. Navidrome shows plugin settings to every admin, so the settings
// hold no secret: APIKey and the CF fields come from the plugin's KV store
// (see enrol.go) and are never logged.
type pluginConfig struct {
	BaseURL        string // no trailing slash
	EnrolmentCode  string // one-time code from Nomarr; spent on first use
	Backbone       string
	APIKey         string // the client credential issued at enrolment
	CFClientID     string
	CFClientSecret string
}

// userConfig is one entry of the "users" config array.
type userConfig struct {
	Username          string   `json:"username"`
	EnabledTypes      []string `json:"enabled_types"` // nil = all types, empty = none (no omitempty: the job queue must keep "none")
	MaxSongs          *int     `json:"max_songs,omitempty"`
	MinSongs          *int     `json:"min_songs,omitempty"`
	MaxGenrePlaylists *int     `json:"max_genre_playlists,omitempty"`
	Moods             []string `json:"moods"`              // nil = all moods, empty = none
	Seasonal          string   `json:"seasonal,omitempty"` // in_season (default), always or off (seasonal.go)
}

// configSource reads one config value. pdk.GetConfig in production; a map in tests.
type configSource func(key string) (string, bool)

func getConfig(key string) (value string, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			value, ok = "", false
		}
	}()
	return pdk.GetConfig(key)
}

func logf(level pdk.LogLevel, format string, args ...any) {
	defer func() { _ = recover() }()
	pdk.Log(level, "nomarr: "+fmt.Sprintf(format, args...))
}

func get(src configSource, key string) string {
	v, ok := src(key)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

// parseConfig validates the connection settings (no credentials yet).
func parseConfig(src configSource) (pluginConfig, error) {
	cfg := pluginConfig{
		EnrolmentCode: get(src, "enrolment_code"),
		Backbone:      get(src, "backbone_id"),
	}
	raw := get(src, "nomarr_url")
	if raw == "" {
		return cfg, errors.New("nomarr_url is not configured")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return cfg, fmt.Errorf("nomarr_url %q must be an absolute http(s) URL", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return cfg, errors.New("nomarr_url must not carry credentials, a query or a fragment")
	}
	if u.Scheme == "http" && !isLocalHost(u.Hostname()) {
		return cfg, fmt.Errorf("nomarr_url %q: plain http is only for a Nomarr on the local network; use https", raw)
	}
	cfg.BaseURL = strings.TrimRight(u.String(), "/")
	if cfg.Backbone == "" {
		cfg.Backbone = defaultBackbone
	}
	return cfg, nil
}

// isLocalHost reports whether host is on the local network: a single-label
// name (a Docker service such as "nomarr"), a local-only domain, or a private
// or loopback IP. The credential crosses anything else only over https.
func isLocalHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if !strings.Contains(h, ".") {
		return true
	}
	for _, s := range []string{".local", ".lan", ".home.arpa", ".internal", ".localhost"} {
		if strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

// configFunc reads plugin config; tests swap it.
var configFunc configSource = getConfig

// loadConfig reads the settings and attaches the enrolled credentials,
// enrolling first when a new code has been entered.
func loadConfig() (pluginConfig, error) {
	cfg, err := parseConfig(configFunc)
	if err != nil {
		return cfg, err
	}
	return withCredentials(cfg)
}

// parseUsers reads the "users" array, dropping blank and duplicate usernames.
func parseUsers(raw string) ([]userConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var users []userConfig
	if err := json.Unmarshal([]byte(raw), &users); err != nil {
		return nil, fmt.Errorf("users config is not valid JSON: %w", err)
	}
	seen := make(map[string]bool, len(users))
	out := users[:0]
	for _, u := range users {
		u.Username = strings.TrimSpace(u.Username)
		// Navidrome usernames are case-insensitive.
		if u.Username == "" || seen[strings.ToLower(u.Username)] {
			continue
		}
		seen[strings.ToLower(u.Username)] = true
		out = append(out, u)
	}
	return out, nil
}
