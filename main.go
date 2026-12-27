// Package main implements the Nomarr plugin for Navidrome.
//
//   - metadata.SimilarSongsByTrackProvider: Instant Mix from Nomarr's audio-embedding search
//   - scheduler.CallbackProvider: queues the scheduled personal playlists and mood mixes
//   - taskworker.TaskExecuteProvider: runs them one small job at a time (jobs.go)
//
// Tracks cross the boundary as title/artist/album/duration descriptors, so
// Nomarr and Navidrome need only hold the same songs, not share ids. Navidrome's
// own matcher resolves descriptors to library tracks.
package main

import (
	"strings"

	"github.com/navidrome/navidrome/plugins/pdk/go/lifecycle"
	"github.com/navidrome/navidrome/plugins/pdk/go/metadata"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
	"github.com/navidrome/navidrome/plugins/pdk/go/scheduler"
	"github.com/navidrome/navidrome/plugins/pdk/go/taskworker"
)

var pluginVersion = "0.18.0" // set at build time with -ldflags "-X main.pluginVersion=..." when built by Mana

type nomarrPlugin struct{}

func init() {
	p := &nomarrPlugin{}
	lifecycle.Register(p)
	metadata.Register(p)
	scheduler.Register(p)
	taskworker.Register(p)
}

// OnInit (re)registers the playlist schedule from the current config.
func (p *nomarrPlugin) OnInit() error {
	// Spend a newly entered enrolment code now rather than on the first request.
	if _, err := loadConfig(); err != nil {
		logf(pdk.LogWarn, "%v", err)
	}
	if err := createQueueFunc(playlistQueue, queueConfig); err != nil && !strings.Contains(err.Error(), "already exists") {
		logf(pdk.LogError, "creating the playlist task queue: %v", err)
	}
	enabled, _ := configFunc("pp_enabled")
	if enabled != "true" {
		_ = cancelSchedule(playlistScheduleID)
		logf(pdk.LogInfo, "personal playlists are off")
		return nil
	}
	sched, err := loadSchedule()
	if err != nil {
		_ = cancelSchedule(playlistScheduleID)
		logf(pdk.LogError, "%v; playlists are not scheduled", err)
		return nil // Instant Mix still works without the schedule
	}
	cron, err := registerSchedule(sched)
	if err != nil {
		logf(pdk.LogError, "%v", err)
		return nil
	}
	logf(pdk.LogInfo, "playlist generation scheduled %s (checked hourly, cron %s)", sched, cron)
	return nil
}

// OnCallback runs scheduled work.
func (p *nomarrPlugin) OnCallback(req scheduler.SchedulerCallbackRequest) error {
	if req.ScheduleID != playlistScheduleID {
		logf(pdk.LogWarn, "unknown schedule %q", req.ScheduleID)
		return nil
	}
	return onScheduleFire()
}

// OnTaskExecute runs one queued playlist job.
func (p *nomarrPlugin) OnTaskExecute(req taskworker.TaskExecuteRequest) (string, error) {
	return runJob(req.Payload)
}

func main() {}
