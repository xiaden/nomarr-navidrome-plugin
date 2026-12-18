package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// Navidrome stops every plugin call after 30 seconds, a scheduler callback
// included, so the nightly run cannot happen inside the callback. The callback
// queues one "plays" job per user; each job does one bounded step and queues
// the next:
//
//	plays    read the user's scrobbles and describe their most played tracks
//	generate ask Nomarr for the user's playlists; queue a write per playlist
//	         and a mood job per mood
//	write    match one playlist against the library and write it
//	mood     ask Nomarr for one mood mix seeded from the play history,
//	         match and write it
//
// The queue runs one job at a time and retries a failed job twice.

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
	Kind    string           `json:"kind"`
	User    userConfig       `json:"user"`
	Plays   []trackPlay      `json:"plays,omitempty"`
	History []historyEntry   `json:"history,omitempty"`
	Name    string           `json:"name,omitempty"`
	Songs   []songDescriptor `json:"songs,omitempty"`
	Mood    string           `json:"mood,omitempty"`
}

func enqueue(j job) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = enqueueFunc(playlistQueue, raw)
	return err
}

// enqueueUserJobs starts the run: one job per configured user.
func enqueueUserJobs() error {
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
		if err := enqueue(job{Kind: "plays", User: u}); err != nil {
			errs = append(errs, fmt.Errorf("user %s: %w", u.Username, err))
		}
	}
	logf(pdk.LogInfo, "queued playlist generation for %d users", len(users)-len(errs))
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
	case "generate":
		return generateJob(cfg, j)
	case "write":
		return writeJob(u, j.Name, j.Songs)
	case "mood":
		songs, found, err := moodMix(cfg, j.User, j.Mood, j.History)
		if err != nil {
			logf(pdk.LogError, "user %s, playlist %q: %v", u, moodPlaylistName(j.Mood), err)
			return "", err
		}
		if !found {
			logf(pdk.LogInfo, "user %s, playlist %q: nothing played carries this mood; playlist left as it was", u, moodPlaylistName(j.Mood))
			return "skipped", nil
		}
		return writeJob(u, moodPlaylistName(j.Mood), songs)
	}
	logf(pdk.LogError, "unknown playlist job %q dropped", j.Kind)
	return "dropped", nil
}

func playsJob(j job) (string, error) {
	stats, err := collectPlays(j.User.Username, nowFunc().Add(-historyWindow))
	if err != nil {
		return "", err
	}
	described, err := describePlays(stats)
	if err != nil {
		return "", err
	}
	plays := topPlays(stats, described)
	if len(plays) == 0 {
		logf(pdk.LogInfo, "user %s: no play history in the last year, skipping", j.User.Username)
		return "no plays", nil
	}
	return "queued generate", enqueue(job{Kind: "generate", User: j.User, Plays: plays, History: moodHistory(stats, described)})
}

func generateJob(cfg pluginConfig, j job) (string, error) {
	user := j.User
	var resp generateResponse
	err := postJSON(cfg, "/api/v1/navidrome/playlist/generate", generateRequest{
		UserID:            user.Username,
		TopPlays:          j.Plays,
		EnabledTypes:      user.EnabledTypes,
		MaxSongs:          user.MaxSongs,
		MinSongs:          user.MinSongs,
		MaxGenrePlaylists: user.MaxGenrePlaylists,
	}, &resp, generateTimeout, generateAttempts)
	if err != nil {
		return "", err
	}
	queued := 0
	if resp.Status == "ok" {
		keep := map[string]bool{}
		var genre []string
		for _, pl := range resp.Playlists {
			name := strings.TrimSpace(pl.PlaylistName)
			keep[name] = true
			if isGenreType(pl.PlaylistType) {
				genre = append(genre, name)
			}
			if err := enqueue(job{Kind: "write", User: user, Name: pl.PlaylistName, Songs: pl.Songs}); err != nil {
				return "", err
			}
			queued++
		}
		cleanupGenreMixes(user.Username, genre, keep)
	} else {
		logf(pdk.LogInfo, "user %s: nomarr status %q: %s", user.Username, resp.Status, resp.Message)
	}
	for _, mood := range userMoods(user) {
		if err := enqueue(job{Kind: "mood", User: user, Mood: mood, History: j.History}); err != nil {
			return "", err
		}
		queued++
	}
	logf(pdk.LogInfo, "user %s: queued %d playlists (from %d plays)", user.Username, queued, len(j.Plays))
	return fmt.Sprintf("queued %d", queued), nil
}

func writeJob(username, name string, songs []songDescriptor) (string, error) {
	existing, err := ownedPlaylists(username)
	if err != nil {
		return "", fmt.Errorf("listing playlists: %w", err)
	}
	switch writeDescriptors(username, name, songs, existing) {
	case resultWritten:
		return "written", nil
	case resultSkipped:
		return "skipped", nil
	}
	return "", fmt.Errorf("user %s, playlist %q failed", username, name)
}
