package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

const (
	defaultBackbone    = "effnet"
	defaultCron        = "0 3 * * *"
	playlistScheduleID = "nomarr-playlist-gen"
)

// pluginConfig is the validated plugin configuration. The API key and the
// Cloudflare Access secret are never logged.
type pluginConfig struct {
	BaseURL        string // no trailing slash
	APIKey         string
	Backbone       string
	CFClientID     string
	CFClientSecret string
}

// userConfig is one entry of the "users" config array.
type userConfig struct {
	Username          string   `json:"username"`
	EnabledTypes      []string `json:"enabled_types,omitempty"`
	MaxSongs          *int     `json:"max_songs,omitempty"`
	MinSongs          *int     `json:"min_songs,omitempty"`
	MaxGenrePlaylists *int     `json:"max_genre_playlists,omitempty"`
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

// parseConfig validates the connection settings.
func parseConfig(src configSource) (pluginConfig, error) {
	cfg := pluginConfig{
		APIKey:         get(src, "nomarr_api_key"),
		Backbone:       get(src, "backbone_id"),
		CFClientID:     get(src, "cf_access_client_id"),
		CFClientSecret: get(src, "cf_access_client_secret"),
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
	cfg.BaseURL = strings.TrimRight(u.String(), "/")
	if cfg.APIKey == "" {
		return cfg, errors.New("nomarr_api_key is not configured")
	}
	if (cfg.CFClientID == "") != (cfg.CFClientSecret == "") {
		return cfg, errors.New("cf_access_client_id and cf_access_client_secret must be set together")
	}
	if cfg.Backbone == "" {
		cfg.Backbone = defaultBackbone
	}
	return cfg, nil
}

// configFunc reads plugin config; tests swap it.
var configFunc configSource = getConfig

func loadConfig() (pluginConfig, error) { return parseConfig(configFunc) }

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
		if u.Username == "" || seen[u.Username] {
			continue
		}
		seen[u.Username] = true
		out = append(out, u)
	}
	return out, nil
}
