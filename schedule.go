package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Navidrome's images carry no zoneinfo; about 100 KB in the package

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
)

// The run is set as a time of day (pp_schedule_time, "03:00"), a time zone
// (pp_time_zone, "Pacific/Guam"; empty is UTC), how often (pp_frequency,
// daily or weekly) and, for weekly, the day (pp_weekday). Navidrome's
// scheduler runs cron on the server's clock (UTC on most hosted servers) and
// its images carry no time zone data, so the plugin works the time out
// itself:
//
//   - The schedule fires every hour at the UTC minute that matches the local
//     minute (03:00 in India, UTC+5:30, is minute 30). Daylight saving moves
//     the offset by whole hours, so the minute holds; a zone whose offset
//     moves by half an hour gets its schedule re-registered at the next fire.
//   - Each fire checks the local time and day: only the fire in the set hour
//     does anything, once per local day (KV schedule/last-run), so an hour
//     that daylight saving repeats does not run twice.
//   - On weekly, the set day gets the full run. Every other day still checks
//     the seasons (holiday mixes appear and go with their window): those runs
//     read the plays and ask only for the seasonal mixes.
//
// Saving the settings re-registers the schedule (OnInit), so a change takes
// effect at the next set time.

const (
	defaultScheduleTime = "03:00"
	lastRunKey          = "schedule/last-run"
	cronKey             = "schedule/cron" // the cron last registered
)

type playlistSchedule struct {
	Hour, Minute int
	Zone         *time.Location
	Weekly       bool
	Weekday      time.Weekday // for Weekly
}

var weekdays = map[string]time.Weekday{
	"sunday": time.Sunday, "monday": time.Monday, "tuesday": time.Tuesday, "wednesday": time.Wednesday,
	"thursday": time.Thursday, "friday": time.Friday, "saturday": time.Saturday,
}

func parseSchedule(clock, zone, frequency, weekday string) (playlistSchedule, error) {
	s := playlistSchedule{Zone: time.UTC}
	clock = strings.TrimSpace(clock)
	if clock == "" {
		clock = defaultScheduleTime
	}
	h, m, ok := strings.Cut(clock, ":")
	hour, err1 := strconv.Atoi(h)
	minute, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil || len(m) != 2 || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return s, fmt.Errorf("playlist time %q is not HH:MM (24-hour)", clock)
	}
	s.Hour, s.Minute = hour, minute
	if zone = strings.TrimSpace(zone); zone != "" {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return s, fmt.Errorf("time zone %q is not a zone name like Pacific/Guam or Europe/Berlin", zone)
		}
		s.Zone = loc
	}
	switch strings.ToLower(strings.TrimSpace(frequency)) {
	case "", "daily":
	case "weekly":
		s.Weekly = true
		day, ok := weekdays[strings.ToLower(strings.TrimSpace(weekday))]
		if !ok {
			return s, fmt.Errorf("weekly playlists need a day of the week, not %q", weekday)
		}
		s.Weekday = day
	default:
		return s, fmt.Errorf("playlist frequency %q is not daily or weekly", frequency)
	}
	return s, nil
}

// cron is the hourly expression registered with Navidrome at now.
func (s playlistSchedule) cron(now time.Time) string {
	_, offset := now.In(s.Zone).Zone()
	utcMinute := ((s.Minute*60-offset)%3600 + 3600) % 3600 / 60
	return fmt.Sprintf("%d * * * *", utcMinute)
}

// fireKind says what a fire at now does: "" nothing, "full" the whole run,
// "seasons" only the seasonal mixes (weekly, on another day). day is the
// local date the fire is for.
func (s playlistSchedule) fireKind(now time.Time) (kind, day string) {
	local := now.In(s.Zone)
	at := time.Date(local.Year(), local.Month(), local.Day(), s.Hour, s.Minute, 0, 0, s.Zone)
	// The fire lands on the set minute; allow for a late callback.
	if late := local.Sub(at); late < 0 || late >= 30*time.Minute {
		return "", ""
	}
	day = local.Format("2006-01-02")
	if s.Weekly && local.Weekday() != s.Weekday {
		return "seasons", day
	}
	return "full", day
}

func (s playlistSchedule) String() string {
	when := "daily"
	if s.Weekly {
		when = "weekly on " + s.Weekday.String()
	}
	return fmt.Sprintf("%s at %02d:%02d %s", when, s.Hour, s.Minute, s.Zone)
}

func loadSchedule() (playlistSchedule, error) {
	clock, _ := configFunc("pp_schedule_time")
	zone, _ := configFunc("pp_time_zone")
	frequency, _ := configFunc("pp_frequency")
	weekday, _ := configFunc("pp_weekday")
	return parseSchedule(clock, zone, frequency, weekday)
}

var (
	scheduleRecurring = host.SchedulerScheduleRecurring
	cancelSchedule    = host.SchedulerCancelSchedule
)

// registerSchedule (re)registers the hourly fire and records its cron.
func registerSchedule(s playlistSchedule) (string, error) {
	_ = cancelSchedule(playlistScheduleID)
	cron := s.cron(nowFunc())
	if _, err := scheduleRecurring(cron, "", playlistScheduleID); err != nil {
		return "", fmt.Errorf("scheduling playlist generation with %q: %w", cron, err)
	}
	if err := kvSet(cronKey, []byte(cron)); err != nil {
		logf(pdk.LogWarn, "recording the schedule: %v", err)
	}
	return cron, nil
}

// onScheduleFire handles one hourly fire.
func onScheduleFire() error {
	s, err := loadSchedule()
	if err != nil {
		logf(pdk.LogError, "%v", err)
		return nil
	}
	now := nowFunc()
	if have, found, err := kvGet(cronKey); err == nil && found && string(have) != s.cron(now) {
		if cron, err := registerSchedule(s); err != nil {
			logf(pdk.LogError, "%v", err)
		} else {
			logf(pdk.LogInfo, "the zone's offset moved; playlist generation rescheduled (%s, cron %s)", s, cron)
		}
	}
	kind, day := s.fireKind(now)
	if kind == "" {
		return nil
	}
	if last, found, err := kvGet(lastRunKey); err == nil && found && string(last) == day {
		return nil
	}
	if err := enqueueUserJobs(kind == "seasons"); err != nil {
		return err // the day stays open: nothing, or not everything, was queued
	}
	if err := kvSet(lastRunKey, []byte(day)); err != nil {
		logf(pdk.LogWarn, "recording the run day: %v", err)
	}
	return nil
}
