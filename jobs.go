package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
	"github.com/navidrome/navidrome/plugins/pdk/go/types"
)

// Navidrome stops every plugin call after 30 seconds, a scheduler callback
// included, so the nightly run cannot happen inside the callback. The callback
// queues one "plays" job per user; each job does one bounded step and queues
// the next:
//
//	plays    read the user's scrobbles; keep the top 200 and recent plays
//	describe describe those tracks through the matcher; queue the generate
//	         jobs and one mood job per mood
//	generate ask Nomarr for one playlist type (one job per type, so each
//	         call stays short); queue a write per playlist, and after the
//	         genre call a cleanup
//	cleanup  delete genre mixes Nomarr no longer returns (genrecleanup.go)
//	mood     ask Nomarr for one mood mix seeded from the play history
//	retired  once per user: delete mixes of moods Nomarr dropped
//	         ("Danceable Mix")
//	write    match one playlist's songs against the library as the user
//	commit   write the matched playlist
//
// Matching is the slow part on a busy server, so describe and write match
// in chunks and stop after matchBudget, queueing themselves again with the
// rest. The queue runs one job at a time and retries a failed job twice.

const playlistQueue = "nomarr-playlists"

var queueConfig = host.QueueConfig{
	Concurrency: 1,
	MaxRetries:  2,
	BackoffMs:   int64(time.Minute / time.Millisecond),
	RetentionMs: int64(24 * time.Hour / time.Millisecond),
}

var (
	createQueueFunc = host.TaskCreateQueue
	enqueueFunc     = host.TaskEnqueue
)

type job struct {
	Kind   string           `json:"kind"`
	User   userConfig       `json:"user"`
	Plays  []trackPlay      `json:"plays,omitempty"`
	Name   string           `json:"name,omitempty"`
	Songs  []songDescriptor `json:"songs,omitempty"`
	Mood   string           `json:"mood,omitempty"`
	Type   string           `json:"type,omitempty"`   // generate: the one playlist type asked for
	Season string           `json:"season,omitempty"` // generate: the season of a "seasonal" playlist

	// plays: set on the first step of a night's count, which starts afresh.
	// The count itself lives in the KV store (playCount), not in the payload,
	// as do the describe step's tracks (describeState) and the mood history:
	// Navidrome refuses a task payload over 1 MB.
	Start     bool     `json:"start,omitempty"`
	Offset    int      `json:"offset,omitempty"`
	IDs       []string `json:"ids,omitempty"`
	Unmatched int      `json:"unmatched,omitempty"`
	Genre     []string `json:"genre,omitempty"`
	Keep      []string `json:"keep,omitempty"`
	// write/commit: the playlist came from /playlist/generate, which applies
	// min_songs; mood mixes ask for max_songs and are not held to it.
	MinSongsApply bool `json:"min_songs_apply,omitempty"`
	// plays/describe: a weekly schedule's other days read the plays only
	// for the seasonal mixes (schedule.go).
	SeasonsOnly bool `json:"seasons_only,omitempty"`
}

func enqueue(j job) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = enqueueFunc(playlistQueue, raw)
	if err != nil && strings.Contains(err.Error(), "does not exist") {
		// The queue could not be made at start (Navidrome's queue file was
		// locked). Make it now, or every run is lost until a restart.
		if err = createQueue(); err == nil {
			_, err = enqueueFunc(playlistQueue, raw)
		}
	}
	return err
}

// createQueue makes the playlist job queue; one that is already there is fine.
func createQueue() error {
	if err := createQueueFunc(playlistQueue, queueConfig); err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("creating the playlist task queue: %w", err)
	}
	return nil
}

