package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// Mood mixes: Navidrome has no UI hook for plugins, so each mood arrives as a
// playlist ("Happy Mix", ...) written during the scheduled run. Nomarr's
// POST /api/v1/navidrome/mood-mix returns songs carrying the mood, ranked by
// how close their kind of that mood is to the seed's.

var allMoods = []string{"happy", "sad", "aggressive", "relaxed", "party"}

// retiredMoods are moods Nomarr no longer offers (danceable went in Nomarr
// 1.0). A saved config naming one is not an error: the mood is dropped
// without a warning, and the plugin deletes the mix it wrote for it once
// (retiredMoodsJob).
var retiredMoods = []string{"danceable"}

const (
	moodTimeout      = 20 * time.Second
	moodSeedPool     = 10 // seeds rotate nightly through the user's most played
	moodSeedTries    = 5  // seeds tried when Nomarr does not know one (404)
	defaultMoodSongs = 50
	maxMoodSongs     = 100 // Nomarr's limit
)

type moodRequest struct {
	Seed    *songDescriptor `json:"seed,omitempty"`
	History []historyEntry  `json:"history,omitempty"`
	Now     int64           `json:"now,omitempty"`
	Mood    string          `json:"mood"`
	Count   int             `json:"count"`
	// SeasonalSongs is "include" for a user whose seasonal setting is
	// "always"; unset leaves Nomarr's "exclude".
	SeasonalSongs string `json:"seasonal_songs,omitempty"`
}

// historyEntry is one played track for mood seeding: Nomarr picks the plays
// that carry the mood, weights recent ones (PlayTimes, last four weeks) and
// falls back to the year's Playcount (see the README).
type historyEntry struct {
	Track     playedTrack `json:"track"`
	PlayTimes []int64     `json:"play_times"`
	Playcount int         `json:"playcount"`
}

type moodResponse struct {
	Songs      []songDescriptor `json:"songs"`
	Seed       *songDescriptor  `json:"seed,omitempty"`
	WindowDays *int             `json:"window_days,omitempty"`
}

// moodRecentWindow is how far back play times go: Nomarr widens a week at a
// time up to four weeks before falling back to the year.
const moodRecentWindow = 28 * 24 * time.Hour

// moodHistory lists every recently played track plus the most played of the
// year, with their play times and counts.
// maxMoodHistory is Nomarr's limit on mood-mix history entries.
const maxMoodHistory = 5000

func moodHistory(stats []playStat, described map[string]songDescriptor) []historyEntry {
	out := make([]historyEntry, 0, maxTopPlays)
	for i, st := range stats {
		if i >= maxTopPlays && len(st.Recent) == 0 {
			continue
		}
		d, ok := described[st.ID]
		if !ok {
			continue
		}
		times := st.Recent
		if times == nil {
			times = []int64{}
		}
		if len(out) == maxMoodHistory {
			break // Nomarr's limit; ranked by count, so the most played are kept
		}
		out = append(out, historyEntry{Track: playedFromDescriptor(d), PlayTimes: times, Playcount: st.Count})
	}
	return out
}

func moodPlaylistName(mood string) string {
	return strings.ToUpper(mood[:1]) + mood[1:] + " Mix"
}

// userMoods is the user's moods: all when unset, none for an empty list.
func userMoods(u userConfig) []string {
	if u.Moods == nil {
		return allMoods
	}
	out := make([]string, 0, len(u.Moods))
	for _, m := range u.Moods {
		m = strings.ToLower(strings.TrimSpace(m))
		if slices.Contains(retiredMoods, m) {
			continue
		}
		if !slices.Contains(allMoods, m) {
			logf(pdk.LogWarn, "user %s: unknown mood %q ignored", u.Username, m)
			continue
		}
		out = append(out, m)
	}
	return out
}

func isNomarrNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == 404 && !ae.fromCloudflare
}

// moodMix asks Nomarr for the mood's songs, seeded from the user's play
// history. found is false when nothing in the history carries the mood (404).
func moodMix(cfg pluginConfig, user userConfig, mood string, history []historyEntry) (songs []songDescriptor, found bool, err error) {
	count := defaultMoodSongs
	if user.MaxSongs != nil && *user.MaxSongs > 0 {
		count = min(*user.MaxSongs, maxMoodSongs)
	}
	var resp moodResponse
	err = postJSON(cfg, "/api/v1/navidrome/mood-mix",
		moodRequest{History: history, Now: nowFunc().Unix(), Mood: mood, Count: count, SeasonalSongs: seasonalSongs(user)}, &resp, moodTimeout, 1)
	if isNomarrNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if resp.Seed != nil && resp.WindowDays != nil {
		logf(pdk.LogInfo, "user %s, %s: seeded from %q by %s (%d days)", user.Username, moodPlaylistName(mood),
			resp.Seed.Title, resp.Seed.Artist, *resp.WindowDays)
	}
	return resp.Songs, true, nil
}

const retiredMoodsKeyPrefix = "retired-moods/"

// retiredMoodsDone reports whether the user's retired mood mixes were
// already deleted (recorded under retired-moods/<user>).
func retiredMoodsDone(username string) bool {
	raw, ok, err := kvGet(retiredMoodsKeyPrefix + username)
	if err != nil || !ok {
		return false
	}
	var done []string
	_ = json.Unmarshal(raw, &done)
	for _, m := range retiredMoods {
		if !slices.Contains(done, m) {
			return false
		}
	}
	return true
}

// retiredMoodsJob deletes the mixes the plugin wrote for retired moods
// ("Danceable Mix"), then records that it ran. Only the plugin's own
// playlists go: marked ones, or unmarked ones from before marking. A failed
// delete leaves nothing recorded, so the queue (and later runs) retry it.
func retiredMoodsJob(username string) error {
	owned, err := ownedPlaylistList(username)
	if err != nil {
		return fmt.Errorf("listing playlists for retired moods: %w", err)
	}
	var failed []error
	for _, p := range owned {
		ours := p.Marked || (!p.Created.Before(pluginPlaylistsSince) && p.Created.Before(playlistMarkedSince))
		retired := false
		for _, m := range retiredMoods {
			retired = retired || p.Name == moodPlaylistName(m)
		}
		if !ours || !retired {
			continue
		}
		if _, err := subsonicAs("deletePlaylist", url.Values{"id": {p.ID}}, username); err != nil {
			failed = append(failed, fmt.Errorf("deleting retired mood mix %q: %w", p.Name, err))
			continue
		}
		logf(pdk.LogInfo, "user %s: deleted %q, a mood Nomarr no longer offers", username, p.Name)
	}
	if len(failed) > 0 {
		return errors.Join(failed...)
	}
	out, _ := json.Marshal(retiredMoods)
	return kvSet(retiredMoodsKeyPrefix+username, out)
}
