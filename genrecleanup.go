package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// Genre mixes come and go: Nomarr writes one per genre (family) the user
// plays, and a genre can drop out, or be renamed, as it did when per-tag
// mixes became per-family ones. writePlaylist only creates or replaces by
// name, so the plugin deletes the user's genre mixes that Nomarr no longer
// returns. It only ever deletes playlists it can tell it wrote:
//
//   - names it recorded as genre mixes on an earlier run (KV genre-mixes/<user>);
//   - before any record exists, a one-time sweep: owned playlists named
//     "Your … Mix" that carry the plugin's comment, or that were written in
//     the days before playlists carried it (pluginPlaylistsSince to
//     playlistMarkedSince).
//
// Mood mixes ("Happy Mix") and every playlist in this run's answer are kept.

const genreMixesKeyPrefix = "genre-mixes/"

// pluginPlaylistsSince is when the plugin first wrote playlists on this
// Navidrome; the one-time sweep ignores anything older.
var pluginPlaylistsSince = time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

// playlistMarkedSince is when the plugin started marking its playlists
// (0.14.0); an unmarked "Your … Mix" made after it is the user's own.
var playlistMarkedSince = time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)

var genreMixName = regexp.MustCompile(`^Your .+ Mix$`)

func isGenreType(t string) bool { return strings.HasPrefix(t, "genre_") || t == "genre" }

// cleanupGenreMixes deletes the user's stale genre mixes and records this
// run's set. keep holds every playlist name in this run's answer. A mix whose
// delete fails stays in the record, so a later run deletes it, and the error
// makes the queue retry the cleanup.
//
// An empty genre set while genre mixes are on is not trusted: it is more
// likely a Nomarr fault than every genre dropping out at once, so nothing is
// deleted or recorded.
func cleanupGenreMixes(username string, enabled bool, genre []string, keep map[string]bool) error {
	if enabled && len(genre) == 0 {
		logf(pdk.LogWarn, "user %s: Nomarr returned no genre mixes; keeping the existing ones", username)
		return nil
	}
	key := genreMixesKeyPrefix + username
	raw, recorded, err := kvGet(key)
	if err != nil {
		return fmt.Errorf("reading recorded genre mixes: %w", err)
	}
	var previous []string
	if recorded {
		_ = json.Unmarshal(raw, &previous)
	}
	owned, err := ownedPlaylistList(username)
	if err != nil {
		return fmt.Errorf("listing playlists for genre cleanup: %w", err)
	}
	seasonal, err := seasonalMixes(username)
	if err != nil {
		return err
	}
	stale := map[string]bool{}
	for _, n := range previous {
		stale[n] = true
	}
	record := append([]string{}, genre...)
	var failed []error
	for _, p := range owned {
		// The plugin's own: marked, or unmarked from the days before marking.
		ours := p.Marked || (!p.Created.Before(pluginPlaylistsSince) && p.Created.Before(playlistMarkedSince))
		sweep := !recorded && genreMixName.MatchString(p.Name)
		if !ours || !(stale[p.Name] || sweep) || keep[p.Name] || isSeasonalMix(seasonal, p.Name) {
			continue
		}
		if _, err := subsonicAs("deletePlaylist", url.Values{"id": {p.ID}}, username); err != nil {
			failed = append(failed, fmt.Errorf("deleting old genre mix %q: %w", p.Name, err))
			record = append(record, p.Name)
			continue
		}
		logf(pdk.LogInfo, "user %s: deleted genre mix %q, which Nomarr no longer returns", username, p.Name)
	}
	out, _ := json.Marshal(record)
	if err := kvSet(key, out); err != nil {
		failed = append(failed, fmt.Errorf("recording genre mixes: %w", err))
	}
	return errors.Join(failed...)
}