// enqueueUserJobs starts the run: one job per configured user.
func enqueueUserJobs(seasonsOnly bool) error {
	if _, err := loadConfig(); err != nil {
		logf(pdk.LogError, "playlist generation skipped: %v", err)
		return err
	}
	raw, _ := configFunc("users")
	users, err := parseUsers(raw)
	if err != nil {
		logf(pdk.LogError, "playlist generation skipped: %v", err)
		return err
	}
	if len(users) == 0 {
		logf(pdk.LogWarn, "playlist generation is on but no users are configured")
		return nil
	}
	var errs []error
	for _, u := range users {
		if err := enqueue(job{Kind: "plays", User: u, Start: true, SeasonsOnly: seasonsOnly}); err != nil {
			errs = append(errs, fmt.Errorf("user %s: %w", u.Username, err))
		}
	}
	what := "playlist generation"
	if seasonsOnly {
		what = "the seasonal check"
	}
	logf(pdk.LogInfo, "queued %s for %d users", what, len(users)-len(errs))
	return errors.Join(errs...)
}

// runJob executes one queued job. An error makes the queue retry it.
func runJob(payload []byte) (string, error) {
	var j job
	if err := json.Unmarshal(payload, &j); err != nil {
		logf(pdk.LogError, "unreadable playlist job dropped: %v", err)
		return "dropped", nil // retrying cannot fix it
	}
	cfg, err := loadConfig()
	if err != nil {
		return "", err
	}
	u := j.User.Username
	switch j.Kind {
	case "plays":
		return playsJob(j)
	case "describe":
		return describeJob(j)
	case "generate":
		return generateJob(cfg, j)
	case "seasons":
		return seasonsJob(cfg, j)
	case "cleanup":
		keep := make(map[string]bool, len(j.Keep))
		for _, n := range j.Keep {
			keep[n] = true
		}
		if err := cleanupGenreMixes(u, genreEnabled(j.User), j.Genre, keep); err != nil {
			logf(pdk.LogWarn, "user %s: genre cleanup: %v", u, err)
			return "", err
		}
		return "cleaned", nil
	case "retired":
		if err := retiredMoodsJob(u); err != nil {
			logf(pdk.LogWarn, "user %s: retired mood mixes: %v", u, err)
			return "", err
		}
		return "cleaned", nil
	case "write":
		return writeJob(j)
	case "commit":
		return commitJob(j)
	case "mood":
		history, ok, err := loadHistory(u)
		if err != nil {
			return "", err
		}
		if !ok {
			logf(pdk.LogWarn, "user %s, playlist %q: the play history is gone (a newer run replaced it); skipped", u, moodPlaylistName(j.Mood))
			return "skipped", nil
		}
		songs, found, err := moodMix(cfg, j.User, j.Mood, history)
		if err != nil {
			logf(pdk.LogError, "user %s, playlist %q: %v", u, moodPlaylistName(j.Mood), err)
			return "", err
		}
		if !found {
			logf(pdk.LogInfo, "user %s, playlist %q: nothing played carries this mood; playlist left as it was", u, moodPlaylistName(j.Mood))
			return "skipped", nil
		}
		return "queued write", enqueue(job{Kind: "write", User: j.User, Name: moodPlaylistName(j.Mood), Songs: songs})
	}
	logf(pdk.LogError, "unknown playlist job %q dropped", j.Kind)
	return "dropped", nil
}

// playCount is a user's count in progress: the next scrobble page to read,
// the per-track counts so far and the mood window's start. It is kept in the
// KV store, not the task payload, so the payload stays the same size however
// many distinct tracks the user played (the payload is capped at 1 MB).
type playCount struct {
	Cursor     host.ScrobbleOptions `json:"cursor"`
	Counted    map[string]*playStat `json:"counted"`
	RecentFrom int64                `json:"recent_from"`
}

func playCountKey(username string) string { return "plays/" + username }

