package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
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
	// maxTopPlays is Nomarr's fixed limit on plays per /playlist/generate:
	// its taste profile is built from all of them, however often each was
	// played (Nomarr itself treats only tracks played 3+ times as "played").
	maxTopPlays = 200
	matchBatch  = 200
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
	Season            string      `json:"season,omitempty"`              // seasonal only
	SeasonalSongs     string      `json:"seasonal_songs,omitempty"`      // "include" for seasonal "always"; unset = Nomarr's "exclude"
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

// topPlays is what Nomarr takes for playlist generation: the described
// tracks among the top maxTopPlays, most played first.
func topPlays(stats []playStat, described map[string]songDescriptor) []trackPlay {
	plays := make([]trackPlay, 0, maxTopPlays)
	for i, st := range stats {
		if i >= maxTopPlays {
			break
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

// Playlist names carry their owner ("Discover Weekly · alice"): Navidrome shows
// an admin every user's playlists, and without the owner they all look the
// same. Inside the plugin (Nomarr's answer, the genre record, mood names)
// playlists go by their base name; the owner is added only when writing.
//
// Every playlist the plugin writes also carries playlistComment. The comment,
// not the name, is what marks a playlist as the plugin's: a user's own
// playlist that happens to share a name is never touched, and a playlist
// whose owner was renamed in Navidrome ("· xiaden" now owned by lucian) is
// still found and renamed.
const (
	ownerSeparator  = " · "
	playlistComment = "Made by Nomarr from your listening; its tracks are replaced on every run."
	playlistMarker  = "Made by Nomarr"
)

func ownedName(base, username string) string { return base + ownerSeparator + username }

// ownedPlaylists maps base name to the user's playlist with that name. Public
// playlists of other users are left out, so they are never overwritten. A
// marked playlist wins over an unmarked one; an unmarked one is used only
// when it carries the owner's name or is still under its base name (written
// before playlists were marked), and gets marked when next written.
func ownedPlaylists(username string) (map[string]ownedPlaylist, error) {
	list, err := ownedPlaylistList(username)
	if err != nil {
		return nil, err
	}
	rank := func(p ownedPlaylist) int {
		switch {
		case p.Marked && p.Display == ownedName(p.Name, username):
			return 3
		case p.Marked:
			return 2
		case p.Display == ownedName(p.Name, username):
			return 1
		}
		return 0
	}
	owned := make(map[string]ownedPlaylist, len(list))
	for _, p := range list {
		if prev, ok := owned[p.Name]; ok && rank(prev) >= rank(p) {
			continue
		}
		owned[p.Name] = p
	}
	return owned, nil
}

type ownedPlaylist struct {
	ID      string
	Name    string // base name, without the owner
	Display string // the name in Navidrome
	Created time.Time
	Marked  bool // carries playlistComment: written by the plugin
}

// ownedPlaylistList lists the user's own playlists that the plugin may have
// written: marked ones (any owner suffix), and unmarked ones under the base
// name or the owner's name.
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
			Comment string `json:"comment"`
		} `json:"playlist"`
	}
	if raw, ok := resp["playlists"]; ok {
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, fmt.Errorf("getPlaylists: %w", err)
		}
	}
	out := make([]ownedPlaylist, 0, len(body.Playlist))
	suffix := ownerSeparator + username
	for _, p := range body.Playlist {
		if !strings.EqualFold(p.Owner, username) {
			continue
		}
		created, _ := time.Parse(time.RFC3339Nano, p.Created)
		op := ownedPlaylist{ID: p.ID, Name: p.Name, Display: p.Name, Created: created,
			Marked: strings.HasPrefix(p.Comment, playlistMarker)}
		switch {
		case strings.HasSuffix(p.Name, suffix):
			op.Name = strings.TrimSuffix(p.Name, suffix)
		case op.Marked:
			if i := strings.LastIndex(p.Name, ownerSeparator); i > 0 {
				op.Name = p.Name[:i] // written for the owner's earlier username
			}
		case strings.Contains(p.Name, ownerSeparator):
			continue // the user's own, or another name's: never the plugin's to touch
		}
		out = append(out, op)
	}
	return out, nil
}

// writePlaylist creates the playlist under the owner's name, or replaces the
// tracks of the user's existing playlist with that base name, keeping its id
// (players keep favourites and pins by id). It then names and marks it when
// either is missing.
func writePlaylist(username, base string, ids []string, existing map[string]ownedPlaylist) (string, error) {
	name := ownedName(base, username)
	params := url.Values{}
	action := "created"
	p, ok := existing[base]
	if ok {
		params.Set("playlistId", p.ID)
		action = "updated"
	} else {
		params.Set("name", name)
	}
	for _, id := range ids {
		params.Add("songId", id)
	}
	resp, err := subsonicAs("createPlaylist", params, username)
	if err != nil {
		return "", err
	}
	if !ok {
		var created struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(resp["playlist"], &created)
		if created.ID == "" {
			logf(pdk.LogWarn, "user %s: createPlaylist returned no id for %q; it is marked on the next run", username, name)
			return action, nil
		}
		p = ownedPlaylist{ID: created.ID, Display: name}
	}
	update := url.Values{"playlistId": {p.ID}}
	if p.Display != name {
		update.Set("name", name)
		action += " and renamed"
	}
	if !p.Marked {
		update.Set("comment", playlistComment)
	}
	if len(update) == 1 {
		return action, nil
	}
	if _, err := subsonicAs("updatePlaylist", update, username); err != nil {
		return "", fmt.Errorf("naming %q: %w", p.Display, err)
	}
	return action, nil
}
