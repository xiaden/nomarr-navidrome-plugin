package main

import (
	"errors"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// Mood mixes: Navidrome has no UI hook for plugins, so each mood arrives as a
// playlist ("Happy Mix", ...) written during the scheduled run. Nomarr's
// POST /api/v1/navidrome/mood-mix returns songs carrying the mood, ranked by
// how close their kind of that mood is to the seed's.

var allMoods = []string{"happy", "sad", "aggressive", "relaxed", "party", "danceable"}

const (
	moodTimeout      = 12 * time.Second
	moodBudget       = 15 * time.Second // stop trying seeds after this
	moodSeedPool     = 10               // seeds rotate nightly through the user's most played
	moodSeedTries    = 5                // seeds tried when Nomarr does not know one (404)
	defaultMoodSongs = 50
	maxMoodSongs     = 100 // Nomarr's limit
)

type moodRequest struct {
	Seed  songDescriptor `json:"seed"`
	Mood  string         `json:"mood"`
	Count int            `json:"count"`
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
		known := false
		for _, a := range allMoods {
			known = known || a == m
		}
		if !known {
			logf(pdk.LogWarn, "user %s: unknown mood %q ignored", u.Username, m)
			continue
		}
		out = append(out, m)
	}
	return out
}

// seedOrder lists play indexes to try as seeds: starting at today's slot in
// the user's most played, then onward.
func seedOrder(n int, day int64) []int {
	pool := min(n, moodSeedPool)
	if pool == 0 {
		return nil
	}
	start := int(day % int64(pool))
	tries := min(moodSeedTries, n)
	out := make([]int, 0, tries)
	for i := 0; i < tries; i++ {
		out = append(out, (start+i)%pool)
	}
	return out
}

func isNomarrNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == 404 && !ae.fromCloudflare
}

// moodMix asks Nomarr for the mood's songs, trying seeds in order until one
// is known. found is false when Nomarr knows none of them.
func moodMix(cfg pluginConfig, user userConfig, mood string, seeds []trackPlay) (songs []songDescriptor, found bool, err error) {
	count := defaultMoodSongs
	if user.MaxSongs != nil && *user.MaxSongs > 0 {
		count = min(*user.MaxSongs, maxMoodSongs)
	}
	deadline := nowFunc().Add(moodBudget)
	for _, i := range seedOrder(len(seeds), nowFunc().Unix()/86400) {
		if nowFunc().After(deadline) {
			break
		}
		var resp similarResponse
		err = postJSON(cfg, "/api/v1/navidrome/mood-mix",
			moodRequest{Seed: seeds[i].Track, Mood: mood, Count: count}, &resp, moodTimeout, 1)
		if err == nil {
			return resp.Songs, true, nil
		}
		if !isNomarrNotFound(err) {
			return nil, false, err
		}
	}
	return nil, false, nil
}