// playsJob counts one page of the user's play history per run and queues
// itself until the history window is read, then ranks the tracks. The count
// is saved before the next step is queued, so a retried step reads the page
// after the last one saved and never counts a page twice.
func playsJob(j job) (string, error) {
	key := playCountKey(j.User.Username)
	var pc playCount
	raw, found, err := kvGet(key)
	if err != nil {
		return "", fmt.Errorf("reading the play count: %w", err)
	}
	if j.Start || !found {
		from := nowFunc().Add(-historyWindow).Unix()
		pc = playCount{
			Cursor:     host.ScrobbleOptions{FromTimestamp: &from, Descending: true, MaxItems: scrobblePage},
			Counted:    map[string]*playStat{},
			RecentFrom: nowFunc().Add(-moodRecentWindow).Unix(),
		}
	} else if err := json.Unmarshal(raw, &pc); err != nil {
		return "", fmt.Errorf("reading the play count: %w", err)
	}
	next, n, err := countPlayPage(j.User.Username, pc.Cursor, pc.RecentFrom, pc.Counted)
	if err != nil {
		return "", err
	}
	if next != nil {
		next.MaxItems = scrobblePage
		pc.Cursor = *next
		out, err := json.Marshal(pc)
		if err != nil {
			return "", err
		}
		if err := kvSet(key, out); err != nil {
			return "", fmt.Errorf("saving the play count: %w", err)
		}
		return fmt.Sprintf("counted %d plays", n), enqueue(job{Kind: "plays", User: j.User, SeasonsOnly: j.SeasonsOnly})
	}
	stats := rankPlays(pc.Counted)
	// Only the top 200 and recently played tracks are ever described.
	kept := make([]playStat, 0, maxTopPlays)
	for i, st := range stats {
		if i < maxTopPlays || len(st.Recent) > 0 {
			kept = append(kept, st)
		}
	}
	if len(kept) == 0 {
		logf(pdk.LogInfo, "user %s: no play history in the last year, skipping", j.User.Username)
		return "no plays", clearKey(j.User.Username, key)
	}
	if err := saveJSON(describeKey(j.User.Username), describeState{Stats: kept, Described: map[string]songDescriptor{}}); err != nil {
		return "", fmt.Errorf("saving the played tracks: %w", err)
	}
	if err := enqueue(job{Kind: "describe", User: j.User, SeasonsOnly: j.SeasonsOnly}); err != nil {
		return "", err // the count stays, so the retry ranks it again
	}
	return "queued describe", clearKey(j.User.Username, key)
}

// clearKey deletes a finished step's KV entry; a failure only leaves it for
// the next night's run to overwrite.
func clearKey(username, key string) error {
	if err := kvDelete(key); err != nil {
		logf(pdk.LogWarn, "user %s: could not clear %s: %v", username, key, err)
	}
	return nil
}

// describeState is the describe step in progress: the ranked played tracks
// and those described so far.
type describeState struct {
	Stats     []playStat                `json:"stats"`
	Described map[string]songDescriptor `json:"described"`
}

func describeKey(username string) string { return "describe/" + username }

// historyKey holds the user's mood history for the night's mood jobs; the
// next night's run replaces it.
func historyKey(username string) string { return "history/" + username }

func saveJSON(key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return kvSet(key, raw)
}

func loadHistory(username string) ([]historyEntry, bool, error) {
	raw, ok, err := kvGet(historyKey(username))
	if err != nil || !ok {
		return nil, false, err
	}
	var h []historyEntry
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, false, fmt.Errorf("reading the mood history: %w", err)
	}
	return h, true, nil
}

