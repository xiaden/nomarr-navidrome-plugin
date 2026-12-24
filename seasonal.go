package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// Seasonal mixes (Nomarr issue #241): each user gets a season's mix ("Your
// Christmas Mix") only inside the season's window, from the songs a person
// marked in Nomarr for it. Nomarr lists the seasons (Christmas, Halloween,
// Valentine's and others; several can be in season at once) and which are
// "kept out": their songs stay out of the everyday mixes. Nomarr holds the windows (Settings › Season dates) and
// reports them on GET /api/v1/navidrome/seasons; the plugin asks once per run,
// writes the mixes of the seasons in their window and deletes the rest.
//
// Each user's `seasonal` setting picks how:
//
//	in_season (default) mixes only in their window; seasonal songs never in everyday mixes
//	always              mixes all year; seasonal songs allowed in everyday mixes
//	off                 no seasonal mixes; seasonal songs never in everyday mixes

const (
	seasonalInSeason = "in_season"
	seasonalAlways   = "always"
	seasonalOff      = "off"

	seasonsTimeout       = 15 * time.Second
	seasonalMixKeyPrefix = "seasonal-mixes/"
)

// seasonalMode is the user's setting; unset or unknown means in_season.
func seasonalMode(u userConfig) string {
	switch m := strings.ToLower(strings.TrimSpace(u.Seasonal)); m {
	case "", seasonalInSeason:
		return seasonalInSeason
	case seasonalAlways, seasonalOff:
		return m
	default:
		logf(pdk.LogWarn, "user %s: unknown seasonal setting %q; using in_season", u.Username, u.Seasonal)
		return seasonalInSeason
	}
}

// seasonalSongs is what everyday mixes send as seasonal_songs. Empty leaves
// it out of the request, and Nomarr's default ("exclude") applies.
func seasonalSongs(u userConfig) string {
	if seasonalMode(u) == seasonalAlways {
		return "include"
	}
	return ""
}

type season struct {
	Season   string `json:"season"`
	Label    string `json:"label"`
	InSeason bool   `json:"in_season"`
	Songs    int    `json:"songs"`
}

type seasonsResponse struct {
	Seasons []season `json:"seasons"`
}

// seasonsJob writes the user's seasonal mixes that are wanted now (one
// generate job each) and deletes the ones that are not.
func seasonsJob(cfg pluginConfig, j job) (string, error) {
	var resp seasonsResponse
	if err := getJSON(cfg, "/api/v1/navidrome/seasons", &resp, seasonsTimeout); err != nil {
		return "", err
	}
	mode := seasonalMode(j.User)
	var drop []string
	queued := 0
	for _, s := range resp.Seasons {
		want := mode == seasonalAlways || (mode == seasonalInSeason && s.InSeason)
		if !want {
			drop = append(drop, s.Season)
			continue
		}
		if len(j.Plays) == 0 || s.Songs == 0 {
			// No taste to rank by, or no songs confirmed for the season yet:
			// nothing to ask Nomarr for. A mix already written stays.
			continue
		}
		if err := enqueue(job{Kind: "generate", User: j.User, Type: "seasonal", Season: s.Season, Plays: j.Plays}); err != nil {
			return "", err
		}
		queued++
	}
	if err := dropSeasonalMixes(j.User.Username, drop); err != nil {
		return "", err
	}
	return fmt.Sprintf("queued %d seasonal, dropped %d", queued, len(drop)), nil
}

// seasonalMixes is the user's record of the seasonal mixes the plugin wrote:
// season to playlist base name.
func seasonalMixes(username string) (map[string]string, error) {
	raw, ok, err := kvGet(seasonalMixKeyPrefix + username)
	if err != nil {
		return nil, fmt.Errorf("reading recorded seasonal mixes: %w", err)
	}
	rec := map[string]string{}
	if ok {
		_ = json.Unmarshal(raw, &rec)
	}
	return rec, nil
}

// recordSeasonalMix notes the base name a season's mix is written under, so
// it can be deleted when the season ends.
func recordSeasonalMix(username, season, name string) error {
	rec, err := seasonalMixes(username)
	if err != nil {
		return err
	}
	if rec[season] == name {
		return nil
	}
	rec[season] = name
	return saveJSON(seasonalMixKeyPrefix+username, rec)
}

// dropSeasonalMixes deletes the user's recorded mixes of the given seasons.
// Only a playlist carrying the plugin's comment is deleted. A season whose
// delete fails stays recorded and the error makes the queue retry.
func dropSeasonalMixes(username string, seasons []string) error {
	rec, err := seasonalMixes(username)
	if err != nil {
		return err
	}
	var gone []string
	for _, s := range seasons {
		if rec[s] != "" {
			gone = append(gone, s)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	owned, err := ownedPlaylists(username)
	if err != nil {
		return fmt.Errorf("listing playlists for seasonal cleanup: %w", err)
	}
	var failed []error
	for _, s := range gone {
		name := rec[s]
		if p, ok := owned[name]; ok && p.Marked {
			if _, err := subsonicAs("deletePlaylist", url.Values{"id": {p.ID}}, username); err != nil {
				failed = append(failed, fmt.Errorf("deleting seasonal mix %q: %w", name, err))
				continue
			}
			logf(pdk.LogInfo, "user %s: deleted %q, out of season", username, name)
		}
		delete(rec, s)
	}
	if err := saveJSON(seasonalMixKeyPrefix+username, rec); err != nil {
		failed = append(failed, fmt.Errorf("recording seasonal mixes: %w", err))
	}
	return errors.Join(failed...)
}

// isSeasonalMix reports whether name is one of the user's recorded seasonal
// mixes, which genre cleanup must never take for a genre mix ("Your
// Christmas Mix" looks like "Your Rock Mix").
func isSeasonalMix(rec map[string]string, name string) bool {
	for _, n := range rec {
		if n == name {
			return true
		}
	}
	return false
}
