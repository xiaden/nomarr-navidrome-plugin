package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
)

const (
	// Navidrome stops any plugin call after 30 s, so each queued task keeps
	// its HTTP calls well under that and leaves retries to the queue.
	generateTimeout  = 25 * time.Second
	generateAttempts = 1
	historyWindow    = 365 * 24 * time.Hour
	// scrobblePage is Navidrome's largest scrobble page (host GetScrobbles:
	// "The maximum value (and default) ... is 5000"). One page is read per
	// queued plays job, so the whole history window is counted in bounded steps.
	scrobblePage = 5000
	// Nomarr's fixed limits for /playlist/generate: at most maxTopPlays plays,
	// each played at least minPlayCount times in the window.
	maxTopPlays  = 200
	minPlayCount = 3
	matchBatch   = 200
)

// trackPlay is one entry of plays: a played track, how often and when last.
type trackPlay struct {
	Track      playedTrack `json:"track"`
	Playcount  int         `json:"playcount"`
	LastPlayed int64       `json:"last_played"` // unix seconds
}

type generateRequest struct {
	UserID            string      `json:"user_id"`
	PlaylistType      string      `json:"playlist_type"`
	Plays             []trackPlay `json:"plays"`
	MaxSongs          *int        `json:"max_songs,omitempty"`
	MinSongs          *int        `json:"min_songs,omitempty"`
	MaxGenrePlaylists *int        `json:"max_genre_playlists,omitempty"` // genre only
}

type generatedPlaylist struct {
	PlaylistType string           `json:"playlist_type"`
	PlaylistName string           `json:"playlist_name"`
	Songs        []songDescriptor `json:"songs"`
}

type generateResponse struct {
	Status       string              `json:"status"`
	Message      string              `json:"message"`
	Playlists    []generatedPlaylist `json:"playlists"`
	MissingSongs int                 `json:"missing_songs"` // plays Nomarr could not find
}

var (
	scrobblesFunc = host.ScrobbleRetrieverGetScrobbles
	subsonicFunc  = host.SubsonicAPICall
	nowFunc       = time.Now
)

// playStat aggregates one track's scrobbles.
// playStat is one track's plays. Short JSON names keep the counts carried
// between queued plays jobs well under Navidrome's 1 MB task payload limit.
type playStat struct {
	ID     string  `json:"i,omitempty"` // empty while counting: the map key holds it
	Count  int     `json:"c"`
	Last   int64   `json:"l"`
	Recent []int64 `json:"r,omitempty"` // play times within moodRecentWindow, newest first
}

// countPlayPage reads one page of the user's scrobbles into stats and returns the
// options for the next page, or nil once the window is exhausted. Plays at or
// after recentFrom also keep their times, for mood mixes.
func countPlayPage(username string, opts host.ScrobbleOptions, recentFrom int64, stats map[string]*playStat) (*host.ScrobbleOptions, int, error) {
	page, next, err := scrobblesFunc(username, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("reading scrobbles: %w", err)
	}
	for _, s := range page {
		st := stats[s.MediaFileID]
		if st == nil {
			st = &playStat{}
			stats[s.MediaFileID] = st
		}
		st.Count++
		if s.SubmissionTime >= recentFrom {
			st.Recent = append(st.Recent, s.SubmissionTime)
		}
		if s.SubmissionTime > st.Last {
			st.Last = s.SubmissionTime
		}
	}
	if len(page) == 0 {
		return nil, 0, nil
	}
	return next, len(page), nil
}

// rankPlays orders counted tracks most played first, ties broken by most recent.
func rankPlays(stats map[string]*playStat) []playStat {
	out := make([]playStat, 0, len(stats))
	for id, st := range stats {
		ranked := *st
		ranked.ID = id
		out = append(out, ranked)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Last != out[j].Last {
			return out[i].Last > out[j].Last
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// topPlays is what Nomarr takes for playlist generation: the most played
// described tracks among the top maxTopPlays, each played at least
// minPlayCount times, most played first.
func topPlays(stats []playStat, described map[string]songDescriptor) []trackPlay {
	plays := make([]trackPlay, 0, maxTopPlays)
	for i, st := range stats {
		if i >= maxTopPlays || st.Count < minPlayCount {
			break // ranked by count, so no later track qualifies
		}
		if d, ok := described[st.ID]; ok {
			plays = append(plays, trackPlay{Track: playedFromDescriptor(d), Playcount: st.Count, LastPlayed: st.Last})
		}
	}
	return plays
}

// subsonicAs calls a Subsonic endpoint as the given user.
func subsonicAs(endpoint string, params url.Values, username string) (map[string]json.RawMessage, error) {
	params.Set("u", username)
	raw, err := subsonicFunc(endpoint + "?" + params.Encode())
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Response map[string]json.RawMessage `json:"subsonic-response"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		return nil, fmt.Errorf("%s: decoding response: %w", endpoint, err)
	}
	var status string
	_ = json.Unmarshal(envelope.Response["status"], &status)
	if status != "ok" {
		return nil, fmt.Errorf("%s: %s", endpoint, truncate(envelope.Response["error"], 200))
	}
	return envelope.Response, nil
}

// ownedPlaylists maps playlist name to id for playlists the user owns. Public
// playlists of other users are left out, so they are never overwritten.
func ownedPlaylists(username string) (map[string]string, error) {
	list, err := ownedPlaylistList(username)
	if err != nil {
		return nil, err
	}
	owned := make(map[string]string, len(list))
	for _, p := range list {
		owned[p.Name] = p.ID
	}
	return owned, nil
}

type ownedPlaylist struct {
	ID      string
	Name    string
	Created time.Time
}

func ownedPlaylistList(username string) ([]ownedPlaylist, error) {
	resp, err := subsonicAs("getPlaylists", url.Values{}, username)
	if err != nil {
		return nil, err
	}
	var body struct {
		Playlist []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Owner   string `json:"owner"`
			Created string `json:"created"`
		} `json:"playlist"`
	}
	if raw, ok := resp["playlists"]; ok {
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, fmt.Errorf("getPlaylists: %w", err)
		}
	}
	out := make([]ownedPlaylist, 0, len(body.Playlist))
	for _, p := range body.Playlist {
		if strings.EqualFold(p.Owner, username) {
			created, _ := time.Parse(time.RFC3339Nano, p.Created)
			out = append(out, ownedPlaylist{ID: p.ID, Name: p.Name, Created: created})
		}
	}
	return out, nil
}

// writePlaylist creates the playlist, or replaces the tracks of the user's
// existing playlist with that name.
func writePlaylist(username, name string, ids []string, existing map[string]string) (string, error) {
	params := url.Values{}
	action := "created"
	if id, ok := existing[name]; ok {
		params.Set("playlistId", id)
		action = "updated"
	} else {
		params.Set("name", name)
	}
	for _, id := range ids {
		params.Add("songId", id)
	}
	if _, err := subsonicAs("createPlaylist", params, username); err != nil {
		return "", err
	}
	return action, nil
}