func describeJob(j job) (string, error) {
	key := describeKey(j.User.Username)
	raw, found, err := kvGet(key)
	if err != nil {
		return "", fmt.Errorf("reading the played tracks: %w", err)
	}
	if !found {
		logf(pdk.LogWarn, "user %s: the played tracks are gone (a newer run replaced them); describe step dropped", j.User.Username)
		return "dropped", nil
	}
	var st describeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", fmt.Errorf("reading the played tracks: %w", err)
	}
	if st.Described == nil {
		st.Described = map[string]songDescriptor{}
	}
	refs := make([]types.SongRef, len(st.Stats))
	for i, s := range st.Stats {
		refs[i] = types.SongRef{ID: s.ID}
	}
	tracks, next, err := matchSome(refs, j.Offset, host.MatchOptions{})
	if err != nil {
		return "", fmt.Errorf("describing played tracks: %w", err)
	}
	for i, t := range tracks {
		// Nomarr matches on title and artist and refuses a play without
		// either, so an untagged track is left out rather than failing the call.
		if t != nil && t.ID == refs[j.Offset+i].ID && strings.TrimSpace(t.Title) != "" && strings.TrimSpace(t.Artist) != "" {
			st.Described[t.ID] = descriptorFromTrack(t)
		}
	}
	if next < len(refs) {
		if err := saveJSON(key, st); err != nil {
			return "", fmt.Errorf("saving the played tracks: %w", err)
		}
		j.Offset = next
		return fmt.Sprintf("described %d of %d", next, len(refs)), enqueue(j)
	}
	plays := topPlays(st.Stats, st.Described)
	// One generate call per playlist type keeps each Nomarr call short enough
	// for the 30 s limit; mood jobs follow.
	types := j.User.EnabledTypes
	if types == nil { // unset: every type. An empty list (all unticked) means none, as for moods.
		types = allPlaylistTypes
	}
	if len(plays) == 0 {
		logf(pdk.LogInfo, "user %s: none of the top played tracks are still in the library, no personal playlists", j.User.Username)
		types = nil
	}
	history := moodHistory(st.Stats, st.Described)
	moods := userMoods(j.User)
	if len(history) == 0 {
		logf(pdk.LogInfo, "user %s: none of the played tracks are still in the library, skipping", j.User.Username)
		moods = nil
	}
	if j.SeasonsOnly {
		types, moods = nil, nil
	}
	if len(moods) > 0 {
		if err := saveJSON(historyKey(j.User.Username), history); err != nil {
			return "", fmt.Errorf("saving the mood history: %w", err)
		}
	}
	for _, t := range types {
		if err := enqueue(job{Kind: "generate", User: j.User, Type: t, Plays: plays}); err != nil {
			return "", err
		}
	}
	for _, mood := range moods {
		if err := enqueue(job{Kind: "mood", User: j.User, Mood: mood}); err != nil {
			return "", err
		}
	}
	if !j.SeasonsOnly && !retiredMoodsDone(j.User.Username) {
		if err := enqueue(job{Kind: "retired", User: j.User}); err != nil {
			return "", err
		}
	}
	// Seasonal mixes are written in their window and deleted after it, so
	// this runs even without plays (it then only deletes).
	if err := enqueue(job{Kind: "seasons", User: j.User, Plays: plays}); err != nil {
		return "", err
	}
	return fmt.Sprintf("queued %d generate, %d mood", len(types), len(moods)), clearKey(j.User.Username, key)
}

var allPlaylistTypes = []string{"familiar", "discovery", "hidden_gems", "universal", "genre"}

func generateJob(cfg pluginConfig, j job) (string, error) {
	user := j.User
	var resp generateResponse
	req := generateRequest{
		UserID:       user.Username,
		PlaylistType: j.Type,
		Plays:        j.Plays,
		MaxSongs:     user.MaxSongs,
		MinSongs:     user.MinSongs,
	}
	if j.Type == "genre" { // Nomarr refuses the genre cap for any other type
		req.MaxGenrePlaylists = user.MaxGenrePlaylists
	}
	if j.Type == "seasonal" { // the season's own songs; seasonal_songs does not apply
		req.Season = j.Season
	} else {
		req.SeasonalSongs = seasonalSongs(user)
	}
	err := postJSON(cfg, "/api/v1/navidrome/playlist/generate", req, &resp, generateTimeout, generateAttempts)
	if err != nil {
		return "", err
	}
	queued := 0
	if resp.Status == "ok" {
		var keep, genre []string
		for _, pl := range resp.Playlists {
			name := strings.TrimSpace(pl.PlaylistName)
			keep = append(keep, name)
			if isGenreType(pl.PlaylistType) {
				genre = append(genre, name)
			}
			if j.Type == "seasonal" {
				if err := recordSeasonalMix(user.Username, j.Season, name); err != nil {
					return "", err
				}
			}
			if err := enqueue(job{Kind: "write", User: user, Name: pl.PlaylistName, Songs: pl.Songs, MinSongsApply: true}); err != nil {
				return "", err
			}
			queued++
		}
		// The genre call returns every genre mix, so it alone decides which
		// old ones go. The fixed playlists never look like "Your … Mix".
		if j.Type == "genre" {
			if err := enqueue(job{Kind: "cleanup", User: user, Genre: genre, Keep: keep}); err != nil {
				return "", err
			}
		}
	} else {
		logf(pdk.LogInfo, "user %s: nomarr status %q: %s", user.Username, resp.Status, resp.Message)
	}
	logf(pdk.LogInfo, "user %s, %s: queued %d playlists (from %d plays, %d not found in Nomarr)",
		user.Username, j.Type, queued, len(j.Plays), resp.MissingSongs)
	return fmt.Sprintf("queued %d", queued), nil
}

// writeJob matches the next chunk of the playlist's songs as the user and
// queues itself again with the rest, then a commit.
func writeJob(j job) (string, error) {
	refs := make([]types.SongRef, 0, len(j.Songs))
	for _, d := range j.Songs {
		if d.Title != "" {
			refs = append(refs, songRefFromDescriptor(d))
		}
	}
	tracks, next, err := matchSome(refs, j.Offset, host.MatchOptions{Username: j.User.Username})
	if err != nil {
		logf(pdk.LogError, "user %s, playlist %q: matching failed: %v", j.User.Username, j.Name, err)
		return "", err
	}
	seen := make(map[string]bool, len(j.IDs))
	for _, id := range j.IDs {
		seen[id] = true
	}
	ids, unmatched := matchedIDs(tracks)
	j.Unmatched += unmatched
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			j.IDs = append(j.IDs, id)
		}
	}
	j.Offset = next
	if next < len(refs) {
		return fmt.Sprintf("matched %d of %d", next, len(refs)), enqueue(j)
	}
	j.Kind, j.Songs, j.Offset = "commit", nil, 0
	return "queued commit", enqueue(j)
}

func commitJob(j job) (string, error) {
	name := strings.TrimSpace(j.Name)
	if name == "" {
		return "skipped", nil
	}
	if len(j.IDs) == 0 {
		logf(pdk.LogWarn, "user %s, playlist %q: none of its tracks are in this library", j.User.Username, name)
		return "skipped", nil
	}
	// Nomarr applies min_songs before matching; songs not in this library can
	// take a playlist below it, and then the last good version is kept.
	if m := j.User.MinSongs; j.MinSongsApply && m != nil && len(j.IDs) < *m {
		logf(pdk.LogWarn, "user %s, playlist %q: only %d of its songs are in this library (min_songs %d); left as it was",
			j.User.Username, name, len(j.IDs), *m)
		return "skipped", nil
	}
	existing, err := ownedPlaylists(j.User.Username)
	if err != nil {
		return "", fmt.Errorf("listing playlists: %w", err)
	}
	action, err := writePlaylist(j.User.Username, name, j.IDs, existing)
	if err != nil {
		logf(pdk.LogError, "user %s, playlist %q: %v", j.User.Username, name, err)
		return "", err
	}
	logf(pdk.LogInfo, "user %s: %s playlist %q with %d tracks (%d not in library)", j.User.Username, action, name, len(j.IDs), j.Unmatched)
	return action, nil
}

const (
	matchBudget = 12 * time.Second // per job, well under Navidrome's 30 s
	matchChunk  = 10
)

// matchSome matches refs from offset on, a chunk at a time, until all are
// done or matchBudget is used. It returns the tracks for refs[from:next].
func matchSome(refs []types.SongRef, from int, opts host.MatchOptions) ([]*types.Track, int, error) {
	start := nowFunc()
	next := from
	var out []*types.Track
	for next < len(refs) {
		if next > from && nowFunc().Sub(start) > matchBudget {
			break
		}
		end := min(next+matchChunk, len(refs))
		tracks, err := matchFunc(refs[next:end], opts)
		if err != nil {
			return nil, from, err
		}
		if len(tracks) != end-next {
			return nil, from, fmt.Errorf("matcher returned %d results for %d songs", len(tracks), end-next)
		}
		out = append(out, tracks...)
		next = end
	}
	return out, next, nil
}

func genreEnabled(u userConfig) bool {
	if u.EnabledTypes == nil {
		return true
	}
	for _, t := range u.EnabledTypes {
		if t == "genre" {
			return true
		}
	}
	return false
}
